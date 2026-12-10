package cli

// The agent's side of recipe apps: a {kind: recipe} request is checked
// here and run by internal/engine, under the same installer lock as a
// bundle and with the same heartbeats and scrubbing.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	recipesfs "github.com/hatch-work/hatchyard/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/engine"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// recipeCatalogFS is the recipe catalog the box trusts: the one built into
// hatchyard. Tests replace it.
var recipeCatalogFS fs.FS = recipesfs.FS

// agentSweepEvery is how often the agent deletes kept app data whose day
// has passed.
const agentSweepEvery = 24 * time.Hour

var appIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// templateCatalogFS is the template catalog the box trusts: the one built
// into hatchyard. Tests replace it.
var templateCatalogFS fs.FS = templatesfs.FS

// recipeRunner runs one recipe or template request; engineRunner is one.
type recipeRunner interface {
	Run(ctx context.Context, req gateway.InstallRequest) (engine.Result, error)
	RunTemplate(ctx context.Context, req gateway.InstallRequest) (engine.Result, error)
}

// engineRunner is the engine with the box's own template catalog.
type engineRunner struct{ *engine.Engine }

func (r engineRunner) RunTemplate(ctx context.Context, req gateway.InstallRequest) (engine.Result, error) {
	return r.Engine.RunTemplate(ctx, req, templateCatalogFS)
}

// appGateway is the engine's gateway: the app record through the operator
// key, the app's values and its state through the agent key.
type appGateway struct{ op, agent *client.Client }

func (g appGateway) App(ctx context.Context, id string) (gateway.App, error) {
	return g.op.App(ctx, id)
}
func (g appGateway) AppSecrets(ctx context.Context, id string) (gateway.AppSecrets, error) {
	return g.agent.AppSecrets(ctx, id)
}
func (g appGateway) PutAppGenerated(ctx context.Context, id, name string, value []byte) error {
	return g.agent.PutAppGenerated(ctx, id, name, value)
}
func (g appGateway) PutAppOutput(ctx context.Context, id, name string, value []byte) error {
	return g.agent.PutAppOutput(ctx, id, name, value)
}
func (g appGateway) ReportApp(ctx context.Context, id string, st gateway.AppStatus) (gateway.App, error) {
	return g.agent.ReportApp(ctx, id, st)
}

// newRecipeRunner builds the engine for one request: the cluster from the
// install's kubeconfig and the gateway through both keys. Tests replace it.
var newRecipeRunner = func(cfg *config.Install, opKey, agentKey string, log func(string)) (recipeRunner, error) {
	kube, _, err := cluster.Connect(cfg.Kubeconfig)
	if err != nil {
		return nil, err
	}
	class := cfg.IngressClass
	if class == "" {
		class = bundles.DefaultIngressClass
	}
	return engineRunner{&engine.Engine{
		Cluster:      kube,
		Gateway:      appGateway{op: client.New(cfg.Gateway.URL, opKey), agent: client.New(cfg.Gateway.URL, agentKey)},
		Recipes:      recipeCatalogFS,
		Domain:       cfg.Domain,
		IngressClass: class,
		Wildcard:     cfg.WildcardZone(),
		Log:          log,
	}}, nil
}

// sweepRetained deletes the kept data of removed apps whose day has
// passed. Tests replace it.
var sweepRetained = func(ctx context.Context, cfg *config.Install) ([]string, error) {
	kube, _, err := cluster.Connect(cfg.Kubeconfig)
	if err != nil {
		return nil, err
	}
	return kube.SweepRetained(ctx, time.Now())
}

// agentKey is HATCHYARD_AGENT_KEY, or the key hatchyard up saved in dir,
// or "" when there is none.
func agentKey(dir string) string {
	if k := strings.TrimSpace(os.Getenv("HATCHYARD_AGENT_KEY")); k != "" {
		return k
	}
	b, err := os.ReadFile(filepath.Join(dir, agentKeyFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// checkRecipe refuses a recipe request this agent must not run. Only the
// action, the app id and purge are taken from the request; the recipe,
// size and settings come from the app record.
func (a *agent) checkRecipe(req gateway.InstallRequest) string {
	switch req.Action {
	case "add", "upgrade", "publish", "remove":
	default:
		return fmt.Sprintf("The action %q is not one this agent knows (add, upgrade, publish or remove), so nothing was run.", req.Action)
	}
	if req.Purge && req.Action != "remove" {
		return "purge is only allowed with remove, so nothing was run."
	}
	if !appIDPattern.MatchString(req.App) {
		return "The request names no valid app, so nothing was run."
	}
	if req.Bundle != "" || len(req.Set) > 0 {
		return "A recipe request takes no building block and no settings; the app record holds them. Nothing was run."
	}
	return ""
}

// checkTemplate refuses a template request this agent must not run. The
// work it carries is checked again by the engine against the template
// built into this binary.
func (a *agent) checkTemplate(req gateway.InstallRequest) string {
	switch req.Action {
	case "add", "remove":
	default:
		return fmt.Sprintf("The action %q is not one a template install takes (add or remove), so nothing was run.", req.Action)
	}
	if req.Purge && req.Action != "remove" {
		return "purge is only allowed with remove, so nothing was run."
	}
	if !appIDPattern.MatchString(req.App) {
		return "The request names no valid install, so nothing was run."
	}
	if req.Bundle != "" || len(req.Set) > 0 || req.Recipe != "" {
		return "A template request takes no building block, recipe or settings. Nothing was run."
	}
	if req.Action == "add" && req.Template == nil {
		return "The template request carries no plan, so nothing was run."
	}
	if req.Action == "remove" && req.Template != nil {
		return "A remove request carries no plan, so nothing was run."
	}
	return ""
}

// runRecipe runs a checked recipe or template request under the installer
// lock.
func (a *agent) runRecipe(ctx context.Context, io IO, req gateway.InstallRequest) error {
	unlock, err := fileLock(a.dir)(bundles.InstallLock)
	if err != nil {
		var busy *lockBusyError
		if errors.As(err, &busy) {
			return &busyError{msg: err.Error()}
		}
		return err
	}
	defer unlock()
	cfg, err := config.LoadInstall(a.dir)
	if err != nil {
		return err
	}
	ak := agentKey(a.dir)
	if ak == "" {
		return fmt.Errorf("this box has no agent key (%s), which the agent needs to read an app's credentials. Run hatchyard upgrade on the box to make one (or hatchyard upgrade --rotate-agent-key for a new one), then queue the request again", filepath.Join(a.dir, agentKeyFile))
	}
	a.mu.Lock()
	a.agentKey = ak
	a.mu.Unlock()
	runner, err := newRecipeRunner(cfg, a.key, ak, func(s string) { fmt.Fprintln(io.Stdout, s) })
	if err != nil {
		return err
	}
	if eng, ok := runner.(engineRunner); ok {
		// Back the app up before an upgrade or remove.
		eng.Snapshots = engineSnapshots{dir: a.dir, log: func(s string) { fmt.Fprintln(io.Stdout, s) }}
		// Install what the app runs on before it, under the lock held here.
		eng.Blocks = agentBlocks{dir: a.dir, io: io}
	}
	// A sleeping app is started first (agent_sleep.go).
	_ = a.wakeForRequest(ctx, req, func(s string) { fmt.Fprintln(io.Stdout, s) })
	var res engine.Result
	if req.Kind == "template" {
		res, err = runner.RunTemplate(ctx, req)
	} else {
		res, err = runner.Run(ctx, req)
	}
	if err != nil {
		return err
	}
	switch {
	case req.Kind == "template" && req.Action == "remove":
		fmt.Fprintln(io.Stdout, "The install's cluster part is removed.")
	case req.Kind == "template" && len(res.URLs) > 0:
		fmt.Fprintf(io.Stdout, "The cluster part is ready; the first build puts the code at %s\n", strings.Join(res.URLs, ", "))
	case len(res.URLs) > 0:
		fmt.Fprintf(io.Stdout, "The app is ready at %s\n", strings.Join(res.URLs, ", "))
	case res.Private:
		fmt.Fprintln(io.Stdout, "The app runs, but stays private until its setup is done; its page in the console says how.")
	case req.Action != "remove":
		fmt.Fprintln(io.Stdout, "The app is ready.")
	}
	return nil
}

// agentBlocks installs the building blocks an app runs on (such as Argo
// Rollouts for one that upgrades blue/green) before the engine applies
// it, the way hatchyard add does. The caller holds the installer lock
// (runRecipe), so it is not taken again.
type agentBlocks struct {
	dir string
	io  IO
}

// EnsureBlock installs the building block name unless the box has it
// recorded, and returns once it is installed and ready (the installer
// waits for that) and recorded, here and in the gateway.
func (b agentBlocks) EnsureBlock(ctx context.Context, name string) (bool, error) {
	env, err := openInstall(b.dir)
	if err != nil {
		return false, err
	}
	if _, ok := env.cfg.Bundles[name]; ok {
		return false, nil
	}
	if env.cfg.IPMode() {
		return false, errIPModeNotYet("Adding a building block (" + name + ")")
	}
	env.held = true // runRecipe holds the installer lock
	m, _, err := env.catalog.Get(name)
	if err != nil {
		return false, err
	}
	ops, err := env.installer(b.io, true)
	if err != nil {
		return false, err
	}
	fmt.Fprintf(b.io.Stdout, "Installing %s first, which the app runs on…\n", name)
	if err := env.addAndRecord(ctx, ops, m, env.target(env.savedSet(name, nil))); err != nil {
		return false, err
	}
	return true, nil
}

// maybeSweep deletes expired kept app data once a day.
func (a *agent) maybeSweep(ctx context.Context) {
	if !a.lastSweep.IsZero() && time.Since(a.lastSweep) < agentSweepEvery {
		return
	}
	a.lastSweep = time.Now()
	cfg, err := config.LoadInstall(a.dir)
	if err != nil {
		a.logf(ctx, slog.LevelError, "could not read the install to delete kept app data: %s", sentence(err))
		return
	}
	gone, err := sweepRetained(ctx, cfg)
	for _, ns := range gone {
		a.logf(ctx, slog.LevelInfo, "deleted the kept data of removed app namespace %s", ns)
	}
	if err != nil {
		a.logf(ctx, slog.LevelError, "could not delete kept app data: %s", a.scrub(sentence(err)))
	}
}
