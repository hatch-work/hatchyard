//go:build live

// The fill phase of the templates live test: after the templates and the
// wake time, it keeps installing ordinary apps, one at a time, the way the
// console's app page installs a single app, until the server has no room
// for the next one: the gateway refuses it, or a pod cannot be placed. It measures how many apps fit on the runner's node,
// what they ask for and what they use, and projects that onto a server of
// 4 vCPU and 12 GB. An app that starts data instances of its own (a valkey,
// a temporal, a postgres of its own) is installed with them, the way any
// install does it; its numbers count them, and each instance is also
// measured apart, by the recipe that made it.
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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/hatch-work/hatchyard/internal/engine"
	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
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
// server's shared databases. fillRecipesEnv may name heavier ones that
// start data instances of their own, or that need a credential, which
// the fill makes up.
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
	stopCrash     = "crash"      // an app kept crashing past fillAppLimit; the job fails
	stopCap       = "cap"        // fillHardCap apps installed
	stopTime      = "time"       // the phase's or the test's time is short
	stopNoAddress = "no-address" // no recipe left whose address is free
)

// tmplFill is what the fill phase found.
type tmplFill struct {
	Recipes []string `json:"recipes"`
	// Notes say which recipes were left out, and why.
	Notes []string `json:"notes,omitempty"`
	// FakeCredentials are the recipes that ran on made-up values for the
	// credentials they cannot do without, so their numbers are of an app
	// that never reached the service the credential is for.
	FakeCredentials []string      `json:"fake_credentials,omitempty"`
	Apps            []tmplFillApp `json:"apps"`
	Seconds         int           `json:"seconds"`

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

	// PerRecipe is, per recipe, what its instances in the running fill
	// apps asked for and used at most: the app recipes and the data
	// recipes the apps started for themselves, each apart.
	PerRecipe map[string]*tmplRecipeUse `json:"per_recipe,omitempty"`

	Estimate *tmplEstimate `json:"estimate,omitempty"`
}

// tmplRecipeUse is one recipe's instances in the running fill apps.
type tmplRecipeUse struct {
	Copies     int   `json:"copies"`
	MaxUseCPUm int64 `json:"max_used_cpu_m"`
	MaxUseMemB int64 `json:"max_used_memory_bytes"`
	MaxReqCPUm int64 `json:"max_requested_cpu_m"`
	MaxReqMemB int64 `json:"max_requested_memory_bytes"`
}

// tmplFillApp is one app the phase installed.
type tmplFillApp struct {
	Name    string `json:"name"`
	Recipe  string `json:"recipe"`
	State   string `json:"state"`
	Up      bool   `json:"up"`
	Seconds int    `json:"seconds"`
	// Restarts counts its containers' restarts by the time it ran, or by
	// the time the fill gave up on it.
	Restarts int `json:"restarts,omitempty"`
	// LastExit is how its container last ended (exit code and reason,
	// such as "137 OOMKilled"), for an app that kept crashing.
	LastExit string `json:"last_exit,omitempty"`
	// What the whole app asks for and uses: every pod of its namespace,
	// the data instances it started for itself included, as they take
	// room on the server with it.
	ReqCPUm int64 `json:"requested_cpu_m"`
	ReqMemB int64 `json:"requested_memory_bytes"`
	UseCPUm int64 `json:"used_cpu_m"`
	UseMemB int64 `json:"used_memory_bytes"`
	// Components splits that by instance: the app itself (role app) and
	// each data instance of its own (role data), by the recipe that made
	// it.
	Components []tmplFillPart `json:"components,omitempty"`
}

// tmplFillPart is one instance of a fill app: the app or a data instance
// it started for itself, told apart by the labels the installer puts on
// their pods (generate.LabelApp, generate.LabelRecipe).
type tmplFillPart struct {
	Instance string `json:"instance"`
	Recipe   string `json:"recipe"`
	Role     string `json:"role"` // "app" or "data"
	Pods     int    `json:"pods"`
	ReqCPUm  int64  `json:"requested_cpu_m"`
	ReqMemB  int64  `json:"requested_memory_bytes"`
	UseCPUm  int64  `json:"used_cpu_m"`
	UseMemB  int64  `json:"used_memory_bytes"`
}

// tmplUsage is what the node and the pods use, from metrics-server.
type tmplUsage struct {
	NodeCPUm   int64       `json:"node_cpu_m"`
	NodeMemB   int64       `json:"node_memory_bytes"`
	PodsCPUm   int64       `json:"pods_cpu_m"`
	PodsMemB   int64       `json:"pods_memory_bytes"`
	Namespaces []tmplNSUse `json:"namespaces"`
	// pods is each pod's use, by namespace/name.
	pods map[string]podUse
}

// podUse is one pod's use, from metrics-server.
type podUse struct{ CPUm, MemB int64 }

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
		t.Fatalf("None of the fill recipes (%s) can be installed alone on this checkout:\n%s\nPick recipes whose requirements have no first-run setup or credential of their own.", strings.Join(list, ", "), strings.Join(f.Notes, "\n"))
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
	if f.Stop == stopCrash {
		// Measured, but never green: a fill app that cannot run is a
		// fault in its recipe or its size.
		t.Errorf("%s", f.StopWhy)
	}
}

// fillCandidates are the recipes of list this checkout can install alone
// at size small. A credential the app cannot do without gets made-up
// values, as in the app smoke test, and the fill names those recipes in
// FakeCredentials: the app starts and idles, but never reaches the
// service the credential is for. What a recipe
// requires is either on the server's shared databases or, as on any
// install, started by the app itself as data instances of its own (valkey,
// temporal, a postgres of its own); the gateway and the installer decide
// which, and the fill measures each instance apart. A requirement the
// installer cannot start on its own (a first-run setup or a credential of
// its own) still leaves the recipe out.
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
		var fake []string
		for _, nd := range rec.Needs {
			if !nd.Optional {
				fake = append(fake, nd.Type)
			}
		}
		var own []string
		for _, q := range rec.Requires {
			if shareddb.Decide(q, r.recs).Shared {
				continue
			}
			if w := ownDataProblem(r.recs, q.Recipe, 1); w != "" {
				why = w
			}
			own = append(own, q.Recipe)
		}
		if why != "" {
			f.Notes = append(f.Notes, n+": left out, "+why+".")
			continue
		}
		if len(fake) > 0 {
			f.FakeCredentials = append(f.FakeCredentials, n)
			f.Notes = append(f.Notes, fmt.Sprintf("%s: runs on made-up values for %s; it idles without reaching that service.", n, strings.Join(fake, ", ")))
		}
		if len(own) > 0 {
			f.Notes = append(f.Notes, fmt.Sprintf("%s: each copy starts its own %s; the fill counts them with the app and measures each apart.", n, strings.Join(own, ", ")))
		}
		out = append(out, n)
	}
	return out
}

// ownDataProblem says why the installer cannot start the recipe dep as a
// data instance of an app's own, as it does on any install, or "": the
// same checks the installer makes, so the fill leaves the app out rather
// than fail on it. depth is dep's depth below the app.
func ownDataProblem(recs map[string]*recipes.Recipe, dep string, depth int) string {
	if depth > engine.MaxDepth {
		return fmt.Sprintf("what it requires goes more than %d deep", engine.MaxDepth)
	}
	d := recs[dep]
	switch {
	case d == nil:
		return "it requires " + dep + ", which this checkout does not ship"
	case d.Bootstrap != nil:
		return "it requires " + dep + ", which has a first-run setup of its own"
	case len(d.RequiredCredentialFields()) > 0:
		return "it requires " + dep + ", which needs a credential of its own"
	}
	// What a data instance requires is always its own too.
	for _, q := range d.Requires {
		if w := ownDataProblem(recs, q.Recipe, depth+1); w != "" {
			return w
		}
	}
	return ""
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
				// The fill stops here and still measures the apps that
				// ran; fill fails the job once they are measured.
				fa.State, fa.Restarts, fa.LastExit = "crashed", r.restarts(a.Namespace), r.lastExit(a.Namespace)
				why := fmt.Sprintf("The fill app %s was not running %s after its request, and not for room on the node: its container kept crashing (%d restarts, last exit %s). Last seen: %s", name, fillAppLimit, fa.Restarts, fa.LastExit, lastCrash)
				t.Log(why)
				return done(), &fillStop{kind: stopCrash, why: why}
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

// lastExit says how the most restarted container in the namespace last
// ended, as "<exit code> <reason>", or "" when none has ended.
func (r *tmplRun) lastExit(ns string) string {
	if ns == "" {
		return ""
	}
	pods, err := r.kube.CoreV1().Pods(ns).List(r.ctx, metav1.ListOptions{})
	if err != nil {
		return ""
	}
	return podsLastExit(pods.Items)
}

// podsLastExit is lastExit's choice among pods.
func podsLastExit(pods []corev1.Pod) string {
	out, most := "", int32(-1)
	for _, p := range pods {
		for _, cs := range append(append([]corev1.ContainerStatus(nil), p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
			if term := cs.LastTerminationState.Terminated; term != nil && cs.RestartCount > most {
				out, most = strings.TrimSpace(fmt.Sprintf("%d %s", term.ExitCode, term.Reason)), cs.RestartCount
			}
		}
	}
	return out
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
	// Each fill namespace's pods, to split each app by instance.
	podsNS := map[string][]fillPod{}
	if pods, err := r.kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{}); err != nil {
		f.Notes = append(f.Notes, "The fill apps' pods could not be listed, so no app is split by instance: "+err.Error()+".")
	} else {
		for _, p := range pods.Items {
			if !fillNS[p.Namespace] || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
				continue
			}
			cpu, mem := podRequests(p)
			podsNS[p.Namespace] = append(podsNS[p.Namespace], fillPod{
				Namespace: p.Namespace, Name: p.Name, Instance: p.Labels[generate.LabelApp], Recipe: p.Labels[generate.LabelRecipe],
				Placed: p.Spec.NodeName != "", ReqCPUm: cpu, ReqMemB: mem,
			})
		}
	}
	use, err := r.usage(up)
	var perPod map[string]podUse
	if err != nil {
		f.UsedNote = "Not read: metrics-server did not answer (" + err.Error() + ")."
		t.Logf("What the pods use could not be read: %v", err)
	} else {
		perPod = use.pods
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
	for i, a := range f.Apps {
		f.Apps[i].Components = fillParts(a.Name, a.Recipe, podsNS[byName[a.Name].Namespace], perPod)
	}
	f.PerRecipe = perRecipe(f.Apps)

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

// fillPod is one pod of a fill app's namespace: the instance and recipe
// its labels name, and what it asks for.
type fillPod struct {
	Namespace, Name  string
	Instance, Recipe string
	Placed           bool
	ReqCPUm, ReqMemB int64
}

// fillParts splits the pods of the fill app app (of recipe recipe) by the
// instance that made them: the app itself first, then each data instance
// of its own by name. A pod's requests count only once it is placed, as
// in the snapshot; its use comes from use, by namespace/name (nil when
// metrics-server did not answer). A pod with no app label counts with the
// app.
func fillParts(app, recipe string, pods []fillPod, use map[string]podUse) []tmplFillPart {
	by := map[string]*tmplFillPart{}
	for _, p := range pods {
		inst := p.Instance
		if inst == "" {
			inst = app
		}
		x := by[inst]
		if x == nil {
			x = &tmplFillPart{Instance: inst, Recipe: p.Recipe, Role: "data"}
			if inst == app {
				x.Role, x.Recipe = "app", recipe
			}
			by[inst] = x
		}
		if x.Recipe == "" {
			x.Recipe = p.Recipe
		}
		x.Pods++
		if p.Placed {
			x.ReqCPUm += p.ReqCPUm
			x.ReqMemB += p.ReqMemB
		}
		u := use[p.Namespace+"/"+p.Name]
		x.UseCPUm += u.CPUm
		x.UseMemB += u.MemB
	}
	out := make([]tmplFillPart, 0, len(by))
	for _, x := range by {
		if x.Recipe == "" {
			x.Recipe = "unknown"
		}
		out = append(out, *x)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Role == "app") != (out[j].Role == "app") {
			return out[i].Role == "app"
		}
		return out[i].Instance < out[j].Instance
	})
	return out
}

// perRecipe is, per recipe, its instances in the running fill apps and
// the most any of them asked for and used, or nil when none ran.
func perRecipe(apps []tmplFillApp) map[string]*tmplRecipeUse {
	out := map[string]*tmplRecipeUse{}
	for _, a := range apps {
		if !a.Up {
			continue
		}
		for _, c := range a.Components {
			x := out[c.Recipe]
			if x == nil {
				x = &tmplRecipeUse{}
				out[c.Recipe] = x
			}
			x.Copies++
			x.MaxUseCPUm = max(x.MaxUseCPUm, c.UseCPUm)
			x.MaxUseMemB = max(x.MaxUseMemB, c.UseMemB)
			x.MaxReqCPUm = max(x.MaxReqCPUm, c.ReqCPUm)
			x.MaxReqMemB = max(x.MaxReqMemB, c.ReqMemB)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// recipeNames is m's recipes in order.
func recipeNames(m map[string]*tmplRecipeUse) []string {
	out := make([]string, 0, len(m))
	for n := range m {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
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
	u := &tmplUsage{pods: map[string]podUse{}}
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
		u.pods[ns+"/"+p.GetName()] = podUse{CPUm: cpu, MemB: mem}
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
	case stopCrash:
		return fmt.Sprintf("an app kept crashing for %s", fillAppLimit)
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
		if len(a.Components) > 1 {
			for _, c := range a.Components {
				fmt.Fprintf(&b, "      %-30s %-16s %-4s asks %s CPU, %s; uses %s CPU, %s\n", c.Instance, c.Recipe, c.Role, cores(c.ReqCPUm), gib(c.ReqMemB), cores(c.UseCPUm), gib(c.UseMemB))
			}
		}
	}
	for _, n := range recipeNames(f.PerRecipe) {
		x := f.PerRecipe[n]
		fmt.Fprintf(&b, "  recipe %-16s %d running; at most asks %s CPU, %s; uses %s CPU, %s\n", n, x.Copies, cores(x.MaxReqCPUm), gib(x.MaxReqMemB), cores(x.MaxUseCPUm), gib(x.MaxUseMemB))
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
	if len(f.PerRecipe) > 0 {
		b.WriteString("Per recipe, each instance apart (an app's data instances of its own under their own recipe):\n\n")
		b.WriteString("| Recipe | Running | Most asked CPU | Most asked memory | Most used CPU | Most used memory |\n|---|---|---|---|---|---|\n")
		for _, n := range recipeNames(f.PerRecipe) {
			x := f.PerRecipe[n]
			fmt.Fprintf(&b, "| %s | %d | %s | %s | %s | %s |\n", n, x.Copies, cores(x.MaxReqCPUm), gib(x.MaxReqMemB), cores(x.MaxUseCPUm), gib(x.MaxUseMemB))
		}
		b.WriteString("\n")
	}
	var split bool
	for _, a := range f.Apps {
		split = split || len(a.Components) > 1
	}
	if split {
		b.WriteString("<details><summary>Fill apps split by instance</summary>\n\n| Fill app | Instance | Recipe | Role | Asks CPU | Asks memory | Uses CPU | Uses memory |\n|---|---|---|---|---|---|---|---|\n")
		for _, a := range f.Apps {
			for _, c := range a.Components {
				fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s |\n", a.Name, c.Instance, c.Recipe, c.Role, cores(c.ReqCPUm), gib(c.ReqMemB), cores(c.UseCPUm), gib(c.UseMemB))
			}
		}
		b.WriteString("\n</details>\n\n")
	}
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

// These check the fill's pure helpers; they need no cluster:
// go test -tags live -run 'TestFill(Parts|PerRecipe|OwnData)' ./internal/livetest/

func TestFillPartsSplitsByInstance(t *testing.T) {
	ns := "app-fill-01-immich"
	pods := []fillPod{
		{Namespace: ns, Name: "web-1", Instance: "fill-01-immich", Recipe: "immich", Placed: true, ReqCPUm: 100, ReqMemB: 300},
		{Namespace: ns, Name: "web-2", Instance: "fill-01-immich", Recipe: "immich", Placed: true, ReqCPUm: 50, ReqMemB: 100},
		{Namespace: ns, Name: "pg-0", Instance: "fill-01-immich-d-db", Recipe: "immich-postgres", Placed: true, ReqCPUm: 200, ReqMemB: 500},
		{Namespace: ns, Name: "kv-0", Instance: "fill-01-immich-d-cache", Recipe: "valkey", Placed: false, ReqCPUm: 10, ReqMemB: 64},
		{Namespace: ns, Name: "job-x"},
	}
	use := map[string]podUse{ns + "/web-1": {CPUm: 7, MemB: 1000}, ns + "/web-2": {CPUm: 3, MemB: 500}, ns + "/pg-0": {CPUm: 5, MemB: 2000}, ns + "/kv-0": {CPUm: 1, MemB: 40}}
	got := fillParts("fill-01-immich", "immich", pods, use)
	want := []tmplFillPart{
		{Instance: "fill-01-immich", Recipe: "immich", Role: "app", Pods: 3, ReqCPUm: 150, ReqMemB: 400, UseCPUm: 10, UseMemB: 1500},
		{Instance: "fill-01-immich-d-cache", Recipe: "valkey", Role: "data", Pods: 1, UseCPUm: 1, UseMemB: 40},
		{Instance: "fill-01-immich-d-db", Recipe: "immich-postgres", Role: "data", Pods: 1, ReqCPUm: 200, ReqMemB: 500, UseCPUm: 5, UseMemB: 2000},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("fillParts:\n got %+v\nwant %+v", got, want)
	}
	// No use read: the requests still split.
	if got := fillParts("fill-01-immich", "immich", pods, nil); got[0].UseMemB != 0 || got[0].ReqMemB != 400 {
		t.Fatalf("without use: %+v", got[0])
	}
	if got := fillParts("a", "r", nil, nil); len(got) != 0 {
		t.Fatalf("no pods: %+v", got)
	}
}

func TestFillPerRecipeTakesTheMost(t *testing.T) {
	apps := []tmplFillApp{
		{Name: "a1", Recipe: "immich", Up: true, Components: []tmplFillPart{
			{Recipe: "immich", Role: "app", UseCPUm: 10, UseMemB: 100, ReqCPUm: 1, ReqMemB: 9},
			{Recipe: "valkey", Role: "data", UseCPUm: 2, UseMemB: 20},
		}},
		{Name: "a2", Recipe: "immich", Up: true, Components: []tmplFillPart{
			{Recipe: "immich", Role: "app", UseCPUm: 5, UseMemB: 300, ReqCPUm: 2, ReqMemB: 3},
			{Recipe: "valkey", Role: "data", UseCPUm: 4, UseMemB: 10},
		}},
		{Name: "a3", Recipe: "immich", Up: false, Components: []tmplFillPart{{Recipe: "immich", UseMemB: 9999}}},
	}
	got := perRecipe(apps)
	if im := got["immich"]; im == nil || *im != (tmplRecipeUse{Copies: 2, MaxUseCPUm: 10, MaxUseMemB: 300, MaxReqCPUm: 2, MaxReqMemB: 9}) {
		t.Fatalf("immich: %+v", im)
	}
	if v := got["valkey"]; v == nil || *v != (tmplRecipeUse{Copies: 2, MaxUseCPUm: 4, MaxUseMemB: 20}) {
		t.Fatalf("valkey: %+v", v)
	}
	if fmt.Sprint(recipeNames(got)) != "[immich valkey]" {
		t.Fatalf("names: %v", recipeNames(got))
	}
	if perRecipe(apps[2:]) != nil {
		t.Fatal("no running app: want nil")
	}
}

func TestFillOwnDataProblem(t *testing.T) {
	recs := map[string]*recipes.Recipe{
		"valkey":   {Name: "valkey"},
		"postgres": {Name: "postgres"},
		"temporal": {Name: "temporal", Requires: []recipes.Require{{Recipe: "postgres", As: "db"}}},
		"setup":    {Name: "setup", Bootstrap: &recipes.Bootstrap{}},
		"wraps":    {Name: "wraps", Requires: []recipes.Require{{Recipe: "setup", As: "s"}}},
		"loop":     {Name: "loop", Requires: []recipes.Require{{Recipe: "loop", As: "l"}}},
	}
	for dep, want := range map[string]string{
		"valkey":   "",
		"temporal": "",
		"missing":  "does not ship",
		"setup":    "first-run setup",
		"wraps":    "first-run setup",
		"loop":     "deep",
	} {
		got := ownDataProblem(recs, dep, 1)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: got %q, want %q", dep, got, want)
		}
	}
}

// A recipe whose only blocker is a credential it cannot do without runs
// on made-up values and is named in FakeCredentials; others are not.
func TestFillCandidatesFakeCredentials(t *testing.T) {
	recs, err := recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	r := &tmplRun{t: t, recs: recs}
	f := &tmplFill{}
	got := r.fillCandidates(f, []string{"open-webui", "umami"})
	if fmt.Sprint(got) != "[open-webui umami]" {
		t.Fatalf("candidates: %v, notes %q", got, f.Notes)
	}
	if fmt.Sprint(f.FakeCredentials) != "[open-webui]" {
		t.Fatalf("fake credentials: %v", f.FakeCredentials)
	}
	if !strings.Contains(strings.Join(f.Notes, "\n"), "open-webui: runs on made-up values for openai.api_key") {
		t.Fatalf("notes: %q", f.Notes)
	}
}

func TestFillPodsLastExit(t *testing.T) {
	pod := func(restarts int32, code int32, reason string) corev1.Pod {
		cs := corev1.ContainerStatus{Name: "app", RestartCount: restarts}
		if reason != "" || code != 0 {
			cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: code, Reason: reason}
		}
		return corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{cs}}}
	}
	if got := podsLastExit([]corev1.Pod{pod(0, 0, "")}); got != "" {
		t.Fatalf("no exit: %q", got)
	}
	if got := podsLastExit([]corev1.Pod{pod(1, 1, "Error"), pod(4, 137, "OOMKilled")}); got != "137 OOMKilled" {
		t.Fatalf("most restarted: %q", got)
	}
	if stopWords(stopCrash) == stopWords("") {
		t.Fatal("stopCrash has no words")
	}
}
