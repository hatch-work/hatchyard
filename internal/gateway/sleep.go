package gateway

// Sleeping apps (lean servers). An app nobody has used for its sleep time
// is stopped to free its memory, and the next visit starts it again:
//
//   - Idle: app traffic goes through Traefik straight to the app, never
//     through the gateway. Once a minute the gateway reads Traefik's
//     request counters (its Prometheus metrics, per Traefik service; see
//     sleep_metrics.go) and maps each app's Ingress backends to them. A
//     counter that moved is a visit. HEAD and OPTIONS requests are left
//     out (uptime checks use them), and the kubelet's own probes never
//     pass Traefik, so they never count. No counters, no sleep: an app is
//     only stopped while the gateway can see its traffic.
//   - Sleep: the app's record goes to sleeping first, with the replicas
//     of each of its workloads; then its addresses are routed to the
//     gateway's waker (one Ingress, hatchyard-waker, in the gateway's own
//     namespace, that outranks the app's own Ingresses); then its
//     workloads are scaled to 0. Its own Ingresses are never touched.
//     Every workload with the app's id goes: the app and the instances of
//     its own it installed (a database of its own sleeps with its app,
//     never on its own). The shared database instances are in
//     hatchyard-data, which is no app's, and never sleep.
//   - Wake: a visit reaches the waker (waker.go), which starts the wake
//     and answers with a short page that reloads itself. The workloads go
//     back to their replicas; once every one is ready the record goes back
//     to running and the waker lets go of the addresses.
//   - Reconcile: every minute, and after a restart, the records say what
//     must be true: a sleeping app has its workloads at 0 and its
//     addresses on the waker, a waking one is watched until it is ready,
//     and any other app is not on the waker. An app the agent works on
//     (it reported a state) loses its sleep record: the agent's run owns
//     its workloads, and an upgrade starts it again.
//
// Sleep is a no-op in IP mode, where apps are not served yet.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// withSleepRecord says an app in state s may hold a sleep record: it
// sleeps or wakes ("sleeping"), or a person started it after a stop and
// it is not ready yet ("starting", appctl.go). Both wake the same way.
func withSleepRecord(s string) bool { return s == "sleeping" || s == "starting" }

// Sleep phases (AppAsleep.Phase).
const (
	phaseSleeping = "sleeping"
	phaseWaking   = "waking"
)

// Defaults of SleepOptions.
const (
	defaultSleepTick   = time.Minute
	defaultWakeTimeout = 10 * time.Minute
	defaultWakePoll    = 2 * time.Second
	// lastRequestStep is how far a seen request must move LastRequest
	// before it is written to the store again.
	lastRequestStep = time.Minute
)

// Workload is one Deployment, StatefulSet or Argo Rollout of an app
// (Kind "Deployment", "StatefulSet" or "Rollout").
type Workload struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Replicas is what it asks for now (spec.replicas).
	Replicas int32 `json:"replicas"`
	// Ready says every replica it asks for is ready on its newest
	// version; always true at 0.
	Ready bool `json:"ready"`
}

// Key is "Kind/name", the key of AppAsleep.Replicas.
func (w Workload) Key() string { return w.Kind + "/" + w.Name }

// SleepCluster is what sleeping and waking does to the cluster. The
// gateway's service account may do only this: scale workloads in app
// namespaces, and write the one waker Ingress in its own namespace
// (internal/cluster/gateway.go). tools/kube implements it.
type SleepCluster interface {
	// Workloads lists the app's workloads: those in ns labelled with its
	// id, after checking ns is the app's own.
	Workloads(ctx context.Context, ns, appID string) ([]Workload, error)
	// Scale sets one workload's replicas.
	Scale(ctx context.Context, ns, appID, kind, name string, replicas int32) error
	// Restart replaces one Deployment's or Rollout's pods, the way
	// kubectl rollout restart does (appctl.go).
	Restart(ctx context.Context, ns, appID, kind, name string) error
	// IngressServices names the Traefik services of the app's Ingress
	// backends ("<ns>-<service>-<port>"), as Traefik's counters name them.
	IngressServices(ctx context.Context, ns, appID string) ([]string, error)
	// WakerHosts lists the hosts the waker Ingress routes to the gateway;
	// SetWakerHosts makes it route exactly these (none: no waker).
	WakerHosts(ctx context.Context) ([]string, error)
	SetWakerHosts(ctx context.Context, hosts []string) error
	// TunnelWakerHosts and SetTunnelWakerHosts are the same for the
	// waker's second Ingress, on the tunnel entry point behind the
	// tunnel allow list of workspace: the hosts of apps reached only
	// through the private network, which the public one never routes.
	// TunnelWakerHosts also says the workspace the Ingress routes for
	// ("" when its middleware or entry point is not that workspace's).
	TunnelWakerHosts(ctx context.Context) ([]string, string, error)
	SetTunnelWakerHosts(ctx context.Context, workspace string, hosts []string) error
}

// RequestCounter reads how many requests each Traefik service has served
// since Traefik started, leaving out HEAD and OPTIONS.
type RequestCounter func(ctx context.Context) (map[string]float64, error)

// SleepOptions turns sleeping on (SetSleep).
type SleepOptions struct {
	Cluster  SleepCluster
	Requests RequestCounter
	// Tick is how often traffic is read and the records reconciled (1m);
	// WakeTimeout how long a wake may take before the app counts as
	// failed (10m); WakePoll how often a wake looks again (2s).
	Tick, WakeTimeout, WakePoll time.Duration
	// Log gets the sleeper's lines; nil means slog.Default().
	Log *slog.Logger
}

// sleepState is the sleeper's memory. Everything that changes an app's
// sleep holds mu, so a wake and a tick never cross.
type sleepState struct {
	mu   sync.Mutex
	opts SleepOptions
	on   bool
	// ctx is the sleeper's lifetime (RunSleeper), for wakes started by a
	// visit; started is when it began.
	ctx     context.Context
	started time.Time
	// counts are each app's request counters at the last read, seen the
	// last time an app's counters moved, and baseline whether the last
	// read worked (the first one after a failure only takes a baseline).
	counts   map[string]float64
	seen     map[string]time.Time
	baseline bool
	// watching are the apps a wake is being watched for.
	watching map[string]bool
	// kick asks the loop for a reconcile now.
	kick chan struct{}
	// table maps every app host to its app, for the waker.
	table atomic.Pointer[map[string]wakerEntry]
	// wakes limits how often visits may start wakes, across apps;
	// visitors limits the waker's answers per address.
	wakes    *rate.Limiter
	vmu      sync.Mutex
	visitors map[string]*rate.Limiter
}

// SetSleep turns sleeping apps on with a cluster and Traefik's counters.
// Without it (tests, a gateway outside the cluster) no app ever sleeps,
// and in IP mode it does nothing.
func (g *Gateway) SetSleep(o SleepOptions) {
	if g.ipMode() || o.Cluster == nil || o.Requests == nil {
		return
	}
	if o.Tick <= 0 {
		o.Tick = defaultSleepTick
	}
	if o.WakeTimeout <= 0 {
		o.WakeTimeout = defaultWakeTimeout
	}
	if o.WakePoll <= 0 {
		o.WakePoll = defaultWakePoll
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	g.traffic.mu.Lock()
	g.traffic.cluster = o.Cluster
	g.traffic.mu.Unlock()
	s := &g.sleep
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts, s.on = o, true
	s.ctx = context.Background()
	s.counts, s.seen, s.watching = map[string]float64{}, map[string]time.Time{}, map[string]bool{}
	s.kick = make(chan struct{}, 1)
	s.wakes = rate.NewLimiter(rate.Every(10*time.Second), 6)
	s.visitors = map[string]*rate.Limiter{}
}

func (g *Gateway) sleepOn() bool {
	g.sleep.mu.Lock()
	defer g.sleep.mu.Unlock()
	return g.sleep.on
}

// RunSleeper reconciles and puts idle apps to sleep every tick until ctx
// ends. It returns at once when sleeping is off.
func (g *Gateway) RunSleeper(ctx context.Context) {
	s := &g.sleep
	s.mu.Lock()
	if !s.on {
		s.mu.Unlock()
		return
	}
	s.ctx, s.started = ctx, g.now()
	tick, kick := s.opts.Tick, s.kick
	s.mu.Unlock()
	t := time.NewTicker(tick)
	defer t.Stop()
	g.SleepTick(ctx)
	for {
		select {
		case <-ctx.Done():
			// What waits of the apps' daily traffic is written now, not
			// lost with the process (traffic_days.go).
			g.trafficDays.flushNow(g.store.AddAppTrafficDays, g.sleepLog())
			return
		case <-t.C:
			g.SleepTick(ctx)
		case <-kick:
			g.sleepReconcile(ctx)
		}
	}
}

// kickSleeper asks for a reconcile soon, without waiting.
func (g *Gateway) kickSleeper() {
	s := &g.sleep
	s.mu.Lock()
	k := s.kick
	s.mu.Unlock()
	if k == nil {
		return
	}
	select {
	case k <- struct{}{}:
	default:
	}
}

func (g *Gateway) sleepLog() *slog.Logger {
	if l := g.sleep.opts.Log; l != nil {
		return l
	}
	return slog.Default()
}

// sleepRule is the app's sleep in effect, in this order: built from
// source (a template install: always on, and ArgoCD would start it again
// anyway); called by another app of its stack inside the server, where no
// request passes the waker (always on); the app's own value set through
// the API; the recipe's (recipes.Recipe.AppSleep). An app whose recipe
// left the catalog keeps running.
func (g *Gateway) sleepRule(a App) (d time.Duration, never bool, value, source string) {
	switch {
	case a.Template != "":
		return 0, true, recipes.SleepNever, "template"
	case len(a.ReachedBy) > 0:
		return 0, true, recipes.SleepNever, "stack"
	case a.SleepOverride != "":
		d, never, err := recipes.ParseSleep(a.SleepOverride)
		if err == nil {
			if never {
				return 0, true, recipes.SleepNever, "app"
			}
			return d, false, recipes.FormatSleep(d), "app"
		}
	}
	rule := g.recipeSleep(a)
	return rule.Duration, rule.Never, rule.Value(), "recipe"
}

// recipeSleep is the app's sleep from its recipe and how its requirements
// are met.
func (g *Gateway) recipeSleep(a App) recipes.SleepRule {
	r, ok := g.recipes[a.Recipe]
	if !ok {
		return recipes.SleepRule{Never: true, Why: recipes.SleepWhyRecipe}
	}
	shared := map[string]bool{}
	for _, d := range a.Dependencies {
		if d.Shared {
			shared[d.As] = true
		}
	}
	return r.AppSleep(g.recipes, shared)
}

// fillSleep sets the app's Sleep and SleepSource for an answer. Call it
// after the app's peers are filled in.
func (g *Gateway) fillSleep(a *App) {
	_, _, a.Sleep, a.SleepSource = g.sleepRule(*a)
}

// alwaysOnReason says in plain words why an app keeps running whatever
// its own value says, or "".
func (g *Gateway) alwaysOnReason(a App) string {
	switch {
	case a.Template != "":
		return "it is built from source, and such apps are always on"
	case len(a.ReachedBy) > 0:
		return "another app of its stack calls it inside the server, where a call cannot wake it"
	}
	switch g.recipeSleep(a).Why {
	case recipes.SleepWhyNoAddress:
		return "it has no public address, so no visit could wake it"
	case recipes.SleepWhyCategory:
		return "it is a website, and websites are always on"
	case recipes.SleepWhyDependency:
		return "a part of its own works in the background"
	case recipes.SleepWhyRecipe:
		if g.recipeSleep(a).Never {
			return "it works in the background, with nobody on its page"
		}
	}
	return ""
}

// SetAppSleep sets the app's own sleep: a time from 5m to 24h, "never",
// or "" to go back to its recipe's. A time is refused for an app that
// must keep running. A sleeping app set to never is started.
func (g *Gateway) SetAppSleep(ctx context.Context, keyName, id, value string) (App, error) {
	value, err := g.checkAppSleep(ctx, id, value)
	if err != nil {
		return App{}, err
	}
	if _, err := g.store.UpdateApp(id, func(x *App) error {
		x.SleepOverride = value
		x.UpdatedAt = g.now().UTC()
		return nil
	}); err != nil {
		return App{}, err
	}
	g.audit(ctx, keyName, "apps.sleep.set", fmt.Sprintf(`{"app":%q,"sleep":%q}`, id, value), StatusOK, "")
	out, err := g.GetApp(ctx, id)
	if err != nil {
		return App{}, err
	}
	if _, never, _, _ := g.sleepRule(out); never && out.Asleep != nil && g.Hold() == "" {
		if err := g.startWake(ctx, id, "its sleep was set to never"); err != nil {
			return out, err
		}
		return g.GetApp(ctx, id)
	}
	return out, nil
}

// checkAppSleep checks a sleep value for app id without setting it, and
// returns it as it is kept.
func (g *Gateway) checkAppSleep(ctx context.Context, id, value string) (string, error) {
	value = strings.TrimSpace(value)
	if _, _, err := recipes.ParseSleep(value); err != nil {
		return "", refuse(http.StatusBadRequest, "%s", sentenceOf(err))
	}
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return "", err
	}
	switch {
	case a.State == "removing" || a.State == "removed":
		return "", refuse(http.StatusConflict, "app %s is %s", a.Name, a.State)
	case a.Template != "":
		return "", refuse(http.StatusConflict, "%s cannot sleep: %s.", a.Name, g.alwaysOnReason(a))
	case value != "" && value != recipes.SleepNever:
		if why := g.alwaysOnReason(a); why != "" {
			return "", refuse(http.StatusConflict, "%s cannot sleep: %s. It stays on.", a.Name, why)
		}
	}
	if value != "" {
		d, never, _ := recipes.ParseSleep(value)
		if !never {
			value = recipes.FormatSleep(d)
		}
	}
	return value, nil
}

// WakeApp starts a sleeping app now. It is a no-op for an app that runs or
// already wakes, and is refused for any other: a removed app is never
// started again this way.
func (g *Gateway) WakeApp(ctx context.Context, keyName, id string) (App, error) {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return App{}, err
	}
	switch {
	case a.State == "running" && a.Asleep == nil, a.State == "starting":
		return a, nil
	case a.State != "sleeping" || a.Asleep == nil:
		return App{}, refuse(http.StatusConflict, "app %s is %s, not asleep, so there is nothing to wake", a.Name, a.State)
	}
	if err := g.refuseHeld(); err != nil {
		return App{}, err
	}
	if err := g.startWake(ctx, id, "asked through the API by "+keyName); err != nil {
		return App{}, err
	}
	return g.GetApp(ctx, id)
}

// errSleepSkip stops an UpdateApp whose app changed under it.
var errSleepSkip = errors.New("the app changed")

// SleepTick reads the traffic, reconciles, and puts the apps that have
// had no request for their sleep time to sleep. RunSleeper calls it every
// tick; tests call it directly.
func (g *Gateway) SleepTick(ctx context.Context) {
	s := &g.sleep
	if !g.sleepOn() {
		return
	}
	counts, cerr := s.opts.Requests(ctx)
	// The apps' daily traffic is mapped and written after s.mu is
	// released (deferred first, so it runs last): its store write and
	// cluster reads do not hold up sleep and wakes.
	var keepDays func()
	defer func() {
		if keepDays != nil {
			keepDays()
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	apps, err := g.ListApps(ctx)
	if err != nil {
		g.sleepLog().ErrorContext(ctx, "sleep: the apps could not be read", "kind", "sleep", "install", g.installID, "err", err.Error())
		return
	}
	g.reconcileLocked(ctx, apps)
	defer g.refreshWakerTable()
	now := g.now()
	if cerr != nil {
		if s.baseline {
			g.sleepLog().Warn("sleep: Traefik's request counts could not be read, so no app is put to sleep until they can: " + cerr.Error())
		}
		s.baseline = false
		return
	}
	// known are the services read for each app, which the apps' daily
	// traffic is mapped with too (traffic_days.go).
	known := map[string][]string{}
	for _, a := range apps {
		if !a.Placed || (a.State != "running" && a.State != "sleeping") {
			continue
		}
		svcs, err := s.opts.Cluster.IngressServices(ctx, a.Namespace, a.ID)
		if err != nil {
			s.seen[a.ID] = now // cannot tell: count it as used
			continue
		}
		known[a.ID] = svcs
		var sum float64
		for _, svc := range svcs {
			sum += counts[svc]
		}
		prev, had := s.counts[a.ID]
		switch {
		case !s.baseline:
			// The first read since the gateway started, or since reads
			// failed: what happened before it is not known, so it counts
			// as a visit.
			s.seen[a.ID] = now
		case !had:
			// An app that just started running: its record says when.
			if a.LastRequest.IsZero() {
				s.seen[a.ID] = now
			}
		case sum != prev:
			// The counters moved (or Traefik restarted and they reset).
			s.seen[a.ID] = now
		}
		s.counts[a.ID] = sum
		if seen := s.seen[a.ID]; seen.Sub(a.LastRequest) >= lastRequestStep && a.State == "running" {
			if _, err := g.store.UpdateApp(a.ID, func(x *App) error {
				if seen.After(x.LastRequest) {
					x.LastRequest = seen.UTC()
				}
				return nil
			}); err != nil {
				g.appLog(g.sleepLog(), "sleep", a).ErrorContext(ctx, "sleep: the last request could not be kept", "err", err.Error())
			}
		}
	}
	keepDays = func() { g.keepTrafficDays(ctx, apps, known) }
	first := !s.baseline
	s.baseline = true
	if first {
		return // a baseline only: nothing is known about the time before it
	}
	active, backups, err := g.store.ActiveRequests()
	if err != nil {
		g.sleepLog().ErrorContext(ctx, "sleep: the install queue could not be read, so no app is put to sleep this minute", "kind", "sleep", "install", g.installID, "err", err.Error())
		return
	}
	if backups {
		return // the agent may be working on these apps' data
	}
	for _, a := range apps {
		if a.State != "running" || a.Asleep != nil || !a.Placed || len(a.Hosts) == 0 || active[a.ID] {
			continue
		}
		d, never, value, _ := g.sleepRule(a)
		if never {
			continue
		}
		last := s.started
		for _, t := range []time.Time{a.LastRequest, s.seen[a.ID]} {
			if t.After(last) {
				last = t
			}
		}
		if now.Sub(last) >= d {
			g.putToSleep(ctx, a, value)
		}
	}
}

// sleepReconcile is a reconcile on its own, for a kick.
func (g *Gateway) sleepReconcile(ctx context.Context) {
	s := &g.sleep
	s.mu.Lock()
	defer s.mu.Unlock()
	apps, err := g.ListApps(ctx)
	if err != nil {
		g.sleepLog().ErrorContext(ctx, "sleep: the apps could not be read", "kind", "sleep", "install", g.installID, "err", err.Error())
		return
	}
	g.reconcileLocked(ctx, apps)
	g.refreshWakerTable()
}

// putToSleep stops one idle app: its record first, then its addresses on
// the waker, then its workloads. Holds s.mu.
func (g *Gateway) putToSleep(ctx context.Context, a App, value string) {
	c, log := g.sleep.opts.Cluster, g.sleepLog()
	ws, err := c.Workloads(ctx, a.Namespace, a.ID)
	if err != nil {
		g.appLog(log, "sleep", a).ErrorContext(ctx, "sleep: could not read the app's workloads", "err", err.Error())
		return
	}
	if len(ws) == 0 {
		return
	}
	replicas := map[string]int32{}
	for _, w := range ws {
		replicas[w.Key()] = w.Replicas
	}
	now := g.now().UTC()
	if _, err := g.store.UpdateApp(a.ID, func(x *App) error {
		if x.State != "running" || x.Asleep != nil {
			return errSleepSkip
		}
		x.State = "sleeping"
		x.Message = fmt.Sprintf("Asleep: nobody used it for %s. The next visit starts it again.", value)
		x.Asleep = &AppAsleep{Phase: phaseSleeping, Since: now, Replicas: replicas}
		x.UpdatedAt = now
		return nil
	}); err != nil {
		if !errors.Is(err, errSleepSkip) {
			g.appLog(log, "sleep", a).ErrorContext(ctx, "sleep: could not record the app asleep", "err", err.Error())
		}
		return
	}
	if err := g.applyWaker(ctx); err != nil {
		// Its addresses would answer nothing: it stays up.
		g.appLog(log, "sleep", a).ErrorContext(ctx, "sleep: could not route the app's addresses to the waker, so it keeps running", "err", err.Error())
		if _, err := g.store.UpdateApp(a.ID, func(x *App) error {
			if x.State != "sleeping" || x.Asleep == nil || x.Asleep.Phase != phaseSleeping {
				return errSleepSkip
			}
			x.State, x.Message, x.Asleep, x.UpdatedAt = "running", "", nil, g.now().UTC()
			return nil
		}); err != nil && !errors.Is(err, errSleepSkip) {
			g.appLog(log, "sleep", a).ErrorContext(ctx, "sleep: could not record the app running again after its sleep was undone; the next reconcile looks again", "err", err.Error())
		}
		return
	}
	for _, w := range ws {
		if w.Replicas == 0 {
			continue
		}
		if err := c.Scale(ctx, a.Namespace, a.ID, w.Kind, w.Name, 0); err != nil {
			g.appLog(log, "sleep", a).ErrorContext(ctx, "sleep: could not stop a workload; trying again next minute", "workload", w.Key(), "err", err.Error())
		}
	}
	g.audit(ctx, "", "apps.sleep", fmt.Sprintf(`{"app":%q,"name":%q,"idle":%q}`, a.ID, a.Name, value), StatusOK, "")
	g.appLog(log, "sleep", a).InfoContext(ctx, "sleep: put an idle app to sleep", "idle", value)
}

// startWake starts a sleeping app again: the record to waking, then its
// workloads back to their replicas, then a watch until it is ready. It is
// a no-op for an app that is not asleep or already wakes.
func (g *Gateway) startWake(ctx context.Context, id, why string) error {
	s := &g.sleep
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return nil
	}
	if err := g.refuseHeld(); err != nil {
		// Held (hold.go): nothing is woken, whoever asks.
		return err
	}
	now := g.now().UTC()
	a, err := g.store.UpdateApp(id, func(x *App) error {
		if x.State != "sleeping" || x.Asleep == nil || x.Asleep.Phase != phaseSleeping {
			return errSleepSkip
		}
		x.Asleep.Phase, x.Asleep.WakeStarted = phaseWaking, now
		x.LastRequest = now
		x.Message = "Starting again after a visit."
		x.UpdatedAt = now
		return nil
	})
	switch {
	case errors.Is(err, errSleepSkip):
		if a.Asleep != nil && a.Asleep.Phase == phaseWaking {
			g.watchWakeLocked(a.ID)
		}
		return nil
	case err != nil:
		return err
	}
	s.seen[id] = now
	g.scaleUpLocked(ctx, a)
	g.watchWakeLocked(id)
	g.refreshWakerTable()
	g.audit(ctx, "", "apps.wake", fmt.Sprintf(`{"app":%q,"name":%q,"why":%q}`, a.ID, a.Name, capText(why, 200)), StatusOK, "")
	g.appLog(g.sleepLog(), "wake", a).InfoContext(ctx, "sleep: waking an app", "why", why)
	return nil
}

// rewake starts again an app whose wake timed out (the health check's fix,
// health.go): the record back to waking with the replicas it had before
// it slept, its addresses on the waker, its workloads scaled up, and a
// watch. It does nothing unless the app is still failed and sleeping is on.
func (g *Gateway) rewake(ctx context.Context, id string, replicas map[string]int32) error {
	s := &g.sleep
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return errors.New("sleeping apps are off on this server")
	}
	if err := g.refuseHeld(); err != nil {
		return err
	}
	now := g.now().UTC()
	a, err := g.store.UpdateApp(id, func(x *App) error {
		if x.State != "failed" || x.Asleep != nil {
			return errSleepSkip
		}
		x.State = "sleeping"
		x.Asleep = &AppAsleep{Phase: phaseWaking, Since: now, WakeStarted: now, Replicas: maps.Clone(replicas)}
		x.Message = "Starting again."
		x.UpdatedAt = now
		return nil
	})
	if err != nil {
		if errors.Is(err, errSleepSkip) {
			return errors.New("the app is no longer failed")
		}
		return err
	}
	s.seen[id] = now
	if err := g.applyWaker(ctx); err != nil {
		g.appLog(g.sleepLog(), "wake", a).WarnContext(ctx, "wake: the waker could not take the app's addresses yet; trying again next minute", "err", err.Error())
	}
	g.scaleUpLocked(ctx, a)
	g.watchWakeLocked(id)
	g.refreshWakerTable()
	g.audit(ctx, "", "apps.wake", fmt.Sprintf(`{"app":%q,"name":%q,"why":"its wake timed out; the health check starts it again"}`, a.ID, a.Name), StatusOK, "")
	g.appLog(g.sleepLog(), "wake", a).InfoContext(ctx, "sleep: waking an app again after its wake timed out")
	return nil
}

// scaleUpLocked puts each of a waking app's workloads back to its
// replicas, where it is below them. Once every one it scaled up is
// started, the settings version its new pods load is recorded, as a
// restart's is (env.go).
func (g *Gateway) scaleUpLocked(ctx context.Context, a App) {
	c := g.sleep.opts.Cluster
	ws, err := c.Workloads(ctx, a.Namespace, a.ID)
	if err != nil {
		g.appLog(g.sleepLog(), "wake", a).ErrorContext(ctx, "wake: could not read the app's workloads", "err", err.Error())
		return
	}
	written := g.envWrittenNow(ctx, a)
	scaled, failed := 0, false
	for _, w := range ws {
		want, ok := a.Asleep.Replicas[w.Key()]
		if !ok {
			want = 1 // made while it slept: started like a new one
		}
		if w.Replicas >= want {
			continue
		}
		if err := c.Scale(ctx, a.Namespace, a.ID, w.Kind, w.Name, want); err != nil {
			g.appLog(g.sleepLog(), "wake", a).ErrorContext(ctx, "wake: could not start a workload", "workload", w.Key(), "err", err.Error())
			failed = true
			continue
		}
		scaled++
	}
	// A workload that did not start is tried again by the wake watch,
	// which records the version then.
	if scaled > 0 && !failed {
		g.noteRestart(ctx, a, written)
	}
}

// watchWakeLocked starts the watch of a waking app, once.
func (g *Gateway) watchWakeLocked(id string) {
	s := &g.sleep
	if s.watching[id] {
		return
	}
	s.watching[id] = true
	ctx, poll := s.ctx, s.opts.WakePoll
	g.goBackground(func() {
		// released reports that advanceWake already let go of the watch,
		// under the same lock as its last look. Letting go later, after
		// that lock is released, would leave a gap in which a new wake of
		// the app finds it still watched and starts no watch of its own.
		released := false
		defer func() {
			if released {
				return
			}
			s.mu.Lock()
			delete(s.watching, id)
			s.mu.Unlock()
		}()
		t := time.NewTicker(poll)
		defer t.Stop()
		for {
			over := true
			// A panic ends the watch, logged with its stack; the health
			// check follows a wake that does not end.
			obs.Safely(ctx, "the wake watch of an app", func() {
				over = g.advanceWake(ctx, id)
				released = over
			})
			if over {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
}

// advanceWake looks once at a waking app: once every workload is ready
// it runs again and the waker lets go of its addresses; past the wake
// timeout it has failed. It reports whether the wake is over; when it
// is, the app is no longer marked watched, in the same hold of the lock.
func (g *Gateway) advanceWake(ctx context.Context, id string) (over bool) {
	s := &g.sleep
	s.mu.Lock()
	defer func() {
		if over {
			delete(s.watching, id)
		}
		s.mu.Unlock()
	}()
	a, _, err := g.store.GetApp(id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		g.sleepLog().ErrorContext(ctx, "wake: could not read a waking app; its watch ends and the health check follows it", "kind", "wake", "app", id, "install", g.installID, "err", err.Error())
	}
	if err != nil || !withSleepRecord(a.State) || a.Asleep == nil || a.Asleep.Phase != phaseWaking {
		return true
	}
	ws, err := s.opts.Cluster.Workloads(ctx, a.Namespace, a.ID)
	if err != nil {
		g.appLog(g.sleepLog(), "wake", a).WarnContext(ctx, "wake: could not read the app's workloads", "err", err.Error())
		return false
	}
	ready, below := len(ws) > 0, false
	var waiting []string
	for _, w := range ws {
		want, ok := a.Asleep.Replicas[w.Key()]
		if !ok {
			want = 1
		}
		if w.Replicas < want {
			below = true
		}
		if w.Replicas < want || !w.Ready {
			ready = false
			waiting = append(waiting, w.Key())
		}
	}
	now := g.now().UTC()
	switch {
	case ready:
		deployBy := ""
		if _, err := g.store.UpdateApp(id, func(x *App) error {
			if !withSleepRecord(x.State) || x.Asleep == nil || x.Asleep.Phase != phaseWaking {
				return errSleepSkip
			}
			deployBy = x.Asleep.DeployAfter
			state, msg := "running", ""
			if x.Asleep.Resume != "" {
				// Started after a stop while it waited for its setup:
				// it waits for it again.
				state, msg = x.Asleep.Resume, x.Asleep.ResumeMessage
			}
			x.State, x.Message, x.Asleep, x.UpdatedAt = state, msg, nil, now
			return nil
		}); err != nil {
			if !errors.Is(err, errSleepSkip) {
				g.appLog(g.sleepLog(), "wake", a).ErrorContext(ctx, "wake: could not record the app running again; trying again", "err", err.Error())
			}
			return errors.Is(err, errSleepSkip)
		}
		if err := g.applyWaker(ctx); err != nil {
			g.appLog(g.sleepLog(), "wake", a).WarnContext(ctx, "wake: the app runs, but the waker could not let go of its addresses yet; trying again next minute", "err", err.Error())
		}
		g.refreshWakerTable()
		g.appLog(g.sleepLog(), "wake", a).InfoContext(ctx, "sleep: an app is awake again", "took", now.Sub(a.Asleep.WakeStarted).Round(time.Second).String())
		if deployBy != "" {
			// A change saved while it was stopped: deployed now, off the
			// sleeper's lock (queueing takes the app control lock first).
			ctx := s.ctx
			g.goBackground(func() {
				obs.Safely(ctx, "the deploy of an app after its start", func() { g.deployAfterStart(ctx, a, deployBy) })
			})
		}
		return true
	case now.Sub(a.Asleep.WakeStarted) > s.opts.WakeTimeout:
		after := "after a visit"
		if a.State == "starting" {
			after = "after it was started"
		}
		msg := fmt.Sprintf("It did not start again within %s %s (still waiting for %s). Upgrade it to start it again, and look at its log if that fails too.",
			s.opts.WakeTimeout, after, strings.Join(waiting, ", "))
		// The health check is told first, so it never takes the failed
		// app for one to apply again.
		noted := g.noteWakeTimeout(a.ID, a.Asleep.Replicas, strings.Join(waiting, ", "))
		if _, err := g.store.UpdateApp(id, func(x *App) error {
			if !withSleepRecord(x.State) || x.Asleep == nil || x.Asleep.Phase != phaseWaking {
				return errSleepSkip
			}
			x.State, x.Message, x.Asleep, x.UpdatedAt = "failed", msg, nil, now
			return nil
		}); err != nil {
			if noted {
				g.forgetWake(a.ID)
			}
			if !errors.Is(err, errSleepSkip) {
				g.appLog(g.sleepLog(), "wake", a).ErrorContext(ctx, "wake: could not record that the app did not start again; trying again", "err", err.Error())
			}
			return errors.Is(err, errSleepSkip)
		}
		if err := g.applyWaker(ctx); err != nil {
			g.appLog(g.sleepLog(), "wake", a).WarnContext(ctx, "wake: the waker could not let go of a failed app's addresses yet; trying again next minute", "err", err.Error())
		}
		g.refreshWakerTable()
		g.audit(ctx, "", "apps.wake", fmt.Sprintf(`{"app":%q,"name":%q}`, a.ID, a.Name), StatusHandlerError, msg)
		g.appLog(g.sleepLog(), "wake", a).ErrorContext(ctx, "wake: an app did not start again", "waiting", strings.Join(waiting, ","), "err", msg)
		return true
	case below:
		g.scaleUpLocked(ctx, a)
	}
	return false
}

// reconcileLocked makes the cluster what the records say. Holds s.mu.
func (g *Gateway) reconcileLocked(ctx context.Context, apps []App) {
	s := &g.sleep
	c, log := s.opts.Cluster, g.sleepLog()
	// While a backup request, or a request for the app (a remove), runs,
	// the agent may have started a stopped app's database for a dump or a
	// restore (cli/agent_sleep.go): left alone until it is done.
	active, backups, berr := g.store.ActiveRequests()
	for _, a := range apps {
		switch {
		case a.Stopped != nil:
			if berr == nil && !backups && !active[a.ID] {
				g.keepStoppedLocked(ctx, a)
			}
		case a.Asleep == nil:
		case !withSleepRecord(a.State):
			// The agent works on it (or did): its run owns the workloads.
			if _, err := g.store.UpdateApp(a.ID, func(x *App) error {
				if x.Asleep == nil || withSleepRecord(x.State) {
					return errSleepSkip
				}
				x.Asleep = nil
				return nil
			}); err != nil && !errors.Is(err, errSleepSkip) {
				g.appLog(log, "sleep", a).WarnContext(ctx, "sleep: could not clear the sleep record of an app the agent works on; trying again next minute", "err", err.Error())
			}
		case a.Asleep.Phase == phaseWaking:
			// A wake the gateway was watching before it restarted.
			g.watchWakeLocked(a.ID)
		default:
			ws, err := c.Workloads(ctx, a.Namespace, a.ID)
			if err != nil {
				g.appLog(log, "sleep", a).WarnContext(ctx, "sleep: could not read a sleeping app's workloads", "err", err.Error())
				continue
			}
			// The replicas of a workload that started while the app slept
			// are recorded first, then it is stopped: a failed write never
			// loses what it ran with.
			added := map[string]int32{}
			for _, w := range ws {
				if _, ok := a.Asleep.Replicas[w.Key()]; !ok && w.Replicas > 0 {
					added[w.Key()] = w.Replicas
				}
			}
			if len(added) > 0 {
				if _, err := g.store.UpdateApp(a.ID, func(x *App) error {
					if x.Asleep == nil || x.Asleep.Phase != phaseSleeping {
						return errSleepSkip
					}
					for k, n := range added {
						x.Asleep.Replicas[k] = n
					}
					return nil
				}); err != nil {
					if !errors.Is(err, errSleepSkip) {
						g.appLog(log, "sleep", a).WarnContext(ctx, "sleep: could not record the replicas of workloads that started while the app slept; trying again next minute", "err", err.Error())
					}
					continue
				}
			}
			for _, w := range ws {
				if w.Replicas == 0 {
					continue
				}
				if err := c.Scale(ctx, a.Namespace, a.ID, w.Kind, w.Name, 0); err != nil {
					g.appLog(log, "sleep", a).WarnContext(ctx, "sleep: could not stop a sleeping app's workload", "workload", w.Key(), "err", err.Error())
				}
			}
		}
	}
	if err := g.applyWaker(ctx); err != nil {
		log.WarnContext(ctx, "sleep: could not bring the waker up to date; trying again next minute", "kind", "sleep", "install", g.installID, "err", err.Error())
	}
}

// keepStoppedLocked keeps a stopped app's workloads at 0, and records the
// replicas of any that started meanwhile, for its start. Holds s.mu.
func (g *Gateway) keepStoppedLocked(ctx context.Context, a App) {
	c, log := g.sleep.opts.Cluster, g.sleepLog()
	ws, err := c.Workloads(ctx, a.Namespace, a.ID)
	if err != nil {
		g.appLog(log, "stop", a).WarnContext(ctx, "stop: could not read a stopped app's workloads", "err", err.Error())
		return
	}
	// Recorded first, then stopped: a failed write never loses what a
	// workload ran with.
	added := map[string]int32{}
	for _, w := range ws {
		if _, ok := a.Stopped.Replicas[w.Key()]; !ok && w.Replicas > 0 {
			added[w.Key()] = w.Replicas
		}
	}
	if len(added) > 0 {
		if _, err := g.store.UpdateApp(a.ID, func(x *App) error {
			if x.Stopped == nil {
				return errSleepSkip
			}
			if x.Stopped.Replicas == nil {
				x.Stopped.Replicas = map[string]int32{}
			}
			for k, n := range added {
				x.Stopped.Replicas[k] = n
			}
			return nil
		}); err != nil {
			if !errors.Is(err, errSleepSkip) {
				g.appLog(log, "stop", a).WarnContext(ctx, "stop: could not record the replicas of workloads that started while the app was stopped; trying again next minute", "err", err.Error())
			}
			return
		}
	}
	for _, w := range ws {
		if w.Replicas == 0 {
			continue
		}
		if err := c.Scale(ctx, a.Namespace, a.ID, w.Kind, w.Name, 0); err != nil {
			g.appLog(log, "stop", a).WarnContext(ctx, "stop: could not stop a stopped app's workload", "workload", w.Key(), "err", err.Error())
		}
	}
}

// wakerHostsWanted are the hosts of every app that sleeps, wakes or is
// stopped: public, and those of apps reached only through the private
// network, which go on the waker's tunnel Ingress instead.
func (g *Gateway) wakerHostsWanted() (public, tunnel []string, err error) {
	apps, err := g.store.ListApps()
	if err != nil {
		return nil, nil, err
	}
	for _, a := range apps {
		if (withSleepRecord(a.State) && a.Asleep != nil) || (a.State == "stopped" && a.Stopped != nil) {
			if a.AllowMode == AllowTunnel {
				tunnel = append(tunnel, a.Hosts...)
			} else {
				public = append(public, a.Hosts...)
			}
		}
	}
	return sortedHosts(public), sortedHosts(tunnel), nil
}

// sortedHosts is hosts sorted, each once.
func sortedHosts(hosts []string) []string {
	sort.Strings(hosts)
	return slices.Compact(hosts)
}

// applyWaker makes the waker route exactly the hosts of the apps that
// sleep, wake or are stopped: a tunnel-only app's on the tunnel Ingress
// only, and only while the gateway knows its workspace in the tunnel.
func (g *Gateway) applyWaker(ctx context.Context) error {
	public, tunnel, err := g.wakerHostsWanted()
	if err != nil {
		return err
	}
	c := g.sleep.opts.Cluster
	have, err := c.WakerHosts(ctx)
	if err != nil {
		return err
	}
	sort.Strings(have)
	if !slices.Equal(have, public) {
		if err := c.SetWakerHosts(ctx, public); err != nil {
			return err
		}
	}
	return applyTunnelHosts(ctx, g.tunnelWorkspace(), tunnel, c.TunnelWakerHosts, c.SetTunnelWakerHosts)
}

// applyTunnelHosts makes a tunnel Ingress of the gateway's route exactly
// want for workspace; with no workspace known it routes nothing. It is
// written again when its hosts or the workspace it routes for differ.
func applyTunnelHosts(ctx context.Context, workspace string, want []string,
	get func(context.Context) ([]string, string, error), set func(context.Context, string, []string) error) error {
	if workspace == "" {
		want = nil
	}
	have, haveWS, err := get(ctx)
	if err != nil {
		return err
	}
	sort.Strings(have)
	if len(have) == 0 && len(want) == 0 {
		return nil
	}
	if slices.Equal(have, want) && haveWS == workspace {
		return nil
	}
	return set(ctx, workspace, want)
}
