// Package engine deploys recipe apps on the box (section 4 of
// docs/specs/2026-12-04-hatchyard-engine.md). The installer agent hands it
// a {kind: recipe} request; it reads the app record and the app's values
// from the gateway, resolves the recipe and its dependencies, checks hosts
// and names, generates the objects, applies them into the app's own
// namespace, waits for them to be ready and reports back.
//
// Recipes are untrusted. Only the recipes built into this binary are
// accepted, and only when their bytes match the digest the gateway
// recorded with the app; the signed index of the registry comes later.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// Cluster is what the engine does to the cluster. *cluster.Kube is one.
type Cluster interface {
	EnsureAppNamespace(ctx context.Context, ns, appID string, labels map[string]string) error
	Apply(ctx context.Context, ns string, manifests []byte) error
	IngressHosts(ctx context.Context) ([]cluster.IngressHost, error)
	NodeIPs(ctx context.Context) ([]string, error)
	AppReady(ctx context.Context, ns, name, kind string) (bool, string, error)
	AppLogTail(ctx context.Context, ns, app string, lines int) string
	RemoveApp(ctx context.Context, ns, appID string, purge bool) (kept bool, err error)
	KeepAppData(ctx context.Context, ns, appID string) error
	PruneApp(ctx context.Context, ns, appID string, keep map[string]bool) ([]string, error)
	// AppRequest sends one HTTP request to a ready pod of the app, for
	// its bootstrap.
	AppRequest(ctx context.Context, ns, appID, app string, port int, call cluster.HTTPCall, maxBody int64) (cluster.AppAnswer, error)

	// The shared database instances (shared.go): their namespace, each
	// one's administrator values, SQL run inside one (ErrNoSharedInstance
	// when it was never made), and taking away an app's way to them.
	EnsureDataNamespace(ctx context.Context) error
	SharedAdmin(ctx context.Context, instance string) (shareddb.Admin, error)
	ExecShared(ctx context.Context, instance string, cmd []string, stdin io.Reader) error
	RemoveSharedAccess(ctx context.Context, appID string) error
}

// Gateway is what the engine asks of the gateway. App comes through the
// operator key; AppSecrets, PutAppGenerated, PutAppOutput and ReportApp
// only answer the agent key.
type Gateway interface {
	App(ctx context.Context, id string) (gateway.App, error)
	AppSecrets(ctx context.Context, id string) (gateway.AppSecrets, error)
	PutAppGenerated(ctx context.Context, id, name string, value []byte) error
	PutAppOutput(ctx context.Context, id, name string, value []byte) error
	ReportApp(ctx context.Context, id string, st gateway.AppStatus) (gateway.App, error)
}

// Defaults.
const (
	// MaxDepth is how deep requires may go (section 4.2).
	MaxDepth = 3
	// LogLines is how many log lines a failed start reports.
	LogLines = 50
	// DefaultPullGrace is added to a recipe's health.start for pulling the
	// image and scheduling.
	DefaultPullGrace = 5 * time.Minute
)

// Engine deploys apps.
type Engine struct {
	Cluster Cluster
	Gateway Gateway
	// Recipes is the recipe catalog this box trusts: the embedded one.
	Recipes fs.FS
	// Types is the credential type registry; nil means the built-in types.
	Types        recipes.CredentialTypes
	Domain       string
	IngressClass string
	// Wildcard is Domain when wildcard certificates (DNS-01) are on, else
	// empty: generate.App.Wildcard.
	Wildcard string
	// Log gets progress lines; they are scrubbed of every value the engine
	// handles before they are written.
	Log func(string)
	Now func() time.Time
	// Poll is how often readiness is checked (5s); Progress how often a
	// progress line is written while waiting (10s).
	Poll, Progress time.Duration
	PullGrace      time.Duration
	// MaxWait, when set, caps how long one app is waited for (tests).
	MaxWait time.Duration
	// ReportBackoff is the first wait before a failed state report is
	// tried again; 0 means 1s.
	ReportBackoff time.Duration
	// Snapshots takes a backup of an app before it is upgraded or removed
	// (section 6 of docs/specs/2026-12-05-hatchyard-backups.md); nil
	// takes none.
	Snapshots Snapshotter
	// Blocks installs a building block the cluster lacks, before an app
	// that runs on it is applied (Argo Rollouts for an app that upgrades
	// blue/green); nil installs none, and such an app's install stops.
	Blocks BlockInstaller
	// Logger gets one Error line for each request that fails, with what
	// it was about; nil is slog.Default. Its lines carry the request's
	// IDs from ctx.
	Logger *slog.Logger
}

func (e *Engine) logger() *slog.Logger {
	if e.Logger != nil {
		return e.Logger
	}
	return slog.Default()
}

// logFailure writes the Error line of a failed request: the kind of work,
// the app's id, name and recipe, and the error, already scrubbed.
func (e *Engine) logFailure(ctx context.Context, req gateway.InstallRequest, appName, recipe string, err error) {
	e.logger().ErrorContext(ctx, "the engine could not carry out a request", "kind", gateway.InstallKind(req),
		"app", req.App, "app_name", appName, "recipe", recipe, "install", req.InstallID, "err", err.Error())
}

// Snapshotter backs an app up before a change. taken is false, with no
// error, when the stack has no backup target.
type Snapshotter interface {
	Snapshot(ctx context.Context, app gateway.App, reason string) (taken bool, err error)
}

// snapshotFirst backs the app up before a change. A failed snapshot stops
// the change when required (a purge, or an upgrade of a recipe with
// upgrade.backup); otherwise it is logged and the change goes on, since
// the app's data stays on the box.
func (e *Engine) snapshotFirst(ctx context.Context, r *run, app gateway.App, reason string, required bool) error {
	if e.Snapshots == nil {
		return nil
	}
	r.logf("Taking a backup of %s first…", app.Name)
	taken, err := e.Snapshots.Snapshot(ctx, app, reason)
	switch {
	case err != nil && required:
		return fmt.Errorf("nothing was changed, because the backup taken first failed: %v", err)
	case err != nil:
		r.logf("The backup taken first failed (%v); going on, since %s's data stays on the box.", r.scrub(err.Error()), app.Name)
	case !taken:
		r.logf("Backups are not set up on this stack, so no copy was taken first.")
	default:
		r.logf("Backed up %s.", app.Name)
	}
	return nil
}

// BlockInstaller installs one building block (a platform bundle, such as
// rollouts) and returns once it is installed and ready. Installed is false,
// with no error, when it was there already.
type BlockInstaller interface {
	EnsureBlock(ctx context.Context, name string) (installed bool, err error)
}

// blocksOf are the building blocks the nodes need on the cluster: Argo
// Rollouts when one of them upgrades blue/green, since its objects then
// hold an Argo Rollout.
func blocksOf(nodes []*node) []string {
	for _, n := range nodes {
		if n.resolved.Strategy == "bluegreen" {
			return []string{recipes.RolloutsBlock}
		}
	}
	return nil
}

// ensureBlocks installs the building blocks the nodes need and the cluster
// lacks, and waits until each is ready, before anything of the app is
// applied: an app is never started before what it runs on.
func (e *Engine) ensureBlocks(ctx context.Context, r *run, what string, nodes []*node) error {
	if e.Blocks == nil {
		return nil
	}
	for _, b := range blocksOf(nodes) {
		installed, err := e.Blocks.EnsureBlock(ctx, b)
		if err != nil {
			return fmt.Errorf("%s needs %s on the server, which could not be installed: %w", what, blockTitle(b), err)
		}
		if installed {
			r.logf("Installed %s first: %s upgrades blue/green, which runs on it.", blockTitle(b), what)
		}
	}
	return nil
}

// blockTitle is a building block's name for people.
func blockTitle(b string) string {
	if b == recipes.RolloutsBlock {
		return "Argo Rollouts"
	}
	return b
}

// Result is what a finished deploy reports.
type Result struct {
	Hosts []string
	URLs  []string
	// Private says the app runs but has no public address yet: its setup
	// is to be done by hand (bootstrap: manual).
	Private bool
}

// node is one app to deploy: the app itself or a dependency.
type node struct {
	recipe   *recipes.Recipe
	resolved *recipes.Resolved
	objects  []generate.Object
}

// run is one request in progress, with the values to scrub.
type run struct {
	e      *Engine
	values []string
	// shared are the app's databases on shared instances (shared.go).
	shared []sharedUse
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// scrub replaces every value the run handled, and secret-looking tokens.
func (r *run) scrub(s string) string {
	for _, v := range r.values {
		if v != "" {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	return cluster.ScrubLog(s)
}

func (r *run) logf(format string, args ...any) {
	if r.e.Log != nil {
		r.e.Log(r.scrub(fmt.Sprintf(format, args...)))
	}
}

func (r *run) remember(vals ...string) {
	for _, v := range vals {
		if v != "" {
			r.values = append(r.values, v)
		}
	}
	// Longest first, so a value inside another is not left half shown.
	sort.Slice(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
}

// Run carries out one recipe request: add, upgrade or remove. The error is
// already scrubbed, and logged with what the request was about. The app's
// state is reported to the gateway as it goes.
func (e *Engine) Run(ctx context.Context, req gateway.InstallRequest) (Result, error) {
	var app gateway.App
	res, err := e.runRecipe(ctx, req, &app)
	if err != nil {
		recipe := req.Recipe
		if recipe == "" && app.Recipe != "" {
			recipe = app.Recipe + "@" + app.RecipeVersion
		}
		e.logFailure(ctx, req, app.Name, recipe, err)
	}
	return res, err
}

// runRecipe is Run; it fills in seen with the app as soon as it is read.
func (e *Engine) runRecipe(ctx context.Context, req gateway.InstallRequest, seen *gateway.App) (Result, error) {
	r := &run{e: e}
	if req.Kind != "recipe" || req.App == "" {
		return Result{}, errors.New("this is not a recipe request")
	}
	app, err := e.Gateway.App(ctx, req.App)
	if err != nil {
		return Result{}, fmt.Errorf("could not read app %s from the gateway: %w", req.App, err)
	}
	*seen = app
	// running is the app as it runs now; app becomes the newer revision
	// when this request upgrades to one.
	running := app
	upgradeTo := ""
	if req.RecipeSHA256 != "" && req.RecipeSHA256 != app.RecipeSHA256 {
		if app, err = upgradeTarget(req, app); err != nil {
			return Result{}, err
		}
		upgradeTo = app.RecipeSHA256
	}
	if want := app.Recipe + "@" + app.RecipeVersion; req.Recipe != "" && req.Recipe != want {
		return Result{}, fmt.Errorf("the request is for %s, but app %s is now %s; queue it again", req.Recipe, app.Name, want)
	}
	if app.Namespace != cluster.AppNamespacePrefix+app.Name {
		return Result{}, fmt.Errorf("app %s has namespace %s, not %s%s", app.Name, app.Namespace, cluster.AppNamespacePrefix, app.Name)
	}
	if req.Action == "remove" {
		if app.Placed {
			if err := e.snapshotFirst(ctx, r, app, "pre-remove", req.Purge); err != nil {
				// The app is left as it was: no state report.
				return Result{}, errors.New(r.scrub(err.Error()))
			}
		}
		return Result{}, e.remove(ctx, r, app, req.Purge)
	}
	if req.Action != "add" && req.Action != "upgrade" && req.Action != "publish" {
		return Result{}, fmt.Errorf("the action %q is not add, upgrade, publish or remove", req.Action)
	}
	if req.Action == "upgrade" && (app.Placed || upgradeTo != "") {
		// The new revision's recipe decides whether the backup must
		// succeed; the backup is of the app as it runs now.
		_, rec, err := e.loadRecipe(app)
		if err != nil {
			return Result{}, errors.New(r.scrub(err.Error()))
		}
		if upgradeTo != "" {
			r.logf("Upgrading %s from %s version %s revision %d to version %s revision %d (%s).", app.Name, app.Recipe,
				running.RecipeVersion, running.RecipeRevision, app.RecipeVersion, app.RecipeRevision, strategyWords(rec))
			if rec.Upgrade.Notes != "" {
				r.logf("Upgrade notes: %s", rec.Upgrade.Notes)
			}
		}
		if running.Placed {
			if err := e.snapshotFirst(ctx, r, running, "pre-upgrade", rec.Upgrade.Backup); err != nil {
				return Result{}, errors.New(r.scrub(err.Error()))
			}
		}
	}
	e.report(ctx, r, app.ID, gateway.AppStatus{State: "installing", Message: req.Action + " started"})
	res, err := e.deploy(ctx, r, app, req.Action == "publish")
	if se, ok := isSetup(err); ok {
		msg := r.scrub(se.Msg)
		st := gateway.AppStatus{State: "needs-setup", Message: msg, Hosts: []string{}, RecipeSHA256: upgradeTo}
		if se.Failed {
			// The new revision's setup failed: the record stays on the
			// old one (the gateway drops the open upgrade when the
			// request fails).
			st.RecipeSHA256 = ""
		}
		e.report(ctx, r, app.ID, st)
		r.logf("%s", msg)
		if se.Failed {
			return Result{}, errors.New(msg)
		}
		return Result{Hosts: []string{}, URLs: []string{}, Private: true}, nil
	}
	if err != nil {
		msg := r.scrub(err.Error())
		if upgradeTo != "" {
			msg += fmt.Sprintf(" The app stays recorded on version %s revision %d.", running.RecipeVersion, running.RecipeRevision)
		}
		e.report(ctx, r, app.ID, gateway.AppStatus{State: "failed", Message: msg, RecipeSHA256: upgradeTo})
		return Result{}, errors.New(msg)
	}
	e.report(ctx, r, app.ID, gateway.AppStatus{State: "running", Message: "ready", Hosts: res.Hosts, RecipeSHA256: upgradeTo})
	if upgradeTo != "" {
		r.logf("%s now runs version %s revision %d.", app.Name, app.RecipeVersion, app.RecipeRevision)
	}
	return res, nil
}

// upgradeTarget is app as the newer revision req upgrades it to: the
// record's open upgrade (UpgradeTo), which must carry req's digest and be
// newer than what the app runs. The recipe itself is checked against that
// digest when it is loaded (loadRecipe).
func upgradeTarget(req gateway.InstallRequest, app gateway.App) (gateway.App, error) {
	if req.Action != "upgrade" {
		return app, fmt.Errorf("the %s request names another revision of %s than the one app %s is recorded with; only an upgrade may, so nothing was run", req.Action, app.Recipe, app.Name)
	}
	to := app.UpgradeTo
	if to == nil || to.SHA256 != req.RecipeSHA256 {
		return app, fmt.Errorf("the request upgrades app %s to a revision it is no longer being upgraded to, so nothing was run; queue the upgrade again", app.Name)
	}
	if recipes.CompareRevision(to.Version, to.Revision, app.RecipeVersion, app.RecipeRevision) <= 0 {
		return app, fmt.Errorf("version %s revision %d of %s is not newer than the version %s revision %d app %s runs, so nothing was run", to.Version, to.Revision, app.Recipe, app.RecipeVersion, app.RecipeRevision, app.Name)
	}
	app.RecipeVersion, app.RecipeRevision, app.RecipeSHA256, app.UpgradeTo = to.Version, to.Revision, to.SHA256, nil
	return app, nil
}

// strategyWords says how a revision rolls out.
func strategyWords(rec *recipes.Recipe) string {
	if rec.Strategy() == "bluegreen" {
		return "blue/green: the running version serves until the new one is ready"
	}
	return "recreate: the app stops, then starts on the new version"
}

// ReportTries is how often a state report is tried before giving up.
const ReportTries = 6

// report tells the gateway the app's state, trying again with a growing
// wait (1s, 2s, 4s… or e.ReportBackoff) so an app does not stay stuck in
// installing or removing after one lost report. A report that never gets
// through is logged; the next request reports again.
func (e *Engine) report(ctx context.Context, r *run, id string, st gateway.AppStatus) {
	st.Message = r.scrub(st.Message)
	wait := e.ReportBackoff
	if wait <= 0 {
		wait = time.Second
	}
	for try := 1; ; try++ {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		_, err := e.Gateway.ReportApp(rctx, id, st)
		cancel()
		if err == nil {
			return
		}
		if try >= ReportTries {
			r.logf("could not report the app's state (%s) to the gateway after %d tries: %v", st.State, try, err)
			e.logger().ErrorContext(ctx, "the engine could not report an app's state to the gateway", "kind", "report", "app", id,
				"state", st.State, "tries", try, "err", r.scrub(err.Error()))
			return
		}
		r.logf("could not report the app's state (%s) to the gateway: %v; trying again in %s", st.State, err, wait)
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
		}
		wait *= 2
	}
}

func (e *Engine) remove(ctx context.Context, r *run, app gateway.App, purge bool) error {
	e.report(ctx, r, app.ID, gateway.AppStatus{State: "removing"})
	if purge {
		r.logf("Removing %s and deleting its data…", app.Name)
	} else {
		r.logf("Removing %s; its data is kept until you delete it…", app.Name)
	}
	kept, err := e.Cluster.RemoveApp(ctx, app.Namespace, app.ID, purge)
	var keptShared bool
	if err == nil {
		// After the app's pods are gone: its databases on the shared
		// instances are locked (kept) or dropped (purge).
		keptShared, err = e.removeShared(ctx, r, app, purge)
	}
	if err != nil {
		msg := r.scrub(err.Error())
		e.report(ctx, r, app.ID, gateway.AppStatus{State: "failed", Message: msg})
		return errors.New(msg)
	}
	// Kept data has no day: nothing deletes it until the app is removed
	// again with its data deleted (purge).
	msg := "removed; its data is kept until you delete it"
	switch {
	case purge:
		msg = "removed with its data"
	case keptShared && !kept:
		msg = "removed; its database is kept until you delete its data"
	case keptShared:
		msg = "removed; its data and its database are kept until you delete them"
	case !kept:
		msg = "removed; there was nothing on the box"
	}
	e.report(ctx, r, app.ID, gateway.AppStatus{State: "removed", Message: msg, Hosts: []string{}, Purged: purge, DataKept: kept || keptShared})
	r.logf("%s is %s.", app.Name, msg)
	return nil
}

// loadRecipe takes the app's recipe from the embedded catalog and checks
// it is byte for byte the one the gateway recorded.
func (e *Engine) loadRecipe(app gateway.App) (map[string]*recipes.Recipe, *recipes.Recipe, error) {
	types := e.Types
	if types == nil {
		types = recipes.BuiltinTypes
	}
	all, err := recipes.LoadAll(e.Recipes, types)
	if err != nil {
		return nil, nil, fmt.Errorf("the recipes built into hatchyard on this box do not load: %w", err)
	}
	rec, ok := all[app.Recipe]
	if !ok {
		return nil, nil, fmt.Errorf("the recipe %s is not built into hatchyard on this box; only built-in recipes can be installed for now. Update hatchyard on the box if the console's is newer", app.Recipe)
	}
	digest, err := recipes.Digest(e.Recipes, app.Recipe)
	if err != nil {
		return nil, nil, err
	}
	if digest != app.RecipeSHA256 {
		if recipes.CompareRevision(rec.Version, rec.Revision, app.RecipeVersion, app.RecipeRevision) > 0 {
			return nil, nil, fmt.Errorf("the recipe %s on this box is not the one app %s was recorded with: this box has the newer version %s revision %d, the app runs version %s revision %d. Upgrade the app to it first (Upgrade in the console, or hatchyard app upgrade %s)", app.Recipe, app.Name, rec.Version, rec.Revision, app.RecipeVersion, app.RecipeRevision, app.Name)
		}
		return nil, nil, fmt.Errorf("the recipe %s on this box is not the one app %s was recorded with (version %s here, %s there); run the same hatchyard version on the box and the gateway", app.Recipe, app.Name, rec.Version, app.RecipeVersion)
	}
	return all, rec, nil
}

func (e *Engine) deploy(ctx context.Context, r *run, app gateway.App, publish bool) (_ Result, retErr error) {
	all, rec, err := e.loadRecipe(app)
	if err != nil {
		return Result{}, err
	}
	if publish && (rec.Bootstrap == nil || !rec.Bootstrap.Manual) {
		return Result{}, fmt.Errorf("%s sets itself up; publish is only for an app whose setup is done by hand", rec.Name)
	}
	if err := recipes.CheckInputs(rec, app.Size, app.Config); err != nil {
		return Result{}, err
	}
	if rec.Source.Image == "" {
		return Result{}, fmt.Errorf("%s is built from source, which this hatchyard cannot do yet", rec.Name)
	}
	secrets, err := e.Gateway.AppSecrets(ctx, app.ID)
	if err != nil {
		return Result{}, fmt.Errorf("could not read the app's values from the gateway: %w", err)
	}
	if secrets.Generated == nil {
		secrets.Generated = map[string]string{}
	}
	if secrets.HashKey == "" {
		return Result{}, errors.New("the gateway sent no hash key for the app")
	}
	for _, fields := range secrets.Creds {
		for _, v := range fields {
			r.remember(v)
		}
	}
	for _, v := range secrets.Generated {
		r.remember(v)
	}
	for _, v := range secrets.Outputs {
		r.remember(v)
	}
	// Until its setup is done the app gets no public address: its Ingress
	// is held back, and one left from before is deleted, so the cluster
	// says what the record says.
	pending := bootPending(rec, app, secrets)
	if pending && legacyApp(app) {
		// Installed before automatic setup existed: its admin was made by
		// hand then. It keeps its address and is not set up again.
		at := e.now().UTC().Format(time.RFC3339)
		if err := e.Gateway.PutAppGenerated(ctx, app.ID, app.Name+"."+recipes.SetupLegacy, []byte(at)); err != nil {
			return Result{}, fmt.Errorf("could not keep in the gateway that %s was set up before automatic setup existed: %w", app.Name, err)
		}
		secrets.Generated[app.Name+"."+recipes.SetupLegacy] = at
		r.logf("%s was installed before automatic setup existed; its admin was made then, so it is not set up again.", app.Name)
		pending = false
	}

	// Plan: dependencies first, then the app.
	var nodes []*node
	top, err := e.resolve(ctx, r, all, rec, app, secrets, app.Name, app.Size, app.Config, secrets.Creds, 0, &nodes)
	if err != nil {
		return Result{}, err
	}

	// Hosts: none of the app's may be served by anything else.
	existing, err := e.Cluster.IngressHosts(ctx)
	if err != nil {
		return Result{}, err
	}
	var others []string
	for _, h := range existing {
		if h.Namespace != app.Namespace {
			others = append(others, h.Host)
		}
	}
	for _, n := range nodes {
		if err := n.resolved.CheckHosts(others); err != nil {
			return Result{}, err
		}
	}
	// The building blocks it runs on, installed and ready first.
	if err := e.ensureBlocks(ctx, r, app.Name, nodes); err != nil {
		return Result{}, err
	}

	// Generate.
	ips, err := e.Cluster.NodeIPs(ctx)
	if err != nil {
		return Result{}, err
	}
	var deps []*recipes.Resolved
	for _, n := range nodes {
		if n.resolved != top {
			deps = append(deps, n.resolved)
		}
	}
	// While a manual setup waits, the gateway may reach its one port, for
	// the private setup page (gateway/setup.go). closedPolicy is the app's
	// NetworkPolicy without that, applied once the app is published.
	manualWait := pending && rec.Bootstrap.Manual
	var closedPolicy *generate.Object
	var sets [][]generate.Object
	for _, n := range nodes {
		place := generate.App{IngressClass: e.IngressClass, Wildcard: e.Wildcard, NodeIPs: ips, Dependency: n.resolved != top}
		if n.resolved == top {
			place.Deps = deps
			place.Reach, place.ReachedBy = wirePeers(app)
			place.Shared = sharedPeers(r.shared, n.resolved.App)
			if manualWait {
				closed, err := generate.Generate(n.resolved, place)
				if err != nil {
					return Result{}, fmt.Errorf("could not build %s's objects: %w", n.resolved.App, err)
				}
				for i := range closed {
					if closed[i].GetKind() == "NetworkPolicy" {
						closedPolicy = &closed[i]
					}
				}
				if place.SetupPort = portOf(n.resolved, rec.Bootstrap.Port); place.SetupPort == 0 {
					return Result{}, fmt.Errorf("the setup port %s is not one of the app's ports", rec.Bootstrap.Port)
				}
			}
		}
		objs, err := generate.Generate(n.resolved, place)
		if err != nil {
			return Result{}, fmt.Errorf("could not build %s's objects: %w", n.resolved.App, err)
		}
		n.objects = objs
		sets = append(sets, objs)
	}
	// Who can reach it: the allow list on every Ingress of the app and its
	// dependencies, the Middleware in the first set applied.
	if sets, err = generate.Restrict(app.Namespace, app.Name, app.AllowMode, app.AllowCIDRs(), sets); err != nil {
		return Result{}, err
	}
	for i, n := range nodes {
		n.objects = sets[i]
	}
	if closedPolicy != nil {
		l := closedPolicy.GetLabels()
		if l == nil {
			l = map[string]string{}
		}
		l[cluster.AppIDLabel] = app.ID
		closedPolicy.SetLabels(l)
		// Whenever the run ends with the app anywhere but waiting for its
		// setup (failed, or published but its last apply failed), the
		// gateway's way to the setup port is closed again.
		defer func() {
			if retErr == nil {
				return
			}
			if se, ok := isSetup(retErr); ok && se != nil {
				return // still needs-setup: the setup page stays reachable
			}
			e.closeSetupPort(ctx, r, app, *closedPolicy)
		}()
	}
	if err := generate.CheckNames(sets...); err != nil {
		return Result{}, err
	}

	// Namespace: through its own closed path, never Apply. Every other
	// object carries the app's id, which removal, kept data and pruning go
	// by.
	var nsLabels map[string]string
	rendered := map[string]bool{}
	for _, n := range nodes {
		kept := n.objects[:0:0]
		for _, o := range n.objects {
			if o.GetKind() == "Namespace" && o.GetAPIVersion() == "v1" {
				if o.GetName() != app.Namespace {
					return Result{}, fmt.Errorf("the generator made namespace %s for app %s", o.GetName(), app.Name)
				}
				nsLabels = o.GetLabels()
				continue
			}
			l := o.GetLabels()
			if l == nil {
				l = map[string]string{}
			}
			l[cluster.AppIDLabel] = app.ID
			o.SetLabels(l)
			rendered[o.GetKind()+"/"+o.GetName()] = true
			kept = append(kept, o)
		}
		n.objects = kept
	}
	if nsLabels == nil {
		return Result{}, errors.New("the generator made no namespace for the app")
	}
	var held []generate.Object
	if pending {
		topNode := nodes[len(nodes)-1]
		kept := topNode.objects[:0:0]
		for _, o := range topNode.objects {
			if o.GetKind() == "Ingress" {
				held = append(held, o)
				delete(rendered, o.GetKind()+"/"+o.GetName())
				continue
			}
			kept = append(kept, o)
		}
		topNode.objects = kept
	}
	r.logf("Preparing namespace %s…", app.Namespace)
	if err := e.Cluster.EnsureAppNamespace(ctx, app.Namespace, app.ID, nsLabels); err != nil {
		return Result{}, err
	}
	e.report(ctx, r, app.ID, gateway.AppStatus{State: "installing", Message: "namespace ready", Placed: true})
	if err := e.Cluster.KeepAppData(ctx, app.Namespace, app.ID); err != nil {
		return Result{}, err
	}
	// Its databases on the shared instances, before the app starts.
	if err := e.provisionShared(ctx, r, app, all, ips); err != nil {
		return Result{}, err
	}

	// Apply and wait, dependencies first.
	for _, n := range nodes {
		manifests, err := generate.YAML(n.objects)
		if err != nil {
			return Result{}, err
		}
		r.logf("Applying %s (%s %s)…", n.resolved.App, n.recipe.Name, n.recipe.Version)
		if err := e.Cluster.Apply(ctx, app.Namespace, manifests); err != nil {
			if strings.Contains(err.Error(), "does not know the kind Rollout") {
				return Result{}, fmt.Errorf("%s upgrades blue/green, which runs on Argo Rollouts, and the server does not have it yet. Install Argo Rollouts from the building blocks, then try again", n.recipe.Name)
			}
			return Result{}, err
		}
		if err := e.wait(ctx, r, app.Namespace, n); err != nil {
			return Result{}, err
		}
	}
	if pending {
		topNode := nodes[len(nodes)-1]
		// No public address while private: an Ingress from before goes.
		pruned, err := e.Cluster.PruneApp(ctx, app.Namespace, app.ID, rendered)
		if err != nil {
			return Result{}, err
		}
		for _, p := range pruned {
			r.logf("Deleted %s: the app stays private until its setup is done.", p)
		}
		switch {
		case rec.Bootstrap.Manual && !publish:
			return Result{}, &SetupError{Msg: manualMessage(rec)}
		case rec.Bootstrap.Manual:
			if err := e.setupCheck(ctx, r, app, topNode); err != nil {
				if errors.Is(err, context.Canceled) {
					return Result{}, err
				}
				return Result{}, &SetupError{Failed: true, Msg: fmt.Sprintf("%s was not published, and stays private: %s", app.Name, r.scrub(err.Error()))}
			}
			at := e.now().UTC().Format(time.RFC3339)
			if err := e.Gateway.PutAppGenerated(ctx, app.ID, app.Name+"."+recipes.SetupConfirmed, []byte(at)); err != nil {
				return Result{}, fmt.Errorf("could not keep in the gateway that the setup was done: %w", err)
			}
			r.logf("The setup of %s is done; it gets its public address now.", app.Name)
			// Its setup page is closed to the gateway again.
			if closedPolicy != nil {
				held = append([]generate.Object{*closedPolicy}, held...)
			}
		default:
			if err := e.bootstrap(ctx, r, app, topNode, secrets); err != nil {
				if errors.Is(err, context.Canceled) {
					return Result{}, err
				}
				return Result{}, &SetupError{Failed: true, Msg: fmt.Sprintf("%s runs, but its first-run setup failed, so it stays private with no public address: %s. Fix the cause and choose Upgrade to try the setup again.", app.Name, r.scrub(err.Error()))}
			}
		}
		for _, o := range held {
			rendered[o.GetKind()+"/"+o.GetName()] = true
		}
		if len(held) > 0 {
			manifests, err := generate.YAML(held)
			if err != nil {
				return Result{}, err
			}
			r.logf("Giving %s its public address…", app.Name)
			if err := e.Cluster.Apply(ctx, app.Namespace, manifests); err != nil {
				return Result{}, err
			}
		}
	}
	// Prune what this render no longer has (an upgrade that dropped an
	// Ingress, a dependency or a ConfigMap). Only this app id's objects are
	// looked at, and volumes are never pruned.
	pruned, err := e.Cluster.PruneApp(ctx, app.Namespace, app.ID, rendered)
	if err != nil {
		return Result{}, err
	}
	for _, p := range pruned {
		r.logf("Deleted %s, which this version no longer has.", p)
	}
	res := Result{Hosts: []string{}, URLs: []string{}}
	for _, h := range top.Hosts {
		res.Hosts = append(res.Hosts, h.Host)
		res.URLs = append(res.URLs, "https://"+h.Host)
	}
	if len(res.URLs) > 0 {
		r.logf("%s is ready at %s", app.Name, strings.Join(res.URLs, ", "))
	} else {
		r.logf("%s is ready.", app.Name)
	}
	return res, nil
}

// resolve resolves one app (and, first, what it requires) and appends
// them to nodes in install order.
func (e *Engine) resolve(ctx context.Context, r *run, all map[string]*recipes.Recipe, rec *recipes.Recipe, app gateway.App, secrets gateway.AppSecrets,
	name, size string, config map[string]string, creds map[string]map[string]string, depth int, nodes *[]*node) (*recipes.Resolved, error) {
	if depth > MaxDepth {
		return nil, fmt.Errorf("%s requires recipes more than %d deep", app.Recipe, MaxDepth)
	}
	deps := map[string]map[string]recipes.Export{}
	for _, q := range rec.Requires {
		if depth == 0 {
			// Only the app's own requirements are recorded shared or not;
			// a dependency's are always its own instances.
			in, shared, err := sharedInstance(app, q.As)
			if err != nil {
				return nil, err
			}
			if shared {
				exports, err := e.sharedDatabase(ctx, r, all, app, secrets, name, q, in)
				if err != nil {
					return nil, err
				}
				deps[q.As] = exports
				continue
			}
		}
		dep, ok := all[q.Recipe]
		if !ok {
			return nil, fmt.Errorf("%s requires %s, which is not built into hatchyard on this box", rec.Name, q.Recipe)
		}
		if dep.Bootstrap != nil {
			return nil, fmt.Errorf("%s requires %s, which has a first-run setup of its own; that is not supported yet", rec.Name, q.Recipe)
		}
		if len(dep.RequiredCredentialFields()) > 0 {
			return nil, fmt.Errorf("%s requires %s, which needs a credential of its own; that is not supported yet", rec.Name, q.Recipe)
		}
		depSize := q.Size
		if depSize == "" || depSize == "inherit" {
			depSize = size
		}
		if _, ok := dep.Sizes[depSize]; !ok {
			depSize = "small"
		}
		res, err := e.resolve(ctx, r, all, dep, app, secrets, recipes.DependencyApp(name, q.As), depSize, nil, nil, depth+1, nodes)
		if err != nil {
			return nil, err
		}
		deps[q.As] = res.Exports
	}

	// Generated secrets: kept in the gateway, made once.
	have := map[string]string{}
	for _, s := range rec.Secrets {
		if v := secrets.Generated[name+"."+s.Name]; v != "" {
			have[s.Name] = v
		}
	}
	made, err := recipes.NewSecrets(rec, have)
	if err != nil {
		return nil, err
	}
	for _, s := range rec.Secrets {
		v := made[s.Name]
		r.remember(v)
		if have[s.Name] == "" {
			if err := e.Gateway.PutAppGenerated(ctx, app.ID, name+"."+s.Name, []byte(v)); err != nil {
				return nil, fmt.Errorf("could not keep %s's generated value %s in the gateway: %w", name, s.Name, err)
			}
		}
	}

	in := recipes.Inputs{
		App: name, InstallID: secrets.HashKey, Namespace: app.Namespace, Domain: e.Domain, Size: size,
		Config: config, Secrets: made, Creds: map[string]map[string]string{}, Deps: deps,
	}
	for _, n := range rec.Needs {
		if c, ok := creds[n.As]; ok {
			in.Creds[n.As] = c
		}
	}
	// Secret settings travel with the credentials, under their own need
	// name, and only the app itself has them (a dependency has none).
	if depth == 0 {
		in.Settings = creds[recipes.SettingsNeed]
		// Domains of the app's own: Resolve checks each against the stack's
		// domain, and deploy checks them against every Ingress.
		in.ExtraHosts = app.ExtraHosts
		// The host prefixes the gateway chose when it recorded the app:
		// its address, the same on every deploy. None means the recipe's.
		in.Prefixes = app.Prefixes
	}
	res, err := recipes.Resolve(rec, in)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	for _, x := range res.Exports {
		if x.Secret {
			r.remember(x.Value)
		}
	}
	*nodes = append(*nodes, &node{recipe: rec, resolved: res})
	return res, nil
}

// wait waits for the node's workload to be ready, up to health.start plus
// the pull grace, writing a progress line every e.Progress.
func (e *Engine) wait(ctx context.Context, r *run, ns string, n *node) error {
	kind, name := "", ""
	for _, o := range n.objects {
		if k := o.GetKind(); k == "Deployment" || k == "Rollout" {
			kind, name = k, o.GetName()
		}
	}
	if kind == "" {
		return nil
	}
	poll, progress, grace := e.Poll, e.Progress, e.PullGrace
	if poll <= 0 {
		poll = 5 * time.Second
	}
	if progress <= 0 {
		progress = 10 * time.Second
	}
	if grace <= 0 {
		grace = DefaultPullGrace
	}
	timeout := time.Duration(n.resolved.StartSeconds)*time.Second + grace
	if e.MaxWait > 0 && timeout > e.MaxWait {
		timeout = e.MaxWait
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	t := time.NewTicker(poll)
	defer t.Stop()
	lastSaid := time.Time{}
	for {
		ok, msg, err := e.Cluster.AppReady(ctx, ns, name, kind)
		if err == nil && ok {
			r.logf("%s is ready (%s).", n.resolved.App, msg)
			return nil
		}
		if time.Since(lastSaid) >= progress {
			if err != nil {
				msg = err.Error()
			}
			r.logf("Waiting for %s: %s", n.resolved.App, msg)
			lastSaid = time.Now()
		}
		select {
		case <-ctx.Done():
			tail := e.Cluster.AppLogTail(ctx, ns, n.resolved.App, LogLines)
			what := fmt.Sprintf("%s did not become ready within %s", n.resolved.App, timeout)
			if kind == "Rollout" {
				what += "; the earlier version, if any, keeps serving"
			}
			if errors.Is(ctx.Err(), context.Canceled) {
				return ctx.Err()
			}
			if tail != "" {
				return fmt.Errorf("%s. Last lines of its log:\n%s", what, r.scrub(tail))
			}
			return errors.New(what)
		case <-t.C:
		}
	}
}

// closeSetupPort applies the app's NetworkPolicy without the gateway's way
// to its setup port, on a context of its own so a cancelled run still
// closes it. A failure is logged: the next run applies it again.
func (e *Engine) closeSetupPort(ctx context.Context, r *run, app gateway.App, policy generate.Object) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	manifests, err := generate.YAML([]generate.Object{policy})
	if err == nil {
		err = e.Cluster.Apply(ctx, app.Namespace, manifests)
	}
	if err != nil {
		r.logf("Could not close %s's setup page to the gateway: %v", app.Name, err)
		return
	}
	r.logf("Closed %s's setup page to the gateway.", app.Name)
}

// wirePeers are the other apps the app may call (the apps of its stack it
// takes a value from, each on its main port) and the apps that may call
// it, from the gateway's record. Each peer is named once per port.
func wirePeers(app gateway.App) (reach, reachedBy []generate.Peer) {
	seen := map[generate.Peer]bool{}
	for _, w := range app.Wires {
		p := generate.Peer{AppID: w.From, Port: w.Port}
		if w.Port > 0 && !seen[p] {
			seen[p] = true
			reach = append(reach, p)
		}
	}
	clear(seen)
	for _, b := range app.ReachedBy {
		p := generate.Peer{AppID: b.App, Port: b.Port}
		if !seen[p] {
			seen[p] = true
			reachedBy = append(reachedBy, p)
		}
	}
	return reach, reachedBy
}
