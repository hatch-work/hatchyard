package gateway

// The health check: lasting problems on this server, for the operators.
//
// Every minute the gateway looks for problems it can see cheaply: an app
// that is failed or not ready, a wake that timed out, a backup item that
// failed twice in a row, a node short of memory or disk or not ready, a
// shared database instance in hatchyard-data that is not ready or uses
// more than 80% of its connections (as the agent counts them), and a
// build that failed for a reason of the platform (not of the code being
// built). A customer's own failures (their Dockerfile, their tests, a scan
// their policy blocks, their DNS) are left out: those reach them elsewhere.
//
// Where the gateway can safely fix a problem itself, it tries once, first:
// it starts again an app whose wake timed out, asks for one more backup of
// an item after its first failure, and asks the agent to apply again an
// app that is failed or not ready (at most once an hour for each app, and
// never while a person's own request for the app waits or runs).
//
// A problem that lasts ProblemAfter (15 minutes) is sent to Sentry once,
// when a DSN is set, tagged with ids only. It clears when it is gone, and
// cleared problems are kept for a day. GET /api/health/problems (operator
// key) lists them. Everything is kept in memory: a restart starts afresh.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/obs"
)

const (
	// DefaultProblemAfter is how long a problem must last before it is
	// sent to Sentry.
	DefaultProblemAfter = 15 * time.Minute
	// defaultHealthEvery is how often the health check looks.
	defaultHealthEvery = time.Minute
	// problemKeep is how long cleared problems stay in the list.
	problemKeep = 24 * time.Hour
	// notReadyFixAfter is how long an app may be not ready before the
	// gateway asks for it to be applied again: a rollout is briefly not
	// ready too.
	notReadyFixAfter = 5 * time.Minute
	// reapplyEvery is how often, at most, the gateway asks the agent to
	// apply one app again.
	reapplyEvery = time.Hour
	// buildNoteKeep is how long a build's platform failure stays a
	// problem when no build of the repository follows it.
	buildNoteKeep = 24 * time.Hour
	// HealthKeyName is the key name on the requests the health check
	// queues, so they are told apart from a person's.
	HealthKeyName = "hatchyard-health"
	// healthRequestedBy is what those requests say asked for them.
	healthRequestedBy = "the gateway's health check"
	maxProblemDetail  = 1000
)

// NodeHealth is what the health check reads of one node: its Ready
// condition and its memory and disk pressure conditions, which the kubelet
// sets when the node runs short (about 90% used).
type NodeHealth struct {
	Name           string
	Ready          bool
	MemoryPressure bool
	DiskPressure   bool
}

// HealthCluster is what the health check reads from the cluster, and
// nothing else: read-only. tools/kube implements it.
type HealthCluster interface {
	// Workloads lists the app's workloads, as SleepCluster does.
	Workloads(ctx context.Context, ns, appID string) ([]Workload, error)
	// Nodes lists the nodes' conditions.
	Nodes(ctx context.Context) ([]NodeHealth, error)
	// DataInstances lists the shared database instances' workloads in
	// hatchyard-data.
	DataInstances(ctx context.Context) ([]Workload, error)
}

// healthState is the health check's memory.
type healthState struct {
	mu      sync.Mutex
	cluster HealthCluster
	tracker problemTracker
	// wakes are the apps whose wake timed out, by app id, until they run
	// again.
	wakes map[string]wakeNote
	// reapplied is when the gateway last asked the agent to apply each
	// app again, and why.
	reapplied map[string]reapplyNote
	// backups follows each backup item's tries, by item id.
	backups map[string]*backupTrack
	// builds are the builds that failed for a platform reason, by
	// repository (and component), until one of it succeeds.
	builds map[string]buildNote
	// conns is the agent's last count of the shared instances'
	// connections (health_conns.go), or nil.
	conns *connsReport
	// disk is the agent's last look at the data disk (health_disk.go),
	// or nil.
	disk *diskReport
	// egress reads the Docker runner's egress rules (health_egress.go),
	// or nil.
	egress EgressSource
	// capture sends an alert; nil means obs.CaptureTags.
	capture func(ctx context.Context, msg, key string, tags map[string]string)
}

type wakeNote struct {
	replicas map[string]int32
	waiting  string
}

type reapplyNote struct {
	at   time.Time
	kind string
}

type backupTrack struct {
	lastTry   time.Time
	fails     int
	retriedAt time.Time // the one extra try after the first failure
}

type buildNote struct {
	at      time.Time
	id      int64
	repo    string
	message string
}

func (h *healthState) init() {
	h.tracker.open = map[string]*openProblem{}
	h.wakes = map[string]wakeNote{}
	h.reapplied = map[string]reapplyNote{}
	h.backups = map[string]*backupTrack{}
	h.builds = map[string]buildNote{}
}

// SetHealthCluster lets the health check read the cluster. Without it
// (tests, IP mode outside a cluster) only what the gateway's own records
// show is checked.
func (g *Gateway) SetHealthCluster(c HealthCluster) {
	g.health.mu.Lock()
	g.health.cluster = c
	g.health.mu.Unlock()
}

func (g *Gateway) problemAfter() time.Duration {
	if g.opts.ProblemAfter > 0 {
		return g.opts.ProblemAfter
	}
	return DefaultProblemAfter
}

// --- the tracker ---

// finding is one problem a detector sees now. base names the thing it is
// about ("app:<id>", "node:<name>:disk"): one problem per base at a time.
type finding struct {
	base, kind, app, recipe, detail string
	// fix, when set, is tried once per problem, once it has lasted
	// fixAfter. It returns what it did, in a sentence.
	fixAfter time.Duration
	fix      func(ctx context.Context) string
}

// unknownSet are the bases a detector could not look at this time: their
// problems neither start nor clear.
type unknownSet struct {
	bases    map[string]bool
	prefixes []string
}

// add marks one base unknown; prefix marks every base that starts with p.
func (u *unknownSet) add(base string) {
	if u.bases == nil {
		u.bases = map[string]bool{}
	}
	u.bases[base] = true
}

func (u *unknownSet) prefix(p string) { u.prefixes = append(u.prefixes, p) }

func (u *unknownSet) merge(o unknownSet) {
	for b := range o.bases {
		u.add(b)
	}
	u.prefixes = append(u.prefixes, o.prefixes...)
}

func (u *unknownSet) has(base string) bool {
	if u.bases[base] {
		return true
	}
	for _, p := range u.prefixes {
		if strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}

// problemTracker holds the open problems and those cleared in the last
// day. Its caller holds healthState.mu.
type problemTracker struct {
	open    map[string]*openProblem // by base
	cleared []Problem
}

type openProblem struct {
	p       Problem
	detail  string
	notes   []string
	tried   bool // the fix was tried in this problem
	alerted bool
}

func (o *openProblem) problem() Problem {
	p := o.p
	p.Detail = o.detail
	if len(o.notes) > 0 {
		p.Detail += " " + strings.Join(o.notes, " ")
	}
	p.Detail = capText(p.Detail, maxProblemDetail)
	return p
}

// problemHash names a base without giving it away (a node's name, say),
// for the problem's id and Sentry's grouping.
func problemHash(base string) string {
	sum := sha256.Sum256([]byte(base))
	return hex.EncodeToString(sum[:6])
}

// pendingFix is a fix due now.
type pendingFix struct {
	base string
	fix  func(ctx context.Context) string
}

// observe takes what the detectors see at now: new problems start, seen
// ones are brought up to date, and those no longer seen (and not unknown)
// clear. It returns the fixes due.
func (t *problemTracker) observe(now time.Time, install string, found []finding, unknown unknownSet) []pendingFix {
	var fixes []pendingFix
	seen := map[string]bool{}
	for _, f := range found {
		if seen[f.base] {
			continue
		}
		seen[f.base] = true
		op := t.open[f.base]
		if op == nil {
			op = &openProblem{p: Problem{ID: "p-" + problemHash(f.base) + "-" + strconv.FormatInt(now.Unix(), 10), Install: install, Since: now.UTC()}}
			t.open[f.base] = op
		}
		op.p.Kind, op.p.App, op.p.Recipe, op.detail = f.kind, f.app, f.recipe, f.detail
		if f.fix != nil && !op.tried && now.Sub(op.p.Since) >= f.fixAfter {
			op.tried = true
			fixes = append(fixes, pendingFix{f.base, f.fix})
		}
	}
	for base, op := range t.open {
		if seen[base] || unknown.has(base) {
			continue
		}
		p := op.problem()
		at := now.UTC()
		p.ClearedAt = &at
		t.cleared = append(t.cleared, p)
		delete(t.open, base)
	}
	kept := t.cleared[:0]
	for _, p := range t.cleared {
		if now.Sub(*p.ClearedAt) < problemKeep {
			kept = append(kept, p)
		}
	}
	t.cleared = kept
	return fixes
}

// note adds what a fix did to its problem, if it is still open.
func (t *problemTracker) note(base, text string) {
	if op := t.open[base]; op != nil && text != "" {
		op.notes = append(op.notes, text)
	}
}

// due returns the open problems that have lasted after and were not sent
// yet, and marks them sent, with the base of each.
func (t *problemTracker) due(now time.Time, after time.Duration) (out []Problem, bases []string) {
	for base, op := range t.open {
		if !op.alerted && now.Sub(op.p.Since) >= after {
			op.alerted = true
			out = append(out, op.problem())
			bases = append(bases, base)
		}
	}
	return out, bases
}

// list is the open problems, oldest first, then the cleared ones, the
// most recently cleared first.
func (t *problemTracker) list() []Problem {
	out := make([]Problem, 0, len(t.open)+len(t.cleared))
	for _, op := range t.open {
		out = append(out, op.problem())
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Since.Equal(out[j].Since) {
			return out[i].Since.Before(out[j].Since)
		}
		return out[i].ID < out[j].ID
	})
	cleared := append([]Problem(nil), t.cleared...)
	sort.SliceStable(cleared, func(i, j int) bool { return cleared[i].ClearedAt.After(*cleared[j].ClearedAt) })
	return append(out, cleared...)
}

// --- the check ---

// RunHealth runs the health check at start and every HealthEvery (one
// minute) until ctx ends.
func (g *Gateway) RunHealth(ctx context.Context) {
	every := g.opts.HealthEvery
	if every <= 0 {
		every = defaultHealthEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		g.HealthTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// HealthTick looks once: it runs the detectors, the fixes that are due,
// and sends the problems that lasted.
func (g *Gateway) HealthTick(ctx context.Context) {
	// Each look has a request ID of its own: the requests its fixes queue
	// carry it to the agent.
	ctx = obs.WithRequestID(ctx, obs.NewRequestID())
	now := g.now()
	g.health.mu.Lock()
	c := g.health.cluster
	g.health.mu.Unlock()

	var found []finding
	var unknown unknownSet
	for _, detect := range []func(context.Context, time.Time, HealthCluster) ([]finding, unknownSet){
		g.findAppProblems, g.findBackupProblems, g.findNodeProblems, g.findDataProblems, g.findConnProblems, g.findBuildProblems, g.findArchiveProblems, g.findDiskProblems, g.findEgressProblems, g.findImageCleanupProblems,
	} {
		f, u := detect(ctx, now, c)
		found = append(found, f...)
		unknown.merge(u)
	}

	g.health.mu.Lock()
	fixes := g.health.tracker.observe(now, g.installID, found, unknown)
	g.health.mu.Unlock()
	for _, f := range fixes {
		text := f.fix(ctx)
		g.health.mu.Lock()
		g.health.tracker.note(f.base, text)
		g.health.mu.Unlock()
	}

	g.health.mu.Lock()
	due, bases := g.health.tracker.due(now, g.problemAfter())
	capture := g.health.capture
	g.health.mu.Unlock()
	if capture == nil {
		capture = obs.CaptureTags
	}
	for i, p := range due {
		// Ids, the recipe and the kind only: the detail may name a
		// customer's app or repository.
		capture(ctx, problemMessages[p.Kind], problemHash(bases[i]), map[string]string{
			"install_id": p.Install, "app_id": p.App, "recipe": p.Recipe, "kind": p.Kind,
		})
		slog.Default().Warn("health: a problem lasted", "kind", p.Kind, "problem", p.ID)
	}
}

// problemMessages are the Sentry messages, one per kind, with nothing of
// the customer's in them.
var problemMessages = map[string]string{
	model.ProblemAppFailed:       "gateway: an app stays failed",
	model.ProblemAppNotReady:     "gateway: an app stays not ready",
	model.ProblemWakeTimeout:     "gateway: a sleeping app did not start again after a visit",
	model.ProblemBackupFailed:    "gateway: a backup item failed twice in a row",
	model.ProblemNodeMemory:      "gateway: a node is short of memory",
	model.ProblemNodeDisk:        "gateway: a node is short of disk space",
	model.ProblemNodeNotReady:    "gateway: a node is not ready",
	model.ProblemDataNotReady:    "gateway: a shared database instance is not ready",
	model.ProblemDataConnections: "gateway: a shared database instance is running out of connections",
	model.ProblemBuildPlatform:   "gateway: a build failed for a reason of the platform",
	model.ProblemArchiveSize:     "gateway: the tool call archive holds more than 1 GiB",
	model.ProblemArchiveFailed:   "gateway: old tool call records could not be archived",
	model.ProblemDataDiskMissing: "gateway: the data disk is not mounted",
	model.ProblemDataDiskFull:    "gateway: the data disk is over 85% full",
	model.ProblemEgressRules:     "gateway: the runner's egress rules are not in place, so no app runs",
	model.ProblemImageCleanup:    "gateway: the registry's image cleanup keeps failing",
}

// Problems lists the open problems and those cleared in the last day.
func (g *Gateway) Problems() []Problem {
	g.health.mu.Lock()
	defer g.health.mu.Unlock()
	return g.health.tracker.list()
}

func (g *Gateway) apiProblems(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, g.Problems())
}

func clockText(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

// --- apps ---

// noteWakeTimeout marks an app whose wake timed out (sleep.go), with the
// replicas to start it again with. A note already there is kept; it
// reports whether the note is new.
func (g *Gateway) noteWakeTimeout(id string, replicas map[string]int32, waiting string) bool {
	g.health.mu.Lock()
	defer g.health.mu.Unlock()
	if _, ok := g.health.wakes[id]; ok {
		return false
	}
	g.health.wakes[id] = wakeNote{replicas: maps.Clone(replicas), waiting: waiting}
	return true
}

// findAppProblems: an app that is failed, or whose workloads are not
// ready, or whose wake timed out and that does not run yet. An app a
// person's own request works on is left alone, and so is an app built
// from source (a template install): whether it runs is its code's.
func (g *Gateway) findAppProblems(ctx context.Context, now time.Time, c HealthCluster) (found []finding, unknown unknownSet) {
	apps, err := g.store.ListApps()
	if err != nil {
		unknown.prefix("app:")
		return nil, unknown
	}
	open, err := g.store.OpenInstallRequests()
	if err != nil {
		unknown.prefix("app:")
		return nil, unknown
	}
	busy := map[string]InstallRequest{}
	for _, r := range open {
		if r.App != "" {
			busy[r.App] = r
		}
	}
	g.health.mu.Lock()
	wakes := make(map[string]wakeNote, len(g.health.wakes))
	for id, w := range g.health.wakes {
		wakes[id] = w
	}
	reapplied := make(map[string]reapplyNote, len(g.health.reapplied))
	for id, r := range g.health.reapplied {
		reapplied[id] = r
	}
	g.health.mu.Unlock()

	listed := map[string]bool{}
	for _, a := range apps {
		listed[a.ID] = true
		base := "app:" + a.ID
		// A stopped app is stopped on purpose (appctl.go): nothing to
		// find and nothing to fix.
		if a.Template != "" || a.State == "removing" || a.State == "removed" || a.State == "stopped" {
			g.forgetWake(a.ID)
			continue
		}
		req, isBusy := busy[a.ID]
		ours := isBusy && req.KeyName == HealthKeyName
		if isBusy && !ours {
			continue // a person's own install, upgrade or remove
		}
		if w, ok := wakes[a.ID]; ok {
			if a.State == "running" && a.Asleep == nil {
				g.forgetWake(a.ID)
			} else {
				detail := fmt.Sprintf("%s did not start again after a visit: still waiting for %s.", a.Name, w.waiting)
				f := finding{base: base, kind: model.ProblemWakeTimeout, app: a.ID, recipe: a.Recipe, detail: detail}
				if a.State == "failed" {
					f.fix = g.rewakeFix(a.ID, w.replicas)
				} else {
					f.detail += " It is starting again now."
				}
				found = append(found, f)
				continue
			}
		}
		// While the request the gateway queued works, the problem lasts;
		// once the agent says the app runs, it is looked at as any other.
		if ours && a.State != "running" && a.State != "needs-setup" {
			kind := reapplied[a.ID].kind
			if kind == "" {
				kind = model.ProblemAppFailed
			}
			found = append(found, finding{base: base, kind: kind, app: a.ID, recipe: a.Recipe,
				detail: fmt.Sprintf("%s: the request the gateway queued to apply it again is %s.", a.Name, req.State)})
			continue
		}
		switch a.State {
		case "failed":
			detail := a.Name + " is failed."
			if a.Message != "" {
				detail += " It says: " + capText(a.Message, 300)
			}
			found = append(found, finding{base: base, kind: model.ProblemAppFailed, app: a.ID, recipe: a.Recipe, detail: detail,
				fix: g.reapplyFix(a, model.ProblemAppFailed)})
		case "running", "needs-setup":
			if c == nil || !a.Placed {
				continue
			}
			ws, err := c.Workloads(ctx, a.Namespace, a.ID)
			if err != nil {
				unknown.add(base)
				continue
			}
			var bad []string
			for _, w := range ws {
				if w.Replicas > 0 && !w.Ready {
					bad = append(bad, w.Key())
				}
			}
			if len(bad) == 0 {
				continue
			}
			found = append(found, finding{base: base, kind: model.ProblemAppNotReady, app: a.ID, recipe: a.Recipe,
				detail:   fmt.Sprintf("%s is %s, but not ready: %s.", a.Name, a.State, strings.Join(bad, ", ")),
				fixAfter: min(notReadyFixAfter, g.problemAfter()/3), fix: g.reapplyFix(a, model.ProblemAppNotReady)})
		}
	}
	// Forget the notes of apps that are gone.
	g.health.mu.Lock()
	for id := range g.health.wakes {
		if !listed[id] {
			delete(g.health.wakes, id)
		}
	}
	g.health.mu.Unlock()
	return found, unknown
}

func (g *Gateway) forgetWake(id string) {
	g.health.mu.Lock()
	delete(g.health.wakes, id)
	g.health.mu.Unlock()
}

// rewakeFix starts again an app whose wake timed out.
func (g *Gateway) rewakeFix(id string, replicas map[string]int32) func(context.Context) string {
	return func(ctx context.Context) string {
		at := g.now()
		if err := g.rewake(ctx, id, replicas); err != nil {
			return "The gateway could not start it again: " + sentenceOf(err)
		}
		return "The gateway started it again at " + clockText(at) + "."
	}
}

// reapplyFix asks the agent to apply the app again (a recipe upgrade
// request to the revision it runs), at most once an hour for each app.
func (g *Gateway) reapplyFix(a App, kind string) func(context.Context) string {
	return func(ctx context.Context) string {
		now := g.now()
		g.health.mu.Lock()
		last := g.health.reapplied[a.ID]
		g.health.mu.Unlock()
		if !last.at.IsZero() && now.Sub(last.at) < reapplyEvery {
			return "The gateway did not ask for it to be applied again: it did that less than an hour ago, at " + clockText(last.at) + "."
		}
		r, err := g.queueInstall(ctx, HealthKeyName, InstallInput{Kind: "recipe", Action: "upgrade", App: a.ID, RequestedBy: healthRequestedBy}, nil)
		if err != nil {
			return "The gateway could not ask the agent to apply it again: " + sentenceOf(err)
		}
		g.health.mu.Lock()
		g.health.reapplied[a.ID] = reapplyNote{at: now, kind: kind}
		g.health.mu.Unlock()
		return fmt.Sprintf("The gateway asked the agent to apply it again at %s (request %s).", clockText(now), r.ID)
	}
}

// --- backups ---

// findBackupProblems follows each item's tries in the status the agent
// reports. After an item's first failure the gateway asks for one more
// backup of it; a second failure in a row is a problem, until a backup of
// the item works.
func (g *Gateway) findBackupProblems(ctx context.Context, now time.Time, _ HealthCluster) (found []finding, unknown unknownSet) {
	st, err := g.BackupStatus(ctx)
	if err != nil {
		unknown.prefix("backup:")
		return nil, unknown
	}
	if !st.Configured {
		g.health.mu.Lock()
		clear(g.health.backups)
		g.health.mu.Unlock()
		return nil, unknown
	}
	var retry []string
	listed := map[string]bool{}
	g.health.mu.Lock()
	for _, it := range st.Items {
		listed[it.ID] = true
		tr := g.health.backups[it.ID]
		if tr == nil {
			tr = &backupTrack{}
			g.health.backups[it.ID] = tr
		}
		if it.LastTry.After(tr.lastTry) {
			tr.lastTry = it.LastTry
			if it.LastError != "" && it.LastGood.Before(it.LastTry) {
				tr.fails++
			} else {
				tr.fails, tr.retriedAt = 0, time.Time{}
			}
		}
		switch {
		case tr.fails == 1 && tr.retriedAt.IsZero():
			retry = append(retry, it.ID)
		case tr.fails >= 2:
			detail := fmt.Sprintf("The backup of %s (%s) failed %d times in a row, the last at %s: %s",
				it.Title, it.ID, tr.fails, clockText(it.LastTry), capText(it.LastError, 300))
			if !tr.retriedAt.IsZero() {
				detail += fmt.Sprintf(" The gateway asked for one more try after the first failure, at %s.", clockText(tr.retriedAt))
			}
			f := finding{base: "backup:" + it.ID, kind: model.ProblemBackupFailed, detail: detail}
			if app, ok := strings.CutPrefix(it.ID, "app:"); ok {
				app, _, _ = strings.Cut(app, "/")
				f.app = app
				if a, _, err := g.store.GetApp(app); err == nil {
					f.recipe = a.Recipe
				}
			}
			found = append(found, f)
		}
	}
	for id := range g.health.backups {
		if !listed[id] {
			delete(g.health.backups, id)
		}
	}
	g.health.mu.Unlock()

	for _, id := range retry {
		_, err := g.queueInstall(ctx, HealthKeyName, InstallInput{Kind: "backup", Action: "now", Set: map[string]string{"item": id}, RequestedBy: healthRequestedBy}, nil)
		if err != nil {
			continue // another backup waits or runs: next minute
		}
		g.health.mu.Lock()
		if tr := g.health.backups[id]; tr != nil {
			tr.retriedAt = now
		}
		g.health.mu.Unlock()
	}
	return found, unknown
}

// --- nodes and shared databases ---

func (g *Gateway) findNodeProblems(ctx context.Context, _ time.Time, c HealthCluster) (found []finding, unknown unknownSet) {
	if c == nil {
		return nil, unknown
	}
	nodes, err := c.Nodes(ctx)
	if err != nil {
		unknown.prefix("node:")
		return nil, unknown
	}
	for _, n := range nodes {
		if !n.Ready {
			found = append(found, finding{base: "node:" + n.Name + ":ready", kind: model.ProblemNodeNotReady,
				detail: "Node " + n.Name + " is not ready: its kubelet does not report it healthy."})
		}
		if n.MemoryPressure {
			found = append(found, finding{base: "node:" + n.Name + ":memory", kind: model.ProblemNodeMemory,
				detail: "Node " + n.Name + " is short of memory (MemoryPressure): the kubelet may evict pods."})
		}
		if n.DiskPressure {
			found = append(found, finding{base: "node:" + n.Name + ":disk", kind: model.ProblemNodeDisk,
				detail: "Node " + n.Name + " is short of disk space (DiskPressure): the kubelet may evict pods and remove images."})
		}
	}
	return found, unknown
}

func (g *Gateway) findDataProblems(ctx context.Context, _ time.Time, c HealthCluster) (found []finding, unknown unknownSet) {
	if c == nil {
		return nil, unknown
	}
	ws, err := c.DataInstances(ctx)
	if err != nil {
		unknown.prefix("data:")
		return nil, unknown
	}
	for _, w := range ws {
		if w.Replicas > 0 && !w.Ready {
			found = append(found, finding{base: "data:" + w.Key(), kind: model.ProblemDataNotReady,
				detail: "The shared database instance " + w.Key() + " in hatchyard-data is not ready. Every app with a database on it is affected."})
		}
	}
	return found, unknown
}

// --- builds ---

// NoteBuildEnd is told by the build queue how each build ended. A build
// that failed for a reason of the platform (a Job that could not be
// started, a timeout, an eviction, a hand-over to ArgoCD that gave up) is
// a problem until a build of the same repository (and component) works.
// A build that failed for its own code is not.
func (g *Gateway) NoteBuildEnd(b model.Build, platform bool) {
	key := b.Repo
	if b.Component != "" {
		key += "/" + b.Component
	}
	g.health.mu.Lock()
	defer g.health.mu.Unlock()
	switch {
	case b.State == model.BuildSucceeded:
		delete(g.health.builds, key)
	case b.State == model.BuildFailed && platform:
		if _, ok := g.health.builds[key]; !ok {
			g.health.builds[key] = buildNote{at: g.now(), id: b.ID, repo: key, message: b.Message}
		}
	}
}

func (g *Gateway) findBuildProblems(_ context.Context, now time.Time, _ HealthCluster) (found []finding, unknown unknownSet) {
	g.health.mu.Lock()
	defer g.health.mu.Unlock()
	for key, n := range g.health.builds {
		if now.Sub(n.at) >= buildNoteKeep {
			delete(g.health.builds, key)
			continue
		}
		found = append(found, finding{base: "build:" + key, kind: model.ProblemBuildPlatform,
			detail: fmt.Sprintf("Build %d of %s failed for a reason of the platform, not of its code: %s", n.id, n.repo, capText(n.message, 300))})
	}
	return found, unknown
}
