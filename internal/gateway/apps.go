package gateway

// App records and their credentials (task T5 of the engine spec).
//
// The console records an app (POST /api/apps), pushes the values of the
// credentials bound to it (PUT /api/apps/{id}/secrets/{need.field}) and
// queues {kind: recipe} requests. The agent on the box reads the record,
// fetches the app's values with its own key (the agent grant) and reports
// the app's state. Who can do what:
//
//   - operator keys (the console, the box's CLI): create, list, read and
//     delete records; write and delete credential values; never read one.
//   - the agent key: read an app's values, store values it generated and
//     the outputs of the app's bootstrap, report state. It reaches nothing
//     else on /api.
//   - an operator key may read an app's admin login once
//     (apps_bootstrap.go), for the console to show its installer.
//   - AI keys: the apps.* tools, which show no value and cannot bind one.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// AgentGrant is the grant of the box's agent key. It opens only the agent's
// routes (reading an app's values, storing generated ones, reporting state),
// gives no tool and no operator access, and cannot be given through the API:
// the gateway makes the agent key itself from HATCHYARD_AGENT_KEY_SHA256.
const AgentGrant = "agent"

// AgentKeyName is the name of the key BootstrapAgentKey makes.
const AgentKeyName = "hatchyard-agent"

// Limits on app records and values.
const (
	// MaxAppName keeps every object name the generator makes from the app
	// name (<app>-d-<alias>-v-<volume> and the like) inside 63 characters
	// for ordinary recipes; the generator checks the rest.
	MaxAppName       = 30
	maxAppValue      = 16 << 10
	maxAppValues     = 50
	maxAppMessage    = 4096
	maxAppHosts      = 20
	appGeneratedName = `^[a-z][a-z0-9-]{0,62}\.[a-z][a-z0-9_]{0,62}$`
)

var (
	appNameRe      = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
	appIDRe        = regexp.MustCompile(`^[0-9a-f]{32}$`)
	appGeneratedRe = regexp.MustCompile(appGeneratedName)
	hostRe         = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	appStates      = map[string]bool{"installing": true, "running": true, appNeedsInput: true, "failed": true, "removing": true, "removed": true}
)

// appNeedsInput is the app state that only the customer can move on from:
// the console shows it as Needs your input. An app's own first-run setup
// is one; a template install whose run stopped is shown as one too
// (viewOf), with the run's reason as its message.
const appNeedsInput = "needs-setup"

// IsAgent reports whether the key carries the agent grant.
func IsAgent(k Key) bool {
	if k.Member != "" {
		return false
	}
	for _, g := range k.Grants {
		if g == AgentGrant {
			return true
		}
	}
	return false
}

// AppNamespace is the namespace of the app called name.
func AppNamespace(name string) string { return "app-" + name }

// initRecipes loads the recipes this gateway accepts: the catalog built into
// the binary (a signed index comes later), or Options.RecipeFS in tests.
func (g *Gateway) initRecipes() error {
	fsys := g.opts.RecipeFS
	if fsys == nil {
		fsys = recipesfs.FS
	}
	all, err := recipes.LoadAll(fsys, recipes.BuiltinTypes)
	if err != nil {
		return fmt.Errorf("the recipes built into hatchyard do not load: %w", err)
	}
	g.recipeFS, g.recipes = fsys, all
	return nil
}

// RecipeNames lists the recipes this gateway offers, sorted. An unlisted
// recipe (listed: false) is left out, though it still installs by its
// exact name.
func (g *Gateway) RecipeNames() []string {
	out := make([]string, 0, len(g.recipes))
	for n, r := range g.recipes {
		if r.Unlisted() {
			continue
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (g *Gateway) recipe(name string) (*recipes.Recipe, error) {
	r, ok := g.recipes[name]
	if !ok {
		return nil, refuse(http.StatusBadRequest, "there is no recipe named %s on this gateway; it has %s", name, strings.Join(g.RecipeNames(), ", "))
	}
	return r, nil
}

// NotInCatalogNote tells a person what an app whose recipe was taken out
// of the catalog still does.
const NotInCatalogNote = "This app is no longer in the catalog. It keeps running; you can remove it or keep it, but it cannot be upgraded or installed again."

// notInCatalog refuses a change to app a that needs its recipe.
func notInCatalog(a App) error {
	return refuse(http.StatusConflict, "%s (recipe %s): %s", a.Name, a.Recipe, NotInCatalogNote)
}

// appRecipe is the recipe of an existing app, or a plain refusal when it
// is no longer in the catalog.
func (g *Gateway) appRecipe(a App) (*recipes.Recipe, error) {
	r, ok := g.recipes[a.Recipe]
	if !ok {
		return nil, notInCatalog(a)
	}
	return r, nil
}

func (g *Gateway) audit(ctx context.Context, keyName, tool, summary string, status Status, errText string) {
	_ = g.Record(ctx, Call{KeyName: keyName, Tool: tool, ArgsSummary: summary, Status: status, Error: errText})
}

// CheckAppName refuses a name an app may not have: the gateway's rule for
// app names, and the names Hatchyard keeps for itself. The console checks
// its install form with it, so the form and the gateway never disagree.
func CheckAppName(name string) error {
	if !appNameRe.MatchString(name) || len(name) > MaxAppName {
		return fmt.Errorf("the app name must be 1 to %d lower-case letters, digits and dashes, starting with a letter", MaxAppName)
	}
	if recipes.IsReservedHost(name) {
		return fmt.Errorf("%s is a name Hatchyard keeps for itself; choose another", name)
	}
	return nil
}

// CreateApp records a new app in state new. Nothing is deployed until a
// recipe request is queued for it.
func (g *Gateway) CreateApp(ctx context.Context, keyName string, in AppInput) (App, error) {
	if g.ipMode() {
		if in.Template != "" {
			return App{}, refuseIPMode("Deploying a template")
		}
		return App{}, refuseIPMode("Deploying an app")
	}
	if in.Template != "" {
		return g.createTemplateApp(ctx, keyName, in)
	}
	if len(in.Hosts) > 0 {
		return App{}, refuse(http.StatusBadRequest, "an app's hosts are chosen by the gateway; only a template install gives its own")
	}
	if err := CheckAppName(in.Name); err != nil {
		return App{}, refuse(http.StatusBadRequest, "%s", err.Error())
	}
	r, err := g.recipe(in.Recipe)
	if err != nil {
		return App{}, err
	}
	if in.Size == "" {
		// The default, never above the server's biggest size.
		in.Size = g.capSize("small")
	}
	if err := recipes.CheckInputs(r, in.Size, in.Config); err != nil {
		return App{}, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
	}
	if !g.sizeAllowed(in.Size) {
		return App{}, g.sizeRefusal()
	}
	digest, err := recipes.Digest(g.recipeFS, r.Name)
	if err != nil {
		return App{}, fmt.Errorf("the recipe could not be read: %w", err)
	}
	cfg := map[string]string{}
	for k, v := range in.Config {
		cfg[k] = v
	}
	// Read before the lock: the cluster may be slow to answer.
	ingress := g.ingressHosts(ctx)
	room := g.readRoom(ctx)
	g.appsMu.Lock()
	defer g.appsMu.Unlock()
	existing, err := g.store.ListApps()
	if err != nil {
		return App{}, fmt.Errorf("the apps could not be counted: %w", err)
	}
	if len(existing) >= g.maxApps() {
		return App{}, g.appLimitRefusal()
	}
	extra, err := checkExtraHosts(in.ExtraHosts, g.opts.Domain, "", existing)
	if err != nil {
		return App{}, err
	}
	wires, err := g.checkWires(r, in.Wires, existing, cfg)
	if err != nil {
		return App{}, err
	}
	if len(wires) > 0 {
		// A wire may have set a plain setting: check them all again.
		if err := recipes.CheckInputs(r, in.Size, cfg); err != nil {
			return App{}, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
		}
	}
	// The app's address: the recipe's when free, else one of its own, kept
	// on the record so it never changes.
	prefixes, err := g.choosePrefixes(r, in.Name, in.Prefixes, existing, ingress)
	if err != nil {
		return App{}, fmt.Errorf("the app's address could not be chosen: %w", err)
	}
	deps := g.decideDependencies(r)
	// The app's own instances of what it requires have sizes too.
	if err := g.checkAppSize(r, in.Size, deps); err != nil {
		return App{}, err
	}
	if err := g.checkRoom(room, in.Name, []roomPart{{recipe: r, size: in.Size, deps: deps}}, existing); err != nil {
		return App{}, err
	}
	access, err := g.checkNewAppAccess(in.Access, r.NewAppAccess())
	if err != nil {
		return App{}, err
	}
	at := g.now().UTC()
	a := App{
		ID: randomHex(16), Name: in.Name, Recipe: r.Name, RecipeVersion: r.Version, RecipeRevision: r.Revision,
		RecipeSHA256: digest, Namespace: AppNamespace(in.Name), Size: in.Size, Config: cfg, State: "new",
		Hosts: []string{}, CreatedBy: scrubText(in.CreatedBy, maxRequestedBy), CreatedAt: at, UpdatedAt: at, Credentials: []string{},
		ExtraHosts: extra, Prefixes: prefixes, Wires: wires, Dependencies: deps,
		Access: access, MemberScope: MemberScopeTeam, Members: []int64{},
	}
	if err := g.store.InsertApp(a, randomHex(24)); err != nil {
		if errors.Is(err, store.ErrAppTaken) {
			if old, err := g.store.AppByName(in.Name); err == nil && keepsData(old) {
				return App{}, refuse(http.StatusConflict, "%s", keptDataHoldsName(old, keptDataAgainCLI(old)))
			}
			return App{}, refuse(http.StatusConflict, "an app named %s already exists", in.Name)
		}
		return App{}, fmt.Errorf("the app could not be stored: %w", err)
	}
	// The app's tool bundle may hold a token from an earlier app of this
	// name whose record went without a purge.
	if err := g.store.DeleteSecretsWithPrefix(AppToolBundle(a.Name), ""); err != nil {
		return App{}, fmt.Errorf("the app's old tool values could not be dropped: %w", err)
	}
	if a.RevealToken, err = g.mintRevealToken(ctx, a.ID); err != nil {
		return App{}, err
	}
	if a.SetupToken, err = g.mintSetupToken(ctx, a.ID); err != nil {
		return App{}, err
	}
	g.kickDoor()
	summary := fmt.Sprintf(`{"app":%q,"name":%q,"recipe":%q,"size":%q,"access":%q}`, a.ID, a.Name, a.Recipe, a.Size, a.Access)
	if len(wires) > 0 {
		summary = fmt.Sprintf(`{"app":%q,"name":%q,"recipe":%q,"size":%q,"wires":%q}`, a.ID, a.Name, a.Recipe, a.Size, describeWires(wires))
	}
	g.audit(ctx, keyName, "apps.create", summary, StatusOK, "")
	one := []App{a}
	g.withPeers(one, append(existing, a))
	return one[0], nil
}

// checkExtraHosts checks the domains of an app's own: each a public name
// recipes.CheckExtraHost accepts, none twice, and none another app (any
// in others but the one with id self) serves or has asked for. platform is
// the stack's domain (Options.Domain): nothing equal to it or under it,
// where the gateway and the platform tools live, and no "hatchyard" name.
// The console checks the same before it calls, and proves the team owns
// the name; the gateway does not, so the proof is the console's alone.
// The engine checks against every Ingress before it applies anything.
func checkExtraHosts(hosts []string, platform, self string, others []App) ([]string, error) {
	out := []string{}
	for _, h := range hosts {
		out = append(out, strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), ".")))
	}
	if err := recipes.CheckExtraHosts(out, platform); err != nil {
		return nil, refuse(http.StatusBadRequest, "%s", sentenceOf(err))
	}
	for _, o := range others {
		if o.ID == self {
			continue
		}
		for _, h := range out {
			if contains(o.Hosts, h) || contains(o.ExtraHosts, h) {
				return nil, refuse(http.StatusConflict, "%s is already a domain of app %s", h, o.Name)
			}
		}
	}
	return out, nil
}

// SetAppExtraHosts replaces the domains of an app's own. Nothing changes on
// the box until a recipe request deploys the app again; for a stopped app
// its start queues that deploy (appctl.go).
func (g *Gateway) SetAppExtraHosts(ctx context.Context, keyName, id string, hosts []string) (App, error) {
	if !appIDRe.MatchString(id) {
		return App{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	g.appsMu.Lock()
	defer g.appsMu.Unlock()
	all, err := g.store.ListApps()
	if err != nil {
		return App{}, fmt.Errorf("the apps could not be read: %w", err)
	}
	extra, err := checkExtraHosts(hosts, g.opts.Domain, id, all)
	if err != nil {
		return App{}, err
	}
	now := g.now().UTC()
	a, err := g.store.UpdateApp(id, func(a *App) error {
		if a.State == "removing" {
			return refuse(http.StatusConflict, "app %s is being removed", a.Name)
		}
		if a.AllowMode == model.AllowTunnel && len(extra) > 0 {
			return refuse(http.StatusConflict, "%s is reached only through your private network, which works with its Hatchyard name only for now: it can't have domains of its own", a.Name)
		}
		if a.Stopped != nil && !slices.Equal(a.ExtraHosts, extra) {
			// Deployed by the start (appctl.go).
			a.Stopped.DeployBy = keyName
		}
		a.ExtraHosts = extra
		a.UpdatedAt = now
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return App{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	if err != nil {
		return App{}, err
	}
	g.audit(ctx, keyName, "apps.hosts", fmt.Sprintf(`{"app":%q,"extra_hosts":%q}`, id, strings.Join(extra, ",")), StatusOK, "")
	return a, nil
}

// ListApps returns every app, by name.
func (g *Gateway) ListApps(ctx context.Context) ([]App, error) {
	apps, err := g.store.ListApps()
	if apps == nil {
		apps = []App{}
	}
	if err != nil {
		return apps, err
	}
	for i := range apps {
		g.markWithdrawn(&apps[i])
		g.fillDependencies(&apps[i])
	}
	g.withPeers(apps, slices.Clone(apps))
	for i := range apps {
		g.fillSleep(&apps[i])
		apps[i].AllowFixed = g.ipMode()
		apps[i].AccessFixed = g.accessFixed()
	}
	g.fillSigninAll(apps)
	g.fillHealthAll(apps)
	return apps, nil
}

// GetApp reads one app by id.
func (g *Gateway) GetApp(ctx context.Context, id string) (App, error) {
	if !appIDRe.MatchString(id) {
		return App{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	a, _, err := g.store.GetApp(id)
	if errors.Is(err, store.ErrNotFound) {
		return App{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	if err != nil {
		return a, err
	}
	g.markWithdrawn(&a)
	g.fillDependencies(&a)
	return g.peeredWithSleep(a)
}

// peeredWithSleep is peered with the app's sleep in effect filled in.
func (g *Gateway) peeredWithSleep(a App) (App, error) {
	a, err := g.peered(a)
	if err == nil {
		g.fillSleep(&a)
		a.AllowFixed = g.ipMode()
		a.AccessFixed = g.accessFixed()
		g.fillSigninOne(&a)
		g.fillHealthOne(&a)
	}
	return a, err
}

// AppByName reads one app by name.
func (g *Gateway) AppByName(ctx context.Context, name string) (App, error) {
	a, err := g.store.AppByName(name)
	if errors.Is(err, store.ErrNotFound) {
		return App{}, refuse(http.StatusNotFound, "there is no app named %s", name)
	}
	if err != nil {
		return a, err
	}
	g.markWithdrawn(&a)
	g.fillDependencies(&a)
	return g.peeredWithSleep(a)
}

// keepsData reports whether a is removed with its data kept on the box.
func keepsData(a App) bool { return a.State == "removed" && a.DataKept }

// keptDataHoldsName says, in plain words, why a new app may not take the
// name of a removed app whose data is kept, and how to free it. A new app
// never takes over another app's data. again says how that app is
// installed again over its data, for whoever asked (keptDataAgainCLI, or
// the MCP tool's words); "" when it cannot be (a template install).
func keptDataHoldsName(a App, again string) string {
	what := "recipe " + a.Recipe
	if a.Template != "" {
		what, again = "template "+a.Template, ""
	}
	if again != "" {
		again = " " + again + "."
	}
	return fmt.Sprintf("the name %s is taken: an app of that name (%s) was removed and its data is kept.%s "+
		"Otherwise choose another name, or remove %s again with purge to delete its data and free the name", a.Name, what, again, a.Name)
}

// keptDataAgainCLI is how an operator installs a removed app again over
// its kept data: the command, and the API request it sends.
func keptDataAgainCLI(a App) string {
	return fmt.Sprintf(`To install %s again with its data, run on the server: hatchyard app install %s --name %s --use-kept-data (over the API: POST /api/installs {"kind":"recipe","action":"add","app":"%s"})`, a.Name, a.Recipe, a.Name, a.ID)
}

// DeleteApp forgets an app and every value kept for it. Only an app with
// nothing on the box may go: new, removed without kept data, or failed
// before its namespace was made. Kept data belongs to this app's id, so it
// must be purged (remove with purge) before the record goes.
func (g *Gateway) DeleteApp(ctx context.Context, keyName, id string) error {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return err
	}
	switch {
	case a.State == "removed" && a.DataKept:
		return refuse(http.StatusConflict, "app %s's data is kept on the box; remove it with purge first, then delete its record", a.Name)
	case a.State == "new", a.State == "removed", a.State == "failed" && !a.Placed:
	default:
		return refuse(http.StatusConflict, "app %s is %s on the box; remove it first, then delete its record", a.Name, a.State)
	}
	if err := g.store.DeleteApp(id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return refuse(http.StatusNotFound, "there is no app %s", id)
		}
		return err
	}
	if err := g.store.DeleteSecretsWithPrefix(AppToolBundle(a.Name), ""); err != nil {
		return fmt.Errorf("the app's tool values could not be dropped: %w", err)
	}
	g.EndSetupSessions(ctx, a.ID, "the app was deleted")
	g.endAppDoorSessions(ctx, a.ID)
	g.appRemovedChanges(ctx, a.ID, g.now())
	g.audit(ctx, keyName, "apps.delete", fmt.Sprintf(`{"app":%q,"name":%q}`, a.ID, a.Name), StatusOK, "")
	return nil
}

// checkCredentialName splits "<need>.<field>" and checks the app's recipe
// reads that field.
func (g *Gateway) checkCredentialName(a App, name string) error {
	if a.Template != "" {
		return g.checkTemplateValueName(a, name)
	}
	r, err := g.appRecipe(a)
	if err != nil {
		return err
	}
	need, field, ok := strings.Cut(name, ".")
	fields, known := r.CredentialFields()[need]
	if !ok || !known || !contains(fields, field) {
		var all []string
		for n, fs := range r.CredentialFields() {
			for _, f := range fs {
				all = append(all, n+"."+f)
			}
		}
		sort.Strings(all)
		if len(all) == 0 {
			return refuse(http.StatusBadRequest, "%s needs no credentials", a.Recipe)
		}
		return refuse(http.StatusBadRequest, "%s reads no credential field %q; it reads %s", a.Recipe, name, strings.Join(all, ", "))
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// PutAppCredential stores one field of a credential bound to the app,
// sealed. name is "<need>.<field>" as the recipe names them. The value is
// never returned by any route but the agent's.
func (g *Gateway) PutAppCredential(ctx context.Context, keyName, id, name string, value []byte) error {
	return g.putAppCredential(ctx, keyName, id, name, value, false)
}

// SetAppCredential is PutAppCredential for a caller whose work on what
// runs waits for a change (a key, a token, a person acting through the
// console who is not the operator): the value is saved as pending and a
// settings change opened, returned; it goes live with the change. Only an
// app never placed (new, or removed with nothing placed) takes it at
// once: nothing of it runs or deploys. For anyone else (the operator) it
// is PutAppCredential, and the change is nil.
func (g *Gateway) SetAppCredential(ctx context.Context, keyName, id, name string, value []byte) (*model.Change, error) {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return nil, err
	}
	if neverPlaced(a) || !g.callerHeld(ctx) {
		return nil, g.PutAppCredential(ctx, keyName, id, name, value)
	}
	if err := g.putAppCredential(ctx, keyName, id, name, value, true); err != nil {
		return nil, err
	}
	ch, err := g.openToolChange(ctx, model.ChangeKindSettings, a, "Deploy "+a.Name+" again with its secret setting "+settingName(name)+".", model.ChangeRelease{Secret: name})
	if err != nil {
		return nil, err
	}
	return &ch, nil
}

// neverPlaced reports whether nothing of app a was ever placed on the box:
// new, or removed with nothing placed.
func neverPlaced(a App) bool {
	return a.State == "new" || (a.State == "removed" && !a.Placed)
}

// appDeployed reports whether app a is deployed: a deploy of it runs (or
// is stopped and starts again from it).
func appDeployed(a App) bool {
	return slices.Contains([]string{"running", "needs-setup", "sleeping", "starting", "stopped"}, a.State)
}

// pendingCredentialPrefix starts a credential saved as pending: no deploy
// reads it (they read store.AppCredentialPrefix only) until its change goes
// live and promotePendingCredential makes it the live value.
const pendingCredentialPrefix = "pending:"

// putAppCredential is PutAppCredential, saving the value as pending when
// pending is true.
func (g *Gateway) putAppCredential(ctx context.Context, keyName, id, name string, value []byte, pending bool) error {
	if g.secrets == nil {
		return refuse(http.StatusServiceUnavailable, "this gateway has no secret store")
	}
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return err
	}
	if err := g.checkCredentialName(a, name); err != nil {
		return err
	}
	if err := g.refuseWired(a, name); err != nil {
		return err
	}
	if len(value) == 0 || len(value) > maxAppValue {
		return refuse(http.StatusBadRequest, "a credential value must be 1 to %d bytes", maxAppValue)
	}
	names, err := g.store.SecretNames(store.AppSecretScope(id))
	if err != nil {
		return err
	}
	if len(names) >= maxAppValues && !contains(names, store.AppCredentialPrefix+name) {
		return refuse(http.StatusBadRequest, "an app may hold at most %d values", maxAppValues)
	}
	slot := store.AppCredentialPrefix + name
	if pending {
		slot = pendingCredentialPrefix + name
	}
	if err := g.secrets.Put(ctx, store.AppSecretScope(id), slot, value); err != nil {
		return fmt.Errorf("the credential could not be stored")
	}
	g.audit(ctx, keyName, "apps.credential.put", fmt.Sprintf(`{"app":%q,"name":%q,"pending":%t}`, id, name, pending), StatusOK, "")
	return nil
}

// promotePendingCredential makes the pending value of credential name the
// live one: its change went live. Safe to repeat: with no pending value
// (promoted already) it does nothing.
func (g *Gateway) promotePendingCredential(ctx context.Context, id, name string) error {
	if g.secrets == nil {
		return errors.New("this gateway has no secret store")
	}
	scope := store.AppSecretScope(id)
	v, err := g.secrets.Get(ctx, scope, pendingCredentialPrefix+name)
	if errors.Is(err, ErrSecretNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := g.secrets.Put(ctx, scope, store.AppCredentialPrefix+name, v); err != nil {
		return err
	}
	return g.store.DeleteSecret(scope, pendingCredentialPrefix+name)
}

// DeleteAppCredential removes one credential field of the app.
func (g *Gateway) DeleteAppCredential(ctx context.Context, keyName, id, name string) error {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return err
	}
	if err := g.checkCredentialName(a, name); err != nil {
		return err
	}
	if err := g.store.DeleteSecret(store.AppSecretScope(id), store.AppCredentialPrefix+name); err != nil {
		return fmt.Errorf("the credential could not be deleted")
	}
	g.audit(ctx, keyName, "apps.credential.delete", fmt.Sprintf(`{"app":%q,"name":%q}`, id, name), StatusOK, "")
	return nil
}

// missingCredentials lists the required credential fields the app has no
// value for, as "<need>.<field>".
func (g *Gateway) missingCredentials(a App) ([]string, error) {
	if a.Template != "" {
		return nil, refuse(http.StatusBadRequest, "%s is a template install; the console runs it", a.Name)
	}
	r, err := g.appRecipe(a)
	if err != nil {
		return nil, err
	}
	var out []string
	wired := wiredNames(a)
	for need, fields := range r.RequiredCredentialFields() {
		for _, f := range fields {
			if !contains(a.Credentials, need+"."+f) && !contains(wired, need+"."+f) {
				out = append(out, need+"."+f)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// AppSecretsFor opens every value kept for the app, for the agent. Every
// read is audited with the names it returned, never the values.
func (g *Gateway) AppSecretsFor(ctx context.Context, keyName, id string) (AppSecrets, error) {
	if g.secrets == nil {
		return AppSecrets{}, refuse(http.StatusServiceUnavailable, "this gateway has no secret store")
	}
	if !appIDRe.MatchString(id) {
		return AppSecrets{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	a, hashKey, err := g.store.GetApp(id)
	if errors.Is(err, store.ErrNotFound) {
		return AppSecrets{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	if err != nil {
		return AppSecrets{}, err
	}
	names, err := g.store.SecretNames(store.AppSecretScope(id))
	if err != nil {
		return AppSecrets{}, err
	}
	out := AppSecrets{HashKey: hashKey, Creds: map[string]map[string]string{}, Generated: map[string]string{}, Outputs: map[string]string{}}
	for _, n := range names {
		v, err := g.secrets.Get(ctx, store.AppSecretScope(id), n)
		if err != nil {
			g.audit(ctx, keyName, "apps.secrets.get", fmt.Sprintf(`{"app":%q}`, id), StatusHandlerError, "a value could not be opened")
			return AppSecrets{}, fmt.Errorf("a value of app %s could not be opened with this gateway's master key", id)
		}
		if rest, ok := strings.CutPrefix(n, store.AppCredentialPrefix); ok {
			need, field, _ := strings.Cut(rest, ".")
			if out.Creds[need] == nil {
				out.Creds[need] = map[string]string{}
			}
			out.Creds[need][field] = string(v)
		} else if rest, ok := strings.CutPrefix(n, store.AppGeneratedPrefix); ok {
			out.Generated[rest] = string(v)
		} else if rest, ok := strings.CutPrefix(n, store.AppOutputPrefix); ok {
			out.Outputs[rest] = string(v)
		}
	}
	// Values taken from other apps of the stack: opened here, for the
	// agent only, and they win over anything kept under the same name.
	if err := g.resolveWires(ctx, a, out.Creds); err != nil {
		g.audit(ctx, keyName, "apps.secrets.get", fmt.Sprintf(`{"app":%q}`, id), StatusRefused, sentenceOf(err))
		return AppSecrets{}, err
	}
	for _, w := range wiredNames(a) {
		names = append(names, "wire."+w)
	}
	// The app's sign-in client while personal sign-in is on: for the
	// app's Secret, through the agent only.
	login, err := g.appSigninLogin(a)
	if err != nil {
		g.audit(ctx, keyName, "apps.secrets.get", fmt.Sprintf(`{"app":%q}`, id), StatusHandlerError, sentenceOf(err))
		return AppSecrets{}, err
	}
	if login != nil {
		out.Login = login
		names = append(names, "login.client")
	}
	g.audit(ctx, keyName, "apps.secrets.get", fmt.Sprintf(`{"app":%q,"names":%q}`, id, strings.Join(names, ",")), StatusOK, "")
	return out, nil
}

// PutAppGenerated keeps a value the agent generated for the app (a
// recipe's secrets: a database password, a session key), so an upgrade or
// a reinstall over kept data uses the same one. name is "<app>.<secret>":
// the app or dependency it belongs to, and the recipe's secret name.
func (g *Gateway) PutAppGenerated(ctx context.Context, keyName, id, name string, value []byte) error {
	if g.secrets == nil {
		return refuse(http.StatusServiceUnavailable, "this gateway has no secret store")
	}
	if _, err := g.GetApp(ctx, id); err != nil {
		return err
	}
	if !appGeneratedRe.MatchString(name) {
		return refuse(http.StatusBadRequest, "a generated value's name must look like <app>.<secret>")
	}
	if len(value) == 0 || len(value) > maxAppValue {
		return refuse(http.StatusBadRequest, "a generated value must be 1 to %d bytes", maxAppValue)
	}
	names, err := g.store.SecretNames(store.AppSecretScope(id))
	if err != nil {
		return err
	}
	if len(names) >= maxAppValues && !contains(names, store.AppGeneratedPrefix+name) {
		return refuse(http.StatusBadRequest, "an app may hold at most %d values", maxAppValues)
	}
	if err := g.secrets.Put(ctx, store.AppSecretScope(id), store.AppGeneratedPrefix+name, value); err != nil {
		return fmt.Errorf("the value could not be stored")
	}
	g.audit(ctx, keyName, "apps.generated.put", fmt.Sprintf(`{"app":%q,"name":%q}`, id, name), StatusOK, "")
	return nil
}

// ReportApp records what the agent says about an app. A removed app loses
// its credential values (the console pushes them again on a new install);
// a purged one loses the generated values too, since its data is gone.
func (g *Gateway) ReportApp(ctx context.Context, keyName, id string, st AppStatus) (App, error) {
	if !appStates[st.State] {
		return App{}, refuse(http.StatusBadRequest, "state must be installing, running, needs-setup, failed, removing or removed")
	}
	if st.RecipeSHA256 != "" && !sha256Re.MatchString(st.RecipeSHA256) {
		return App{}, refuse(http.StatusBadRequest, "recipe_sha256 must be 64 lower-case hex characters")
	}
	if len(st.Hosts) > maxAppHosts {
		return App{}, refuse(http.StatusBadRequest, "at most %d hosts", maxAppHosts)
	}
	for _, h := range st.Hosts {
		if !hostRe.MatchString(h) || len(h) > 253 {
			return App{}, refuse(http.StatusBadRequest, "%q is not a host name", h)
		}
	}
	if !appIDRe.MatchString(id) {
		return App{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	now := g.now().UTC()
	var upgrade string // "moved" or "failed": what the report did to an open upgrade
	var from AppRevision
	var hadAsleep, wasRemoved bool
	a, err := g.store.UpdateApp(id, func(a *App) error {
		var err error
		from = AppRevision{Version: a.RecipeVersion, Revision: a.RecipeRevision, SHA256: a.RecipeSHA256}
		wasRemoved = a.State == "removed"
		if upgrade, err = applyUpgradeReport(a, st); err != nil {
			return err
		}
		a.State = st.State
		a.Message = capText(st.Message, maxAppMessage)
		// The agent's run owns the app's workloads now: whatever it
		// does starts or removes them, so the sleep record goes, and a
		// start counts as a visit (sleep.go).
		// A stopped app's stop record goes the same way: only a remove
		// is queued for a stopped app (queueRecipe), and it ends it.
		hadAsleep = a.Asleep != nil || a.Stopped != nil
		a.Asleep, a.Stopped = nil, nil
		if st.State == "running" {
			a.LastRequest = now
		}
		if st.Hosts != nil || st.State == "removed" {
			a.Hosts = append([]string{}, st.Hosts...)
		}
		switch {
		case st.State == "removed":
			a.Placed, a.DataKept = false, st.DataKept && !st.Purged
		case st.Placed || st.State == "running" || st.State == "needs-setup":
			a.Placed, a.DataKept = true, false
		}
		a.UpdatedAt = now
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return App{}, refuse(http.StatusNotFound, "there is no app %s", id)
	}
	if err != nil {
		return App{}, err
	}
	g.auditUpgradeEnd(ctx, keyName, a, from, upgrade, st.Message)
	if hadAsleep || st.State == "running" || st.State == "removed" {
		g.kickSleeper() // the waker lets go of its addresses
	}
	if st.State != "needs-setup" {
		g.EndSetupSessions(ctx, id, "the app is "+st.State)
	}
	if st.State == "removed" && !wasRemoved {
		// None of its waiting changes can go live now.
		g.appRemovedChanges(ctx, id, now)
	}
	if st.State == "removed" {
		// Nobody stays signed in to an app that is gone.
		g.endAppDoorSessions(ctx, id)
		prefix := store.AppCredentialPrefix
		if st.Purged {
			prefix = ""
		}
		if err := g.store.DeleteSecretsWithPrefix(store.AppSecretScope(id), prefix); err != nil {
			return a, fmt.Errorf("the app's values could not be dropped: %w", err)
		}
		a.Credentials = []string{}
		if st.Purged {
			// The app's data is gone, and with it the account its outputs
			// were for.
			if err := g.store.DeleteSecretsWithPrefix(AppToolBundle(a.Name), ""); err != nil {
				return a, fmt.Errorf("the app's tool values could not be dropped: %w", err)
			}
			a.Outputs, a.Login = nil, ""
			// Its images go too, once it is gone (imagegc.go).
			g.purgeAppImages(ctx, id)
		}
	}
	g.audit(ctx, keyName, "apps.status", fmt.Sprintf(`{"app":%q,"state":%q,"purged":%t}`, id, st.State, st.Purged), StatusOK, "")
	g.signinReported(ctx, id, st.State)
	if st.State == "removed" {
		g.kickDoor() // the app's sign-in client goes with it
	}
	return a, nil
}

// BootstrapAgentKey makes sure the agent key with this hash exists. A new
// hash replaces the agent key: every other active key with the agent grant
// is revoked. The hash comes from HATCHYARD_AGENT_KEY_SHA256, which only
// the installer on the box sets; no route can make an agent key.
//
// An error here must never stop the gateway: the caller logs it and serves
// without an agent key, and hatchyard up on the box makes a new one.
func (g *Gateway) BootstrapAgentKey(ctx context.Context, hash string) error {
	if k, err := g.store.KeyByHash(hash); err == nil {
		if !k.Revoked && IsAgent(k) {
			return nil
		}
		return errors.New("the agent key named by HATCHYARD_AGENT_KEY_SHA256 was revoked or is not the agent's, so the gateway runs without an agent key; run hatchyard up --rotate-agent-key on the box to make a new one")
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err := g.RevokeAgentKeys(ctx); err != nil {
		return err
	}
	keys, err := g.store.ListKeys()
	if err != nil {
		return err
	}
	// The name is kept for the agent; a key that took it before it was
	// kept gives it up.
	for _, k := range keys {
		if !k.Revoked && k.Name == AgentKeyName {
			if err := g.store.RevokeKey(k.Name); err != nil {
				return err
			}
			g.audit(ctx, "", "keys.revoke", fmt.Sprintf(`{"name":%q,"reason":"the name is kept for the agent key"}`, k.Name), StatusOK, "")
		}
	}
	if _, err := g.store.InsertKey(AgentKeyName, hash, []string{AgentGrant}); err != nil {
		return fmt.Errorf("the agent key could not be stored, so the gateway runs without one: %w", err)
	}
	return nil
}

// RevokeAgentKeys revokes every active key with the agent grant: the
// gateway was started without an agent key hash, so no agent key may work.
func (g *Gateway) RevokeAgentKeys(ctx context.Context) error {
	keys, err := g.store.ListKeys()
	if err != nil {
		return err
	}
	for _, k := range keys {
		if !k.Revoked && IsAgent(k) {
			if err := g.store.RevokeKey(k.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// AgentKeyLive reports whether the key with this hash is the gateway's
// active agent key. hatchyard up asks it to know whether to make a new one.
func (g *Gateway) AgentKeyLive(hash string) bool {
	k, err := g.store.KeyByHash(hash)
	return err == nil && !k.Revoked && IsAgent(k)
}

func (g *Gateway) apiAgentKeyStatus(w http.ResponseWriter, r *http.Request) {
	hash := r.URL.Query().Get("sha256")
	if len(hash) != 64 {
		writeError(w, http.StatusBadRequest, "sha256 must be the key's SHA-256 as 64 hex characters")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"active": g.AgentKeyLive(hash)})
}

// queueRecipe validates a {kind: recipe} request and fills in what comes
// from the app record. to is the newer revision of an upgrade (UpgradeApp),
// nil for a deploy of the app as it is. Holds ctlMu.
func (g *Gateway) queueRecipe(keyName string, in InstallInput, to *AppRevision, r *InstallRequest) error {
	if in.Bundle != "" {
		return refuse(http.StatusBadRequest, "a recipe request names an app, not a building block")
	}
	if len(in.Set) > 0 {
		return refuse(http.StatusBadRequest, "a recipe request takes no set values; the app record holds its settings")
	}
	a, err := g.GetApp(context.Background(), in.App)
	if err != nil {
		return err
	}
	if a.Template != "" {
		return refuse(http.StatusBadRequest, "%s is a template install, which is run with kind template (templates.install installs one, apps.remove removes it)", a.Name)
	}
	if in.Action == "publish" {
		r, err := g.appRecipe(a)
		if err != nil {
			return err
		}
		if r.Bootstrap == nil || !r.Bootstrap.Manual {
			return refuse(http.StatusBadRequest, "%s sets itself up; only an app whose setup is done by hand is published this way", a.Recipe)
		}
		if a.State != "needs-setup" {
			return refuse(http.StatusConflict, "app %s is %s; only an app waiting for its setup can be published", a.Name, a.State)
		}
	}
	if in.Action == RoutesAction {
		if err := routable(a); err != nil {
			return err
		}
		r.Kind, r.App, r.Recipe = "recipe", a.ID, a.Recipe+"@"+a.RecipeVersion
		return nil
	}
	if in.Action != "remove" {
		if a.State == "removing" {
			return refuse(http.StatusConflict, "app %s is being removed", a.Name)
		}
		if a.State == "stopped" {
			// A deploy sets the workloads' replicas and waits for them
			// to be ready: it would start the app behind the stop. A
			// deploy of the app as it is (its domains changed) waits for
			// the start instead, which queues it (appctl.go).
			if in.Action == "upgrade" && to == nil && g.markDeployPending(a.ID, keyName) {
				return refuseFor(ReasonAppStopped, http.StatusConflict, "%s is stopped. The change is saved and is deployed when it is started.", a.Name)
			}
			return refuseFor(ReasonAppStopped, http.StatusConflict, "%s is stopped. Start it first, then try again.", a.Name)
		}
		if in.Action == "add" {
			if err := g.checkReinstallSize(a); err != nil {
				return err
			}
		}
		missing, err := g.missingCredentials(a)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return missingValues(a.Name, missing)
		}
	}
	r.Kind, r.App, r.Recipe = "recipe", a.ID, a.Recipe+"@"+a.RecipeVersion
	return nil
}

// sentenceOf is err's text starting with a capital letter and ending with
// a full stop.
func sentenceOf(err error) string {
	s := strings.TrimSpace(err.Error())
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// RecipeFS is the recipe catalog this gateway reads (for tests).
func (g *Gateway) RecipeFS() fs.FS { return g.recipeFS }

// missingValues refuses a deploy of app that lacks values: a secret
// setting (settings.<name>) is set with apps.set_secret or the secrets of
// apps.install, or in the console; a credential is bound from the team's
// vault in the console.
func missingValues(app string, missing []string) error {
	var settings, creds []string
	for _, m := range missing {
		if strings.HasPrefix(m, recipes.SettingsNeed+".") {
			settings = append(settings, m)
		} else {
			creds = append(creds, m)
		}
	}
	var parts []string
	if len(settings) > 0 {
		parts = append(parts, fmt.Sprintf("its secret setting %s (set it in the console, with apps.set_secret, or in the secrets of apps.install)", strings.Join(settings, ", ")))
	}
	if len(creds) > 0 {
		parts = append(parts, fmt.Sprintf("a value for %s (bind the credential in the console first)", strings.Join(creds, ", ")))
	}
	return refuse(http.StatusBadRequest, "app %s needs %s", app, strings.Join(parts, ", and "))
}
