//go:build live

// The fill phase of the templates live test: after the templates and the
// wake time, it keeps installing ordinary apps, one at a time, the way the
// console's app page installs a single app, until the server has no room
// for the next one: the gateway refuses it, or a pod cannot be placed. It measures how many apps fit on the runner's node,
// what they ask for and what they use, and projects that onto a server of
// 4 vCPU and 12 GB.
//
// Reaching the end of the room is what this phase is for, so it does not
// fail the test. It fails only on a real error: an install request that
// fails for another reason than room, an app that fails, or an app whose
// container keeps crashing until its time is up. An app that crashes a few
// times and then runs within its time passes, with its restarts in a note.
package livetest

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

const (
	// fillLimit is the whole phase's time, the wait for the wake app to
	// sleep included; fillAppLimit is one app's, from its request to
	// Running. fillReserve is the test time the phase leaves for its
	// measurement, a failure report and the cluster's deletion.
	fillLimit    = 40 * time.Minute
	fillAppLimit = 5 * time.Minute
	fillReserve  = 10 * time.Minute
	// fillHardCap stops the phase however much room is left.
	fillHardCap = 80

	// The server the estimate projects onto: 4 vCPU and 12 GB. Its
	// allocatable memory is assumed, as the kubelet and the system keep
	// part of it; its allocatable CPU is all four cores, as on k3s.
	estServer     = "4 vCPU / 12 GB"
	estCPUm       = 4000
	estMemB       = 23 << 29 // 11.5 GiB
	estAssumption = "a 4 vCPU / 12 GB server has 4.00 CPU and about 11.5 GiB of memory allocatable for pods"
)

// fillRecipes are the apps the phase installs, in turn, unless
// fillRecipesEnv names others: light, common recipes that need no build,
// no special hardware and no credential, and run alone or with the
// server's shared databases.
var fillRecipes = []string{"umami", "listmonk", "vaultwarden", "ghost", "uptime-kuma"}

// fillRecipesEnv, when set, names the recipes the fill installs instead
// of fillRecipes, comma-separated (the workflow's fill_recipes input).
const fillRecipesEnv = "HATCHYARD_FILL_RECIPES"

// fillList is the recipes the fill installs: fillRecipes, or the list in
// fillRecipesEnv. A name in that list that is not a shipped recipe, or
// named twice, is an error. chosen says the list came from fillRecipesEnv.
func fillList(recs map[string]*recipes.Recipe) (list []string, chosen bool, err error) {
	v := strings.TrimSpace(os.Getenv(fillRecipesEnv))
	if v == "" {
		return fillRecipes, false, nil
	}
	seen := map[string]bool{}
	var unknown []string
	for _, n := range strings.Split(v, ",") {
		n = strings.TrimSpace(n)
		switch {
		case n == "":
			continue
		case seen[n]:
			return nil, true, fmt.Errorf("%s names %q twice", fillRecipesEnv, n)
		case recs[n] == nil:
			unknown = append(unknown, fmt.Sprintf("%q", n))
		}
		seen[n] = true
		list = append(list, n)
	}
	if len(unknown) > 0 {
		known := make([]string, 0, len(recs))
		for n := range recs {
			known = append(known, n)
		}
		sort.Strings(known)
		return nil, true, fmt.Errorf("%s names %s, which this checkout does not ship. Recipes it ships: %s", fillRecipesEnv, strings.Join(unknown, ", "), strings.Join(known, ", "))
	}
	if len(list) == 0 {
		return nil, true, fmt.Errorf("%s=%q names no recipe; leave it empty for the default fill (%s)", fillRecipesEnv, v, strings.Join(fillRecipes, ", "))
	}
	return list, true, nil
}

// The reasons the phase stops.
const (
	stopRoom      = "room"       // a pod could not be placed: the node is full
	stopNoRoom    = "no-room"    // the gateway refused the next app: no room on the server
	stopSlow      = "slow"       // an app was not running within fillAppLimit
	stopCap       = "cap"        // fillHardCap apps installed
	stopTime      = "time"       // the phase's or the test's time is short
	stopNoAddress = "no-address" // no recipe left whose address is free
)

// tmplFill is what the fill phase found.
type tmplFill struct {
	Recipes []string `json:"recipes"`
	// Notes say which recipes were left out, and why.
	Notes   []string      `json:"notes,omitempty"`
	Apps    []tmplFillApp `json:"apps"`
	Seconds int           `json:"seconds"`

	// Stop is one of the stop reasons above; StopWhy says it in words.
	Stop    string `json:"stop"`
	StopWhy string `json:"stop_why"`
	// RanOut is the resource the scheduler found short (CPU, memory,
	// pods), and Scheduler its message, when the stop is for room.
	RanOut    string `json:"ran_out,omitempty"`
	Scheduler string `json:"scheduler_message,omitempty"`

	// AppsUp counts every app running at the stop (an app waiting for a
	// person to finish its setup runs too); BaseApps those that are not
	// fill apps, FillApps the fill apps. Sleeping apps hold no pods and are
	// listed apart.
	AppsUp   int      `json:"apps_up"`
	BaseApps int      `json:"base_apps_up"`
	FillApps int      `json:"fill_apps_up"`
	Sleeping []string `json:"sleeping,omitempty"`

	// Requested is what the pods ask for at the stop; Used what they use,
	// from metrics-server (UsedNote says why it is missing).
	Requested *tmplSnapshot `json:"requested,omitempty"`
	Used      *tmplUsage    `json:"used,omitempty"`
	UsedNote  string        `json:"used_note,omitempty"`

	// SharedPG is the shared PostgreSQL's connection use at the stop
	// (SharedPGNote says why it is missing).
	SharedPG     *pgConns `json:"shared_postgres,omitempty"`
	SharedPGNote string   `json:"shared_postgres_note,omitempty"`

	// The fill apps' average, per app that runs.
	AvgReqCPUm int64 `json:"avg_requested_cpu_m"`
	AvgReqMemB int64 `json:"avg_requested_memory_bytes"`
	AvgUseCPUm int64 `json:"avg_used_cpu_m"`
	AvgUseMemB int64 `json:"avg_used_memory_bytes"`

	Estimate *tmplEstimate `json:"estimate,omitempty"`
}

// tmplFillApp is one app the phase installed.
type tmplFillApp struct {
	Name    string `json:"name"`
	Recipe  string `json:"recipe"`
	State   string `json:"state"`
	Up      bool   `json:"up"`
	Seconds int    `json:"seconds"`
	// Restarts counts its containers' restarts by the time it ran.
	Restarts int   `json:"restarts,omitempty"`
	ReqCPUm  int64 `json:"requested_cpu_m"`
	ReqMemB  int64 `json:"requested_memory_bytes"`
	UseCPUm  int64 `json:"used_cpu_m"`
	UseMemB  int64 `json:"used_memory_bytes"`
}

// tmplUsage is what the node and the pods use, from metrics-server.
type tmplUsage struct {
	NodeCPUm   int64       `json:"node_cpu_m"`
	NodeMemB   int64       `json:"node_memory_bytes"`
	PodsCPUm   int64       `json:"pods_cpu_m"`
	PodsMemB   int64       `json:"pods_memory_bytes"`
	Namespaces []tmplNSUse `json:"namespaces"`
}

// tmplEstimate projects the count onto estServer.
type tmplEstimate struct {
	Server     string `json:"server"`
	Assumption string `json:"assumption"`
	AllocCPUm  int64  `json:"allocatable_cpu_m"`
	AllocMemB  int64  `json:"allocatable_memory_bytes"`
	// Base is what everything but the fill apps asks for, measured.
	BaseCPUm int64 `json:"base_cpu_m"`
	BaseMemB int64 `json:"base_memory_bytes"`
	BaseApps int   `json:"base_apps"`
	// PerApp is the fill apps' average request.
	PerAppCPUm int64 `json:"per_app_cpu_m"`
	PerAppMemB int64 `json:"per_app_memory_bytes"`
	// FitByCPU and FitByMem are how many more such apps fit by each.
	FitByCPU int `json:"fit_by_cpu"`
	FitByMem int `json:"fit_by_memory"`
	// Apps is BaseApps plus the smaller of the two; Limit names it.
	Apps  int    `json:"apps"`
	Limit string `json:"limit"`
}

// fill runs the phase. wakeApp is the app that sleeps: the phase waits
// until it sleeps, so its pods do not come and go under the count.
func (r *tmplRun) fill(wakeApp gateway.App) {
	t, ctx := r.t, r.ctx
	t.Helper()
	f := &tmplFill{}
	r.rep.Fill = f
	start := time.Now()
	deadline, why := start.Add(fillLimit), fmt.Sprintf("the phase's %s are nearly used up", fillLimit)
	if d, ok := ctx.Deadline(); ok && d.Add(-fillReserve).Before(deadline) {
		deadline, why = d.Add(-fillReserve), "the test's own time is nearly used up"
	}
	defer func() { f.Seconds = int(time.Since(start) / time.Second) }()

	list, chosen, err := fillList(r.recs)
	if err != nil {
		t.Fatalf("The fill cannot start: %v", err)
	}
	if chosen {
		t.Logf("The fill installs the recipes named in %s: %s.", fillRecipesEnv, strings.Join(list, ", "))
	}
	cands := r.fillCandidates(f, list)
	if len(cands) == 0 {
		t.Fatalf("None of the fill recipes (%s) can be installed alone on this checkout:\n%s\nPick light recipes that run alone or with the shared databases.", strings.Join(list, ", "), strings.Join(f.Notes, "\n"))
	}
	f.Recipes = cands

	t.Logf("Waiting for %s to sleep, so its pods do not come and go during the fill.", wakeApp.Name)
	r.waitAsleep(wakeApp, "before the fill")

	next := 0
	for i := 1; ; i++ {
		switch {
		case len(f.Apps) >= fillHardCap:
			f.Stop, f.StopWhy = stopCap, fmt.Sprintf("The fill installed %d apps, its most.", fillHardCap)
		case time.Until(deadline) < fillAppLimit:
			f.Stop, f.StopWhy = stopTime, "The fill stopped because "+why+"; the node still had room."
		}
		if f.Stop != "" {
			break
		}
		// A second app of a recipe gets an address of its own, so the fill
		// simply takes the recipes in turn.
		recipe := cands[next%len(cands)]
		next++
		a, stop := r.fillOne(fmt.Sprintf("fill-%02d-%s", i, recipe), recipe)
		f.Apps = append(f.Apps, a)
		if a.Up && a.Restarts > 0 {
			f.Notes = append(f.Notes, fmt.Sprintf("%s crashed and restarted %d times before it ran (within its %s).", a.Name, a.Restarts, fillAppLimit))
		}
		if stop != nil {
			f.Stop, f.StopWhy, f.RanOut, f.Scheduler = stop.kind, stop.why, stop.ranOut, stop.message
			break
		}
	}
	t.Logf("The fill stopped after %d apps: %s", len(f.Apps), f.StopWhy)
	r.measureFill(f)
}

// fillCandidates are the recipes of list this checkout can install alone
// at size small, with no credential a person must give and every database
// it requires on the shared instances.
func (r *tmplRun) fillCandidates(f *tmplFill, list []string) []string {
	var out []string
	for _, n := range list {
		rec := r.recs[n]
		if rec == nil {
			f.Notes = append(f.Notes, n+": not shipped any more.")
			continue
		}
		if err := recipes.CheckInputs(rec, "small", map[string]string{}); err != nil {
			f.Notes = append(f.Notes, fmt.Sprintf("%s: cannot be ordered at size small (%v).", n, err))
			continue
		}
		why := ""
		for _, nd := range rec.Needs {
			if !nd.Optional {
				why = "it needs a credential (" + nd.Type + ")"
			}
		}
		for _, q := range rec.Requires {
			if !shareddb.Decide(q, r.recs).Shared {
				why = "it requires " + q.Recipe + " of its own, not a shared database"
			}
		}
		if why != "" {
			f.Notes = append(f.Notes, n+": left out, "+why+".")
			continue
		}
		out = append(out, n)
	}
	return out
}

// fillStop is why the phase stops at an app.
type fillStop struct {
	kind, why, ranOut, message string
}

// fillOne orders one app the way the console's app page does (size small,
// its values, its install request) and waits until it runs. It returns a
// stop when the gateway refuses it for want of room, the node has no room
// for it or it is not running in time, and fails the test on a real error:
// a failed request or app, or a container still crashing when its time is
// up. Crashes before it runs are counted in its restarts.
func (r *tmplRun) fillOne(name, recipe string) (tmplFillApp, *fillStop) {
	t, ctx := r.t, r.ctx
	t.Helper()
	fa := tmplFillApp{Name: name, Recipe: recipe}
	rec := r.recs[recipe]
	app, err := r.gw.CreateApp(ctx, gateway.AppInput{Name: name, Recipe: recipe, Size: "small", CreatedBy: tmplRequestedBy})
	if client.Reason(err) == gateway.ReasonNoRoom {
		fa.State = "refused: no room"
		why := "The gateway refused the next app before recording it: " + err.Error()
		t.Log(why)
		return fa, &fillStop{kind: stopNoRoom, why: why}
	}
	if err != nil {
		t.Fatalf("The gateway did not record the fill app %s: %v", name, err)
	}
	r.pushValues(app, rec, nil, nil)
	// Every fill app stays on, so a sleeping one does not free its room
	// during the count.
	if app.Sleep != recipes.SleepNever {
		if err := r.gw.SetAppSleep(ctx, app.ID, recipes.SleepNever); err != nil {
			t.Fatalf("The gateway did not keep the fill app %s on (sleep never): %v", name, err)
		}
	}
	start := time.Now()
	q := r.queue(gateway.InstallInput{Kind: "recipe", Action: "add", App: app.ID}, "install the fill app "+name)
	done := func() tmplFillApp {
		fa.Seconds = int(time.Since(start).Round(time.Second) / time.Second)
		return fa
	}
	lastCrash := "" // the last crash loop seen, if any
	for {
		sleep(ctx, 5*time.Second)
		if ctx.Err() != nil {
			t.Fatalf("The test's time ran out while %s was installing.", name)
		}
		if room := r.noRoom(); room != nil {
			fa.State = "waiting for room"
			t.Logf("%s cannot be placed: %s", name, room.message)
			return done(), room
		}
		state, msg, err := r.requestState(q.ID)
		if err != nil {
			t.Logf("  could not read request %s: %v", q.ID, err)
			continue
		}
		if state == "failed" {
			t.Fatalf("The request to install the fill app %s failed, and not for room on the node. The installer said:\n%s", name, redact(lastLines(msg, 20)))
		}
		a, err := r.gw.App(ctx, app.ID)
		if err != nil {
			t.Logf("  could not read %s's record: %v", name, err)
			continue
		}
		fa.State = a.State
		if a.State == "failed" {
			t.Fatalf("The fill app %s failed, and not for room on the node: %s", name, redact(a.Message))
		}
		// A crash loop is not yet a failure: an app may crash a few times
		// while what it needs comes up, and then run. The first time,
		// show the shared PostgreSQL's connections, a likely cause.
		if crash := r.crashing(a.Namespace); crash != "" {
			if lastCrash == "" {
				t.Logf("%s is crashing; waiting up to %s from its request for it to run: %s", name, fillAppLimit, crash)
				r.logSharedPG(ctx, "while "+name+" crashes")
			}
			lastCrash = crash
		}
		if state == "done" && (a.State == "running" || a.State == "needs-setup") {
			fa.Up = true
			fa.Restarts = r.restarts(a.Namespace)
			out := done()
			r.ran(name, recipe+", to fill the server", start)
			return out, nil
		}
		if time.Since(start) > fillAppLimit {
			if lastCrash != "" {
				// The failure report shows the shared PostgreSQL's
				// connections again.
				t.Fatalf("The fill app %s was not running %s after its request, and not for room on the node: its container kept crashing. Last seen: %s", name, fillAppLimit, lastCrash)
			}
			why := fmt.Sprintf("%s was not running %s after its request (it is %s: %s), though every pod found room.", name, fillAppLimit, a.State, redact(a.Message))
			t.Log(why)
			return done(), &fillStop{kind: stopSlow, why: why}
		}
	}
}

// requestState is the request's state and message.
func (r *tmplRun) requestState(id string) (string, string, error) {
	reqs, err := r.gw.ListInstalls(r.ctx, 100)
	if err != nil {
		return "", "", err
	}
	for _, q := range reqs {
		if q.ID == id {
			return q.State, q.Message, nil
		}
	}
	return "", "", errors.New("it is not among the queue's latest 100")
}

// noRoom is a stop when a pod cannot be placed because no node has the
// CPU, memory or pod slots it needs (FailedScheduling), or nil. A pod not
// placed for another reason, such as a volume still being made, does not
// count: if it lasts, the app misses its time instead.
func (r *tmplRun) noRoom() *fillStop {
	pods, err := r.kube.CoreV1().Pods("").List(r.ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	for _, p := range pods.Items {
		if p.Spec.NodeName != "" || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, c := range p.Status.Conditions {
			if c.Type != corev1.PodScheduled || c.Status == corev1.ConditionTrue || c.Reason != corev1.PodReasonUnschedulable {
				continue
			}
			short := ranOut(c.Message)
			if short == "" {
				continue
			}
			cpu, mem := podRequests(p)
			return &fillStop{
				kind:    stopRoom,
				ranOut:  short,
				message: fmt.Sprintf("%s/%s (asks %s CPU, %s): %s", p.Namespace, p.Name, cores(cpu), gib(mem), c.Message),
				why:     fmt.Sprintf("The node had no room for the next app: its pod %s/%s could not be placed, for want of %s.", p.Namespace, p.Name, short),
			}
		}
	}
	return nil
}

// ranOut names what a scheduler message says the node lacks, or "".
func ranOut(msg string) string {
	var out []string
	if strings.Contains(msg, "Insufficient cpu") {
		out = append(out, "CPU")
	}
	if strings.Contains(msg, "Insufficient memory") {
		out = append(out, "memory")
	}
	if strings.Contains(msg, "Too many pods") {
		out = append(out, "pod slots")
	}
	return strings.Join(out, " and ")
}

// crashing says which container of the namespace keeps crashing, or "".
func (r *tmplRun) crashing(ns string) string {
	if ns == "" {
		return ""
	}
	pods, err := r.kube.CoreV1().Pods(ns).List(r.ctx, metav1.ListOptions{})
	if err != nil {
		return ""
	}
	for _, p := range pods.Items {
		for _, cs := range append(append([]corev1.ContainerStatus(nil), p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
			if w := cs.State.Waiting; w != nil && w.Reason == "CrashLoopBackOff" {
				return podLine(p)
			}
		}
	}
	return ""
}

// restarts counts the restarts of every container in the namespace.
func (r *tmplRun) restarts(ns string) int {
	if ns == "" {
		return 0
	}
	pods, err := r.kube.CoreV1().Pods(ns).List(r.ctx, metav1.ListOptions{})
	if err != nil {
		return 0
	}
	n := 0
	for _, p := range pods.Items {
		for _, cs := range append(append([]corev1.ContainerStatus(nil), p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
			n += int(cs.RestartCount)
		}
	}
	return n
}

// waitAsleep waits until the gateway has put the app to sleep and its
// pods are gone.
func (r *tmplRun) waitAsleep(app gateway.App, label string) {
	t, ctx := r.t, r.ctx
	t.Helper()
	waitFor(ctx, t, sleepLimit, fmt.Sprintf("%s to go to sleep (%s; it sleeps after %s without a visit)", app.Name, label, wakeSleep), func() error {
		sleep(ctx, 7*time.Second)
		a, err := r.gw.App(ctx, app.ID)
		if err != nil {
			return err
		}
		if a.State != "sleeping" {
			return fmt.Errorf("it is %s; the gateway puts an app to sleep only while it can read Traefik's request counts", a.State)
		}
		pods, err := r.kube.CoreV1().Pods(app.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		n := 0
		for _, p := range pods.Items {
			if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
				n++
			}
		}
		if n > 0 {
			return fmt.Errorf("asleep, but %d of its pods are still there", n)
		}
		return nil
	})
}

// measureFill reads, at the stop, the apps, what the pods ask for and use,
// the fill apps' average, and the estimate.
func (r *tmplRun) measureFill(f *tmplFill) {
	t, ctx := r.t, r.ctx
	t.Helper()
	snap := r.snapshot("at the fill's stop")
	f.Requested = &snap
	if c, err := r.sharedPG(ctx, "at the fill's stop"); err != nil {
		f.SharedPGNote = "Not read: " + err.Error() + "."
	} else {
		f.SharedPG = c
	}

	apps, err := r.gw.ListApps(ctx)
	if err != nil {
		t.Fatalf("could not list the gateway's apps: %v", err)
	}
	fillNS := map[string]bool{}
	byName := map[string]gateway.App{}
	for _, a := range apps {
		byName[a.Name] = a
	}
	for i := range f.Apps {
		a, ok := byName[f.Apps[i].Name]
		if !ok {
			continue
		}
		fillNS[a.Namespace] = true
		f.Apps[i].State = a.State
	}
	for _, a := range apps {
		up := a.State == "running" || a.State == "needs-setup"
		switch {
		case a.State == "sleeping":
			f.Sleeping = append(f.Sleeping, a.Name)
		case !up:
		case fillNS[a.Namespace]:
			f.FillApps++
		default:
			f.BaseApps++
		}
	}
	f.AppsUp = f.BaseApps + f.FillApps

	// Requests, per fill app, and the base: everything else placed.
	reqNS := map[string]tmplNSUse{}
	for _, u := range snap.Namespaces {
		reqNS[u.Namespace] = u
	}
	baseCPU, baseMem := snap.ReqCPUm, snap.ReqMemB
	for ns := range fillNS {
		baseCPU -= reqNS[ns].CPUm
		baseMem -= reqNS[ns].MemB
	}

	// Use, from metrics-server, once it has every fill app that runs.
	var up []string
	for i, a := range f.Apps {
		ns := byName[a.Name].Namespace
		if a.Up {
			up = append(up, ns)
		}
		f.Apps[i].ReqCPUm, f.Apps[i].ReqMemB = reqNS[ns].CPUm, reqNS[ns].MemB
	}
	use, err := r.usage(up)
	if err != nil {
		f.UsedNote = "Not read: metrics-server did not answer (" + err.Error() + ")."
		t.Logf("What the pods use could not be read: %v", err)
	} else {
		f.Used = use
		useNS := map[string]tmplNSUse{}
		for _, u := range use.Namespaces {
			useNS[u.Namespace] = u
		}
		for i, a := range f.Apps {
			ns := byName[a.Name].Namespace
			f.Apps[i].UseCPUm, f.Apps[i].UseMemB = useNS[ns].CPUm, useNS[ns].MemB
		}
	}

	var n int64
	for _, a := range f.Apps {
		if !a.Up {
			continue
		}
		n++
		f.AvgReqCPUm += a.ReqCPUm
		f.AvgReqMemB += a.ReqMemB
		f.AvgUseCPUm += a.UseCPUm
		f.AvgUseMemB += a.UseMemB
	}
	if n > 0 {
		f.AvgReqCPUm /= n
		f.AvgReqMemB /= n
		f.AvgUseCPUm /= n
		f.AvgUseMemB /= n
		f.Estimate = estimate(baseCPU, baseMem, f.BaseApps, f.AvgReqCPUm, f.AvgReqMemB)
	}
	t.Logf("The fill:\n%s", f.text())
}

// estimate projects the count onto estServer: the measured base plus as
// many apps of the fill apps' average request as the rest of its
// allocatable CPU and memory holds, each counted alone; the smaller wins.
func estimate(baseCPU, baseMem int64, baseApps int, perCPU, perMem int64) *tmplEstimate {
	e := &tmplEstimate{Server: estServer, Assumption: estAssumption, AllocCPUm: estCPUm, AllocMemB: estMemB,
		BaseCPUm: baseCPU, BaseMemB: baseMem, BaseApps: baseApps, PerAppCPUm: perCPU, PerAppMemB: perMem}
	fit := func(alloc, base, per int64) int {
		if per <= 0 {
			return fillHardCap * 100 // asks for none of it: not the limit
		}
		if alloc <= base {
			return 0
		}
		return int((alloc - base) / per)
	}
	e.FitByCPU = fit(estCPUm, baseCPU, perCPU)
	e.FitByMem = fit(estMemB, baseMem, perMem)
	switch {
	case e.FitByCPU < e.FitByMem:
		e.Apps, e.Limit = baseApps+e.FitByCPU, "CPU"
	case e.FitByMem < e.FitByCPU:
		e.Apps, e.Limit = baseApps+e.FitByMem, "memory"
	default:
		e.Apps, e.Limit = baseApps+e.FitByCPU, "CPU and memory"
	}
	return e
}

var (
	nodeMetrics = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "nodes"}
	podMetrics  = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}
)

// usage reads what the node and the pods use from metrics-server (k3s
// ships it), waiting up to 3 minutes until it has a sample of every
// namespace in need.
func (r *tmplRun) usage(need []string) (*tmplUsage, error) {
	ctx := r.ctx
	var u *tmplUsage
	var last error
	until := time.Now().Add(3 * time.Minute)
	for {
		u, last = r.readUsage(need)
		if last == nil || time.Now().After(until) || ctx.Err() != nil {
			break
		}
		sleep(ctx, 10*time.Second)
	}
	return u, last
}

func (r *tmplRun) readUsage(need []string) (*tmplUsage, error) {
	ctx := r.ctx
	if r.dyn == nil {
		return nil, errors.New("no client for the metrics API")
	}
	u := &tmplUsage{}
	nodes, err := r.dyn.Resource(nodeMetrics).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	if len(nodes.Items) == 0 {
		return nil, errors.New("it has no node sample yet")
	}
	for _, n := range nodes.Items {
		cpu, mem := usageOf(n.Object, "usage")
		u.NodeCPUm += cpu
		u.NodeMemB += mem
	}
	pods, err := r.dyn.Resource(podMetrics).Namespace("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	byNS := map[string]*tmplNSUse{}
	for _, p := range pods.Items {
		var cpu, mem int64
		cs, _, _ := unstructured.NestedSlice(p.Object, "containers")
		for _, c := range cs {
			if m, ok := c.(map[string]any); ok {
				c1, m1 := usageOf(m, "usage")
				cpu += c1
				mem += m1
			}
		}
		ns := p.GetNamespace()
		x := byNS[ns]
		if x == nil {
			x = &tmplNSUse{Namespace: ns}
			byNS[ns] = x
		}
		x.Pods++
		x.CPUm += cpu
		x.MemB += mem
		u.PodsCPUm += cpu
		u.PodsMemB += mem
	}
	for _, ns := range need {
		if byNS[ns] == nil {
			return nil, fmt.Errorf("it has no sample of %s yet", ns)
		}
	}
	for _, x := range byNS {
		u.Namespaces = append(u.Namespaces, *x)
	}
	sort.Slice(u.Namespaces, func(i, j int) bool {
		if u.Namespaces[i].MemB != u.Namespaces[j].MemB {
			return u.Namespaces[i].MemB > u.Namespaces[j].MemB
		}
		return u.Namespaces[i].Namespace < u.Namespaces[j].Namespace
	})
	return u, nil
}

// usageOf reads obj[field].cpu and .memory as millicores and bytes.
func usageOf(obj map[string]any, field string) (cpuM, memB int64) {
	m, _, _ := unstructured.NestedStringMap(obj, field)
	if q, err := resource.ParseQuantity(m["cpu"]); err == nil {
		cpuM = q.MilliValue()
	}
	if q, err := resource.ParseQuantity(m["memory"]); err == nil {
		memB = q.Value()
	}
	return cpuM, memB
}

// stopWords says the stop reason in a few words, for the summary.
func stopWords(kind string) string {
	switch kind {
	case stopRoom:
		return "the node had no room for the next app"
	case stopSlow:
		return fmt.Sprintf("an app was not running within %s", fillAppLimit)
	case stopNoRoom:
		return "the gateway refused: no room"
	case stopCap:
		return fmt.Sprintf("the fill's cap of %d apps", fillHardCap)
	case stopTime:
		return "time was short"
	case stopNoAddress:
		return "no fill recipe had a free address"
	}
	return "it did not stop"
}

// text is the fill's result as lines for the log.
func (f *tmplFill) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "  stopped: %s\n  %s\n", stopWords(f.Stop), f.StopWhy)
	if f.Scheduler != "" {
		fmt.Fprintf(&b, "  scheduler: %s\n", f.Scheduler)
	}
	fmt.Fprintf(&b, "  apps running: %d (%d before the fill, %d fill apps); sleeping: %s\n", f.AppsUp, f.BaseApps, f.FillApps, listOrNone(f.Sleeping))
	for _, a := range f.Apps {
		fmt.Fprintf(&b, "    %-24s %-12s %-16s asks %s CPU, %s; uses %s CPU, %s\n", a.Name, a.Recipe, a.State, cores(a.ReqCPUm), gib(a.ReqMemB), cores(a.UseCPUm), gib(a.UseMemB))
	}
	fmt.Fprintf(&b, "  per fill app: asks %s CPU, %s; uses %s CPU, %s\n", cores(f.AvgReqCPUm), gib(f.AvgReqMemB), cores(f.AvgUseCPUm), gib(f.AvgUseMemB))
	if u := f.Used; u != nil {
		fmt.Fprintf(&b, "  used: node %s CPU, %s; pods %s CPU, %s\n", cores(u.NodeCPUm), gib(u.NodeMemB), cores(u.PodsCPUm), gib(u.PodsMemB))
	} else {
		fmt.Fprintf(&b, "  used: %s\n", f.UsedNote)
	}
	if c := f.SharedPG; c != nil {
		fmt.Fprintf(&b, "  shared PostgreSQL connections:\n%s", c.text())
	} else if f.SharedPGNote != "" {
		fmt.Fprintf(&b, "  shared PostgreSQL connections: %s\n", f.SharedPGNote)
	}
	if e := f.Estimate; e != nil {
		fmt.Fprintf(&b, "  estimate on %s: %d apps, limited by %s (by CPU %d more, by memory %d more; assumes %s)\n", e.Server, e.Apps, e.Limit, e.FitByCPU, e.FitByMem, e.Assumption)
	}
	for _, n := range f.Notes {
		fmt.Fprintf(&b, "  note: %s\n", n)
	}
	return b.String()
}

func listOrNone(xs []string) string {
	if len(xs) == 0 {
		return "none"
	}
	return strings.Join(xs, ", ")
}

// markdown is the fill's section of the job summary.
func (f *tmplFill) markdown() string {
	var b strings.Builder
	esc := func(s string) string { return strings.ReplaceAll(s, "|", "/") }
	b.WriteString("#### How many apps fit\n\n")
	fmt.Fprintf(&b, "After the templates, ordinary apps were installed one at a time at size small (%s, in turn) until the next one did not fit.\n\n", strings.Join(f.Recipes, ", "))
	fmt.Fprintf(&b, "**Stopped:** %s, after %s. %s\n\n", stopWords(f.Stop), (time.Duration(f.Seconds) * time.Second).String(), esc(f.StopWhy))
	if f.Scheduler != "" {
		fmt.Fprintf(&b, "**Ran out first:** %s. The scheduler said: `%s`\n\n", f.RanOut, strings.ReplaceAll(f.Scheduler, "`", "'"))
	}
	fmt.Fprintf(&b, "**Apps running at the stop:** %d (%d from the templates and before, %d fill apps). Sleeping, holding no pods: %s.\n\n", f.AppsUp, f.BaseApps, f.FillApps, listOrNone(f.Sleeping))
	if s := f.Requested; s != nil {
		b.WriteString("| At the stop | CPU | Memory |\n|---|---|---|\n")
		fmt.Fprintf(&b, "| Node allocatable | %s | %s |\n", cores(s.AllocCPUm), gib(s.AllocMemB))
		fmt.Fprintf(&b, "| Asked for by %d placed pods | %s (%s) | %s (%s) |\n", s.PodsRunning, cores(s.ReqCPUm), pct(s.ReqCPUm, s.AllocCPUm), gib(s.ReqMemB), pct(s.ReqMemB, s.AllocMemB))
		if u := f.Used; u != nil {
			fmt.Fprintf(&b, "| Used by the node (metrics-server) | %s (%s) | %s (%s) |\n", cores(u.NodeCPUm), pct(u.NodeCPUm, s.AllocCPUm), gib(u.NodeMemB), pct(u.NodeMemB, s.AllocMemB))
			fmt.Fprintf(&b, "| Used by the pods, summed per namespace | %s | %s |\n", cores(u.PodsCPUm), gib(u.PodsMemB))
		}
		b.WriteString("\n")
	}
	if f.Used == nil && f.UsedNote != "" {
		fmt.Fprintf(&b, "Use: %s\n\n", esc(f.UsedNote))
	}
	b.WriteString("| Fill app | Recipe | State | Time | Asks CPU | Asks memory | Uses CPU | Uses memory |\n|---|---|---|---|---|---|---|---|\n")
	for _, a := range f.Apps {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s |\n", a.Name, a.Recipe, a.State, (time.Duration(a.Seconds) * time.Second).String(), cores(a.ReqCPUm), gib(a.ReqMemB), cores(a.UseCPUm), gib(a.UseMemB))
	}
	fmt.Fprintf(&b, "| **Average per running fill app** | | | | %s | %s | %s | %s |\n\n", cores(f.AvgReqCPUm), gib(f.AvgReqMemB), cores(f.AvgUseCPUm), gib(f.AvgUseMemB))
	if u := f.Used; u != nil {
		b.WriteString("<details><summary>Use by namespace</summary>\n\n| Namespace | Pods | CPU | Memory |\n|---|---|---|---|\n")
		for _, x := range u.Namespaces {
			fmt.Fprintf(&b, "| %s | %d | %s | %s |\n", x.Namespace, x.Pods, cores(x.CPUm), gib(x.MemB))
		}
		b.WriteString("\n</details>\n\n")
	}
	if c := f.SharedPG; c != nil {
		b.WriteString(c.markdown())
	} else if f.SharedPGNote != "" {
		fmt.Fprintf(&b, "Shared PostgreSQL connections: %s\n\n", esc(f.SharedPGNote))
	}
	if e := f.Estimate; e != nil {
		fmt.Fprintf(&b, "**Estimate for a %s server: %d apps**, limited by %s.\n\n", e.Server, e.Apps, e.Limit)
		fmt.Fprintf(&b, "Assumed: %s. Measured base (everything but the fill apps: the system, the gateway, the building blocks and the %d apps before the fill): %s CPU, %s. ", e.Assumption, e.BaseApps, cores(e.BaseCPUm), gib(e.BaseMemB))
		fmt.Fprintf(&b, "Per fill app, as requested: %s CPU, %s. ", cores(e.PerAppCPUm), gib(e.PerAppMemB))
		fmt.Fprintf(&b, "More apps that fit: %d by CPU, %d by memory; %d + %d = %d.", e.FitByCPU, e.FitByMem, e.BaseApps, min(e.FitByCPU, e.FitByMem), e.Apps)
		if e.Apps > gateway.DefaultMaxApps {
			fmt.Fprintf(&b, " A workspace holds at most %d apps by default, a ceiling against runaway installs, so the gateway stops before the server is full.", gateway.DefaultMaxApps)
		}
		b.WriteString("\n\n")
	} else {
		b.WriteString("No estimate: no fill app ran.\n\n")
	}
	for _, n := range f.Notes {
		fmt.Fprintf(&b, "- %s\n", esc(n))
	}
	if len(f.Notes) > 0 {
		b.WriteString("\n")
	}
	return b.String()
}
