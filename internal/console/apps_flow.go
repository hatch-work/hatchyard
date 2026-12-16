package console

// The writes of the app pages. Every handler checks everything it can
// first (role, the team owns the app, the form, the credentials picked,
// every value the push needs), and only then writes: to the vault, to the
// stack, then the console's own rows, and releases old bindings last, once
// the stack has the new values.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/vault"
)

// undoTimeout bounds the clean-up after a failed install, on its own
// context, so a request that ran out of time can still be undone.
const undoTimeout = 2 * gatewayTimeout

// choice is one need as posted.
type choice struct {
	need   recipes.Need
	credID string
	ask    bool // ask the owner (RequestBind); not approved yet
	keep   bool // the credential the stack holds values of now
	none   bool // an optional need left empty
}

// readNeeds checks the credential picked for each need: one the member may
// bind, one they may ask for (or whose owner already approved it for ref),
// the one in use now (still of the right type), or none for an optional
// need. It writes nothing.
func (s *Server) readNeeds(r *http.Request, rec *recipes.Recipe, ref string, current map[string]string) ([]choice, string, error) {
	m := member(r)
	ctx := r.Context()
	var out []choice
	for _, n := range rec.Needs {
		v := r.PostForm.Get("cred." + n.As)
		title := s.typeTitle(n.Type)
		switch {
		case v == "":
			if !n.Optional {
				return nil, "Choose which " + title + " this app uses, or add one on the Credentials page first.", nil
			}
			out = append(out, choice{need: n, none: true})
		case current[n.As] != "" && v == current[n.As]:
			f, err := s.vault.FactsOf(ctx, m.TeamID, v)
			if err != nil || f.Type != n.Type || f.Orphaned {
				return nil, "The credential this app uses for " + n.As + " was deleted or is no longer a " + title + ". Pick another.", nil
			}
			out = append(out, choice{need: n, credID: v, keep: true})
		case strings.HasPrefix(v, "ask:"):
			id := strings.TrimPrefix(v, "ask:")
			asks, err := s.vault.Askable(ctx, m, n.Type)
			if err != nil {
				return nil, "", err
			}
			if !slices.ContainsFunc(asks, func(a vault.Askable) bool { return a.ID == id }) {
				return nil, "That " + title + " cannot be asked for. Pick another.", nil
			}
			c := choice{need: n, credID: id, ask: true}
			if ref != "" {
				if b, err := s.vault.BindingOf(ctx, m.TeamID, id, ref); err == nil && b.State == vault.BindingActive {
					c.ask = false // its owner approved it for this app
				}
			}
			out = append(out, c)
		default:
			c, err := s.vault.Get(ctx, m, v)
			if errors.Is(err, vault.ErrNotFound) {
				return nil, "That " + title + " is not one you can use. Pick another.", nil
			}
			if err != nil {
				return nil, "", err
			}
			if c.Type != n.Type || c.Orphaned() || !s.vault.Can(m, vault.ActionBind, c) {
				return nil, "That " + title + " is not one you can use for this app. Pick another.", nil
			}
			out = append(out, choice{need: n, credID: c.ID})
		}
	}
	return out, "", nil
}

// --- the push ---

type pushItem struct{ name, value string }

// pushPlan is every value the stack gets and every name it drops, worked
// out before anything is sent.
type pushPlan struct {
	puts []pushItem
	dels []string
}

func (p *pushPlan) wipe() {
	for i := range p.puts {
		p.puts[i].value = ""
	}
}

// errUnusable is a picked credential the vault will not resolve: its owner
// left, their access ended, it was deleted, or it changed type.
type errUnusable struct{ need string }

func (e errUnusable) Error() string { return "the credential for " + e.need + " cannot be used" }

// planPush resolves the credentials chosen per need (each must be actively
// bound to ref) and the secret settings given, into the values to PUT. It
// returns the required needs (and secret settings) that would have
// nothing. It writes nothing.
func (s *Server) planPush(ctx context.Context, teamID int64, ref string, rec *recipes.Recipe, a gateway.App, chosen, settings map[string]string) (pushPlan, []string, error) {
	rec = unwired(rec, a)
	var plan pushPlan
	var missing []string
	fields := rec.CredentialFields()
	drop := func(need string) {
		for _, f := range fields[need] {
			if hasName(a.Credentials, need+"."+f) {
				plan.dels = append(plan.dels, need+"."+f)
			}
		}
	}
	for _, n := range rec.Needs {
		id, ok := chosen[n.As]
		if ok {
			b, err := s.vault.BindingOf(ctx, teamID, id, ref)
			ok = err == nil && b.State == vault.BindingActive
		}
		if !ok {
			if n.Optional {
				drop(n.As)
			} else {
				missing = append(missing, n.As)
			}
			continue
		}
		f, err := s.vault.FactsOf(ctx, teamID, id)
		if err != nil || f.Type != n.Type {
			plan.wipe()
			return pushPlan{}, nil, errUnusable{n.As}
		}
		vals, err := s.vault.Resolve(ctx, teamID, ref, vault.Ref{CredentialID: id})
		if errors.Is(err, vault.ErrUnusable) || errors.Is(err, vault.ErrNotFound) {
			plan.wipe()
			return pushPlan{}, nil, errUnusable{n.As}
		}
		if err != nil {
			plan.wipe()
			return pushPlan{}, nil, err
		}
		for _, fl := range fields[n.As] {
			name := n.As + "." + fl
			if v := vals[fl]; v != "" {
				plan.puts = append(plan.puts, pushItem{name, v})
			} else if hasName(a.Credentials, name) {
				plan.dels = append(plan.dels, name)
			}
		}
		clear(vals)
	}
	for _, k := range rec.SecretSettings() {
		name := recipes.SettingsNeed + "." + k
		if v, ok := settings[k]; ok {
			plan.puts = append(plan.puts, pushItem{name, v})
		} else if !hasName(a.Credentials, name) {
			missing = append(missing, "the setting "+k)
		}
	}
	return plan, missing, nil
}

// unwired is rec as the console sees it for app a: without the needs and
// secret settings a's wires fill (values a takes from another app of its
// stack, which the gateway opens for the agent only). The console never
// asks for, binds, sends or deletes those. rec itself is not changed.
func unwired(rec *recipes.Recipe, a gateway.App) *recipes.Recipe {
	if rec == nil || len(a.Wires) == 0 {
		return rec
	}
	var to []string
	for _, w := range a.Wires {
		to = append(to, w.To)
	}
	out := *rec
	out.Needs = nil
	for _, n := range rec.Needs {
		if !recipes.WiredNeed(to, n.As) {
			out.Needs = append(out.Needs, n)
		}
	}
	wiredSecret := func(k string) bool {
		return rec.Config[k].Secret && slices.Contains(to, recipes.SettingsNeed+"."+k)
	}
	out.Config = map[string]recipes.ConfigItem{}
	for k, it := range rec.Config {
		if !wiredSecret(k) {
			out.Config[k] = it
		}
	}
	out.ConfigOrder = slices.DeleteFunc(slices.Clone(rec.ConfigOrder), wiredSecret)
	return &out
}

// execPush sends a plan to the stack. It returns the names the stack took
// before an error, and wipes the values either way.
func execPush(ctx context.Context, c *client.Client, appID string, plan *pushPlan) ([]string, error) {
	defer plan.wipe()
	var done []string
	for _, p := range plan.puts {
		if err := c.PutAppCredential(ctx, appID, p.name, []byte(p.value)); err != nil {
			return done, err
		}
		done = append(done, p.name)
	}
	for _, name := range plan.dels {
		if err := c.DeleteAppCredential(ctx, appID, name); err != nil && client.StatusCode(err) != http.StatusNotFound {
			return done, err
		}
		done = append(done, name)
	}
	return done, nil
}

// appInput is a recipe request for the gateway's queue.
func appInput(action, appID string, purge bool, email string) gateway.InstallInput {
	return gateway.InstallInput{Kind: "recipe", Action: action, App: appID, Purge: purge, RequestedBy: "console:" + normalizeEmail(email)}
}

// appGatewayProblem is the sentence for a gateway that refused an app call.
func (s *Server) appGatewayProblem(r *http.Request, in *Install, err error) (int, string) {
	if msg, ok := s.hostedKeyProblem(r, in, err); ok {
		return http.StatusBadGateway, msg
	}
	if status, msg, ok := s.roomProblem(r, in, err, "this app", nil); ok {
		return status, msg
	}
	if status, msg, ok := appStoppedProblem(err, ""); ok {
		return status, msg
	}
	// Every caller answers with what this returns and logs nothing, so the
	// failure is logged here, once: a refusal (4xx) is the workspace saying
	// no to what was asked, at Info; no answer or a 5xx is a Warn.
	level := slog.LevelWarn
	if st := client.StatusCode(err); st >= 400 && st < 500 {
		level = slog.LevelInfo
	}
	s.logFrom(r.Context()).Log(r.Context(), level, "a workspace refused or did not answer an action", "install_id", in.ID, "gateway_status", client.StatusCode(err), "err", errText(err))
	switch client.StatusCode(err) {
	case http.StatusConflict:
		return http.StatusConflict, "The gateway refused: " + shorten(strings.TrimPrefix(err.Error(), client.ErrConflict.Error()+": "))
	case http.StatusBadRequest:
		return http.StatusBadRequest, "The gateway refused: " + shorten(err.Error())
	}
	return http.StatusBadGateway, gatewayReadProblem(err)
}

// pushProblem is the sentence for a plan that could not be made.
func (s *Server) pushProblem(r *http.Request, in *Install, err error, missing []string) (int, string) {
	var unusable errUnusable
	switch {
	case errors.As(err, &unusable):
		return http.StatusConflict, "The credential for " + unusable.need + " cannot be used any more. Pick another under Update credentials."
	case err != nil:
		return s.appGatewayProblem(r, in, err)
	}
	return http.StatusConflict, "This app has nothing usable for " + strings.Join(missing, ", ") + ". Pick it under Update credentials, or wait for its owner to approve."
}

// --- installing ---

func (s *Server) appCreate(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canDeploy(r) {
		s.deployRefused(w)
		return
	}
	st := stateOf(r)
	rec, ok := s.marketRecipe(r.PostForm.Get("recipe"))
	if !ok {
		s.message(w, http.StatusBadRequest, "App not in the marketplace", "There is no app by that name in the marketplace. Nothing was installed.")
		return
	}
	again := func(status int, msg string) { s.renderAppNew(w, r, in, rec, status, msg, r.PostForm) }
	// Check everything first.
	name := strings.TrimSpace(r.PostForm.Get("name"))
	if err := gateway.CheckAppName(name); err != nil {
		again(http.StatusBadRequest, sentence(err.Error())+" Nothing was installed.")
		return
	}
	// A team whose plan does not show sizes has no size picker, and every
	// install of its asks for small, whatever was posted.
	size := r.PostForm.Get("size")
	if !s.teamSeesSizes(r) {
		size = standardSize
	}
	cfg, settings, bad := readSettings(rec, r.PostForm, true)
	if bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was installed.")
		return
	}
	if err := recipes.CheckInputs(rec, size, cfg); err != nil {
		again(http.StatusBadRequest, sentence(err.Error())+" Nothing was installed.")
		return
	}
	picks, bad, err := s.readNeeds(r, rec, "", nil)
	if err != nil {
		panic(err)
	}
	if bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was installed.")
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()

	// Then write: the app record on the stack, the team's record, the
	// bindings, the values, the console's rows (recordApp), the queue.
	rc, status, msg := s.recordApp(ctx, r, in, c, appOrder{rec: rec, name: name, size: size, cfg: cfg, settings: settings, picks: picks})
	if status != 0 {
		again(status, msg)
		return
	}
	a := rc.app
	if len(rc.missing) == 0 {
		if _, err := c.QueueInstall(ctx, appInput("add", a.ID, false, st.account.Email)); err != nil {
			// The app and its values are on the stack; only the request is
			// missing. Keep them and say so.
			_, msg := s.appGatewayProblem(r, in, err)
			s.renderApp(w, r, in, c, a, http.StatusBadGateway, "The app is recorded and its credentials are in the workspace, but the install was not queued. "+msg+" Use Install again below.", "")
			return
		}
		s.audit(st.account.ID, "app_request_queued", "stack "+in.InstallID+" app "+a.ID+" add")
	}
	http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID, http.StatusSeeOther)
}

// appOrder is one app to install, checked: what the app order page posts.
// Template app stacks make one per app (templates_stack.go).
type appOrder struct {
	rec  *recipes.Recipe
	name string
	size string
	cfg  map[string]string
	// settings are the secret settings; recordApp wipes them.
	settings map[string]string
	picks    []choice
	// wires are the values the app takes from apps of its stack recorded
	// before it (by id); the gateway checks them and opens them for the
	// agent only.
	wires []gateway.AppWire
	// prefixes are the host prefixes a template plan showed for the app;
	// the gateway takes them when they are still free.
	prefixes map[string]string
}

// recorded is an app recordApp wrote: the stack's answer (its tokens
// already sealed away and cleared), the credentials bound to it, and the
// required needs still waiting for an owner's approval.
type recorded struct {
	app     gateway.App
	bound   []string
	missing []string
}

// recordApp writes one checked app order, the way the app order page
// does: the app's domain under the stack's base domain (when the team
// proved it owns it, within the limits on new domains), the app record on
// the stack, the team's record with the sealed reveal and setup tokens,
// the credential bindings (or requests to their owners), the values, and
// the console's rows. It queues nothing. On a failure it takes back what it
// wrote (undoCreate) and returns a status and the whole sentence for the
// person, which says what is left.
func (s *Server) recordApp(ctx context.Context, r *http.Request, in *Install, c *client.Client, o appOrder) (recorded, int, string) {
	st := stateOf(r)
	m := member(r)
	defer clear(o.settings)
	// The name under the stack's base domain: only one the team proved it
	// owns, and within the stack's limits on new domains.
	extra, bad := baseDomainHosts(in, o.rec, o.name)
	if bad != "" {
		return recorded{}, http.StatusBadRequest, bad + " Nothing was installed."
	}
	for _, h := range extra {
		if ok, err := s.store.DomainVerified(m.TeamID, h); err != nil {
			panic(err)
		} else if !ok {
			return recorded{}, http.StatusConflict, "Your team has not proved it owns " + in.BaseDomain + ". Check its records in the workspace settings, or clear the base domain. Nothing was installed."
		}
		if msg := s.domainLimit(in, h, true); msg != "" {
			return recorded{}, http.StatusTooManyRequests, "The app would also answer at " + h + ", but: " + msg + " Or clear the workspace's base domain for now."
		}
	}
	a, err := c.CreateApp(ctx, gateway.AppInput{Name: o.name, Recipe: o.rec.Name, Size: o.size, Config: o.cfg, CreatedBy: "console:" + normalizeEmail(st.account.Email),
		ExtraHosts: extra, Prefixes: o.prefixes, Wires: o.wires})
	if err != nil {
		status, msg, ok := s.roomProblem(r, in, err, o.name, []string{o.name + " (" + o.rec.Name + ")"})
		if !ok {
			status, msg = s.appGatewayProblem(r, in, err)
		}
		return recorded{}, status, msg + " Nothing was installed."
	}
	for _, h := range extra {
		if err := s.store.RecordDomainChange(in.InstallID, h, "add", s.now()); err != nil {
			panic(err)
		}
	}
	if !isInstallID(a.ID) {
		return recorded{}, http.StatusBadGateway, "The gateway recorded the app but answered in a way this console does not understand. Look at the workspace's apps."
	}
	ref := appRef(in.InstallID, a.ID)
	var bound []string
	fail := func(status int, msg string) (recorded, int, string) {
		return recorded{}, status, msg + " " + s.undoCreate(r, in, c, a, bound)
	}
	fp, ok := s.keyFingerprint(in)
	if !ok {
		return fail(http.StatusInternalServerError, s.keyUnreadableText(r, in))
	}
	err = s.store.InsertStackApp(stackApp{TeamID: m.TeamID, StackID: in.InstallID, AppID: a.ID, URL: in.URL, KeySHA256: fp,
		AppName: a.Name, Recipe: o.rec.Name, CreatedBy: m.AccountID, CreatedAt: s.now()})
	if err == nil && a.RevealToken != "" {
		var sealed []byte
		if sealed, err = s.sealer.raw().Seal([]byte(a.RevealToken), revealAAD(in.InstallID, a.ID)); err == nil {
			err = s.store.SetRevealToken(m.TeamID, in.InstallID, a.ID, sealed)
		}
	}
	if err == nil && a.SetupToken != "" {
		var sealed []byte
		if sealed, err = s.sealer.raw().Seal([]byte(a.SetupToken), setupAAD(in.InstallID, a.ID)); err == nil {
			err = s.store.SetSetupToken(m.TeamID, in.InstallID, a.ID, sealed)
		}
	}
	a.RevealToken, a.SetupToken = "", ""
	if errors.Is(err, errAppTaken) {
		// The id is one the team already has a record of: this console
		// touches neither that record nor the app behind it.
		s.audit(m.AccountID, "app_create_id_reused", "stack "+in.InstallID+" app "+a.ID)
		return recorded{}, http.StatusConflict, "The workspace answered with an app id this console already has for another app, so nothing more was done. Check the workspace's apps."
	}
	if err != nil {
		panic(err)
	}
	chosen := map[string]string{}
	asked := map[string]bool{}
	for _, p := range o.picks {
		switch {
		case p.none:
			continue
		case p.ask:
			err = s.vault.RequestBind(r.Context(), m, p.credID, ref)
			asked[p.need.As] = true
		default:
			err = s.vault.Bind(r.Context(), m, p.credID, ref)
			chosen[p.need.As] = p.credID
		}
		if err != nil {
			return fail(http.StatusForbidden, "A credential you picked cannot be used for this app.")
		}
		bound = append(bound, p.credID)
	}
	plan, missing, err := s.planPush(ctx, m.TeamID, ref, o.rec, a, chosen, o.settings)
	clear(o.settings)
	if err == nil {
		for _, n := range missing {
			if !asked[n] {
				err = errors.New("missing")
			}
		}
	}
	if err != nil {
		status, msg := s.pushProblem(r, in, err, missing)
		return fail(status, msg)
	}
	if _, err := execPush(ctx, c, a.ID, &plan); err != nil {
		status, msg := s.appGatewayProblem(r, in, err)
		return fail(status, msg)
	}
	if err := s.store.SetAppCreds(m.TeamID, in.InstallID, a.ID, credRows(chosen, m.AccountID, s.now())); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "app_created", "stack "+in.InstallID+" app "+a.ID+" recipe "+o.rec.Name)
	// Only now that the app is made: each owner asked gets an approval in
	// the queue (needs_binds.go).
	for _, p := range o.picks {
		if p.ask {
			s.needBindRequested(r.Context(), m, p.credID, ref, a.Name)
		}
	}
	return recorded{app: a, bound: bound, missing: missing}, 0, ""
}

func credRows(chosen map[string]string, by int64, at time.Time) []appCred {
	var out []appCred
	for need, id := range chosen {
		out = append(out, appCred{Need: need, CredentialID: id, CreatedBy: by, CreatedAt: at})
	}
	return out
}

// undoCreate takes back a failed install on a context of its own, so a
// request that ran out of time is still cleaned up. It says what is left.
func (s *Server) undoCreate(r *http.Request, in *Install, c *client.Client, a gateway.App, bound []string) string {
	// Taking back an app that never went live is the console's own
	// undo, not a change to hold.
	ctx, cancel := context.WithTimeout(s.asConsole(context.WithoutCancel(r.Context()), *in), undoTimeout)
	defer cancel()
	m := member(r)
	ref := appRef(in.InstallID, a.ID)
	for _, id := range bound {
		_ = s.vault.ReleaseApp(ctx, m.TeamID, id, ref)
	}
	_ = s.store.SetAppCreds(m.TeamID, in.InstallID, a.ID, nil)
	if err := c.DeleteApp(ctx, a.ID); err != nil && client.StatusCode(err) != http.StatusNotFound {
		// The team keeps its record, so it can delete the app from its page.
		s.audit(m.AccountID, "app_create_undo_failed", "stack "+in.InstallID+" app "+a.ID)
		return "The app record " + a.Name + " could not be taken back from the workspace, so the name stays taken; any values sent were deleted with it or will be when you delete the record. Open it under the workspace's apps and use Delete the record."
	}
	_ = s.store.DeleteStackApp(m.TeamID, in.InstallID, a.ID)
	s.audit(m.AccountID, "app_create_undone", "stack "+in.InstallID+" app "+a.ID)
	return "Nothing was installed."
}

// --- upgrade, reinstall, remove ---

func (s *Server) appRequest(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadOurApp(w, r, in)
	if !ok {
		return
	}
	action := r.PostForm.Get("action")
	again := func(status int, msg string) { s.renderApp(w, r, in, c, a, status, msg, "") }
	purge := r.PostForm.Get("purge") != ""
	switch action {
	case "publish":
		if a.State != "needs-setup" {
			again(http.StatusConflict, "Only an app that waits for its setup can be published. Nothing was queued.")
			return
		}
		// Publishing puts the app on the internet: if its setup page is
		// still open, the first visitor becomes its admin. So only the one
		// who installed it (and did the setup) or a team admin may.
		st := stateOf(r)
		if sa, err := s.store.StackApp(st.member.TeamID, in.InstallID, a.ID); err != nil || (sa.CreatedBy != st.account.ID && st.member.Role != RoleAdmin) {
			again(http.StatusForbidden, "Only the person who installed this app or a team admin can publish it. Nothing was queued.")
			return
		}
		if purge {
			again(http.StatusBadRequest, "Deleting an app's data only goes with removing it. Nothing was queued.")
			return
		}
	case "add", "upgrade":
		if purge {
			again(http.StatusBadRequest, "Deleting an app's data only goes with removing it. Nothing was queued.")
			return
		}
	case "remove":
		if purge && r.PostForm.Get("confirm") != a.Name {
			again(http.StatusBadRequest, "Nothing was queued. To delete "+a.Name+"'s data too, type its name, "+a.Name+", exactly. The data cannot be brought back.")
			return
		}
	default:
		again(http.StatusBadRequest, "Choose upgrade or remove. Nothing was queued.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()
	if action != "remove" {
		if status, msg := s.pushCurrent(ctx, r, in, c, a); status != 0 {
			again(status, msg)
			return
		}
	}
	s.queueApp(w, r, in, c, a, action, purge, again)
}

// pushCurrent sends the stack fresh values of the credentials the app
// uses, before a deploy. On failure it returns a status and a sentence
// that says what the stack already took; nothing was queued.
func (s *Server) pushCurrent(ctx context.Context, r *http.Request, in *Install, c *client.Client, a gateway.App) (int, string) {
	done, missing, err := s.pushCurrentFor(ctx, stateOf(r).member.TeamID, in, c, a)
	return s.pushCurrentProblem(r, in, a, done, missing, err)
}

// errRecipeGone is pushCurrentFor's answer for an app whose recipe is no
// longer in the catalog.
var errRecipeGone = errors.New("the app's recipe is not in the catalog")

// errPlan is a plan that could not be made: nothing was sent.
type errPlan struct{ err error }

func (e errPlan) Error() string { return e.err.Error() }
func (e errPlan) Unwrap() error { return e.err }

// pushCurrentFor is pushCurrent without the request. It returns the names
// the stack took before an error, and the required needs that have
// nothing (then nothing was sent). It fails when err is set or missing is
// not empty.
func (s *Server) pushCurrentFor(ctx context.Context, teamID int64, in *Install, c *client.Client, a gateway.App) (done, missing []string, err error) {
	rec, ok := s.recipes[a.Recipe]
	if !ok {
		return nil, nil, errRecipeGone
	}
	rows, err := s.store.AppCreds(teamID, in.InstallID, a.ID)
	if err != nil {
		panic(err)
	}
	chosen := map[string]string{}
	for _, cr := range rows {
		chosen[cr.Need] = cr.CredentialID
	}
	plan, missing, err := s.planPush(ctx, teamID, appRef(in.InstallID, a.ID), rec, a, chosen, nil)
	if err != nil || len(missing) > 0 {
		plan.wipe()
		if err != nil {
			err = errPlan{err}
		}
		return nil, missing, err
	}
	done, err = execPush(ctx, c, a.ID, &plan)
	if err != nil {
		return done, nil, err
	}
	return nil, nil, nil
}

// pushCurrentProblem is pushCurrent's status and sentence for what
// pushCurrentFor returned: 0 and "" when it went through.
func (s *Server) pushCurrentProblem(r *http.Request, in *Install, a gateway.App, done, missing []string, err error) (int, string) {
	var plan errPlan
	switch {
	case errors.Is(err, errRecipeGone):
		return http.StatusConflict, shorten(a.Name) + " is no longer in the catalog (recipe " + shorten(a.Recipe) + "). It keeps running; you can remove it or keep it, but it cannot be upgraded or installed again. Nothing was queued."
	case errors.As(err, &plan) || len(missing) > 0:
		status, msg := s.pushProblem(r, in, plan.err, missing)
		return status, msg + " Nothing was sent or queued."
	case err != nil:
		status, msg := s.appGatewayProblem(r, in, err)
		return status, msg + " " + pushedSoFar(done) + "Nothing was queued."
	}
	return 0, ""
}

// pushedSoFar says which values the stack took before an error.
func pushedSoFar(done []string) string {
	if len(done) == 0 {
		return "The workspace got no new values. "
	}
	return "The workspace already took fresh values for " + strings.Join(done, ", ") + ", the same credentials as before. "
}

func (s *Server) queueApp(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, action string, purge bool, again func(int, string)) {
	st := stateOf(r)
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	if _, err := c.QueueInstall(ctx, appInput(action, a.ID, purge, st.account.Email)); err != nil {
		status, msg, ok := appStoppedProblem(err, a.Name)
		if !ok {
			status, msg = s.appGatewayProblem(r, in, err)
		}
		again(status, msg+" Nothing was queued.")
		return
	}
	detail := "stack " + in.InstallID + " app " + a.ID + " " + action
	if purge {
		detail += " purge"
	}
	s.audit(st.account.ID, "app_request_queued", detail)
	if action == "remove" {
		s.releaseBoughtTargets(r.Context(), st.member.TeamID, in.ID, a.ID)
	}
	http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID, http.StatusSeeOther)
}

// --- changing credentials ---

// appCredentials changes the credentials and secret settings an app uses
// (or refreshes them), sends them to the stack and queues a deploy. It is
// all or nothing as far as the console can make it: the old bindings are
// released only after the stack took the new values, and a failure says
// exactly what the stack already has.
func (s *Server) appCredentials(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadOurApp(w, r, in)
	if !ok {
		return
	}
	st := stateOf(r)
	m := member(r)
	again := func(status int, msg string) { s.renderApp(w, r, in, c, a, status, msg, "") }
	rec, ok := s.recipes[a.Recipe]
	if !ok {
		again(http.StatusConflict, "This console does not know the recipe "+shorten(a.Recipe)+", so it cannot change its credentials. Nothing was changed.")
		return
	}
	// What the app takes from another app of its stack is not the
	// person's to change here.
	rec = unwired(rec, a)
	if a.State == "removing" {
		again(http.StatusConflict, "This app is being removed. Nothing was changed.")
		return
	}
	ref := appRef(in.InstallID, a.ID)
	rows, err := s.store.AppCreds(m.TeamID, in.InstallID, a.ID)
	if err != nil {
		panic(err)
	}
	current := map[string]string{}
	for _, cr := range rows {
		current[cr.Need] = cr.CredentialID
	}
	// Check.
	picks, bad, err := s.readNeeds(r, rec, ref, current)
	if err != nil {
		panic(err)
	}
	if bad == "" {
		_, _, bad = readSettings(rec, onlySecrets(r), false)
	}
	if bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was changed.")
		return
	}
	_, settings, _ := readSettings(rec, onlySecrets(r), false)
	defer clear(settings)
	chosen := map[string]string{}
	for k, v := range current {
		chosen[k] = v
	}
	asked := map[string]bool{}
	var toBind []choice
	for _, p := range picks {
		switch {
		case p.none:
			delete(chosen, p.need.As)
		case p.keep:
		case p.ask:
			asked[p.need.As] = true // the stack keeps what it has until the owner approves
		default:
			chosen[p.need.As] = p.credID
			if b, err := s.vault.BindingOf(r.Context(), m.TeamID, p.credID, ref); err != nil || b.State != vault.BindingActive {
				toBind = append(toBind, p)
			}
		}
	}
	// Write: new bindings (taken back on any failure), then the values.
	var newly []string
	rollback := func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), undoTimeout)
		defer cancel()
		for _, id := range newly {
			_ = s.vault.ReleaseApp(ctx, m.TeamID, id, ref)
		}
	}
	for _, p := range toBind {
		if err := s.vault.Bind(r.Context(), m, p.credID, ref); err != nil {
			rollback()
			again(http.StatusForbidden, "A credential you picked cannot be used for this app. Nothing was changed.")
			return
		}
		newly = append(newly, p.credID)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()
	plan, missing, err := s.planPush(ctx, m.TeamID, ref, rec, a, chosen, settings)
	var stillMissing []string
	for _, n := range missing {
		if !asked[n] {
			stillMissing = append(stillMissing, n)
		}
	}
	if err != nil || len(stillMissing) > 0 {
		plan.wipe()
		rollback()
		status, msg := s.pushProblem(r, in, err, stillMissing)
		again(status, msg+" Nothing was changed.")
		return
	}
	if done, err := execPush(ctx, c, a.ID, &plan); err != nil {
		rollback()
		status, msg := s.appGatewayProblem(r, in, err)
		extra := "The workspace got none of the new values."
		if len(done) > 0 {
			extra = "The workspace already took the new values for " + strings.Join(done, ", ") + "; the app uses them the next time it is deployed or restarts. The console still lists the old credentials. Try again to finish."
		}
		again(status, msg+" Nothing was saved in the console. "+extra)
		return
	}
	// The stack has the new values: record them, then let the old go.
	if err := s.store.SetAppCreds(m.TeamID, in.InstallID, a.ID, credRows(chosen, m.AccountID, s.now())); err != nil {
		panic(err)
	}
	for _, old := range current {
		if !slices.Contains(mapValues(chosen), old) {
			if err := s.vault.Release(r.Context(), m, old, ref); err != nil && !errors.Is(err, vault.ErrNotFound) {
				_ = s.vault.ReleaseApp(r.Context(), m.TeamID, old, ref)
			}
		}
	}
	var askNote []string
	for _, p := range picks {
		if p.ask {
			if err := s.vault.RequestBind(r.Context(), m, p.credID, ref); err == nil {
				askNote = append(askNote, p.need.As)
				s.needBindRequested(r.Context(), m, p.credID, ref, a.Name)
			}
		}
	}
	s.audit(st.account.ID, "app_credentials_changed", "stack "+in.InstallID+" app "+a.ID)
	if len(missing) > 0 {
		s.renderApp(w, r, in, c, a, http.StatusOK, "", "Saved. The owner was asked to approve the credential for "+strings.Join(askNote, ", ")+
			"; once they have, use Update credentials again to deploy. Nothing was queued yet.")
		return
	}
	s.queueApp(w, r, in, c, a, installAction(a), false, func(status int, msg string) {
		s.renderApp(w, r, in, c, a, status, "The new credentials are saved and in the workspace, but the redeploy was not queued. "+msg+" Use Upgrade to try again.", "")
	})
}

// onlySecrets is the posted form without its plain settings: the update
// form sends only secret ones.
func onlySecrets(r *http.Request) map[string][]string {
	out := map[string][]string{}
	for k, v := range r.PostForm {
		if strings.HasPrefix(k, "secret.") {
			out[k] = v
		}
	}
	return out
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// appForget deletes the record of an app with nothing on the box, and its
// bindings.
func (s *Server) appForget(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadOurApp(w, r, in)
	if !ok {
		return
	}
	st := stateOf(r)
	// A wait that already ended (live or declined) is settled first, so
	// only a change that still waits refuses. Live, the record is gone
	// already: nothing more to do or ask.
	if s.settleAppForget(r.Context(), st.member.TeamID, in.InstallID, a.ID) {
		http.Redirect(w, r, "/installs/"+in.ID+"/apps", http.StatusSeeOther)
		return
	}
	if n, err := s.store.heldForget(st.member.TeamID, in.InstallID, a.ID); err != nil || n > 0 {
		if err != nil {
			panic(err)
		}
		s.renderApp(w, r, in, c, a, http.StatusConflict, appForgetWaitingRefusal(n), "")
		return
	}
	if r.PostForm.Get("confirm") != a.Name {
		s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Type the app's name, "+a.Name+", exactly to delete its record. Nothing was deleted.", "")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	if err := c.DeleteApp(ctx, a.ID); err != nil && client.StatusCode(err) != http.StatusNotFound {
		status, msg := s.appGatewayProblem(r, in, err)
		s.renderApp(w, r, in, c, a, status, msg+" Nothing was deleted.", "")
		return
	}
	if acting := client.ActingFrom(r.Context()); acting != nil && acting.Held().Waiting() {
		// Held for approval: the console keeps the record until the
		// change is live (the access sweep settles it); the app's page
		// says it waits.
		n := acting.Held().Change
		if err := s.store.setHeldForget(st.member.TeamID, in.InstallID, a.ID, n, forgetByPage); err != nil {
			panic(err)
		}
		s.audit(st.account.ID, "app_forget_held", "stack "+in.InstallID+" app "+a.ID+" change "+strconv.FormatInt(n, 10))
		http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID, http.StatusSeeOther)
		return
	}
	s.forgetRecord(r.Context(), st.member.TeamID, in.InstallID, a.ID)
	s.audit(st.account.ID, "app_forgotten", "stack "+in.InstallID+" app "+a.ID)
	http.Redirect(w, r, "/installs/"+in.ID+"/apps", http.StatusSeeOther)
}

// --- the owner's side: requests and apps using their credentials ---

// waitRow is a request to use, or an app using, one of the member's own
// credentials.
type waitRow struct {
	CredID string
	Label  string
	Asker  string
	App    string
	Stack  string
	Ref    string
	When   string
}

func (s *Server) ownerRows(r *http.Request, bs []vault.Binding) []waitRow {
	m := member(r)
	var out []waitRow
	for _, b := range bs {
		c, err := s.vault.Get(r.Context(), m, b.CredentialID)
		if err != nil {
			continue
		}
		row := waitRow{CredID: c.ID, Label: c.Label, Asker: "a former member", App: "an app", Stack: "a workspace", Ref: b.AppRef, When: day(b.CreatedAt)}
		who := b.RequestedBy
		if acct, err := s.store.AccountByID(who); err == nil {
			row.Asker = acct.Email
		}
		if stack, app, ok := parseAppRef(b.AppRef); ok {
			if sa, err := s.store.StackApp(m.TeamID, stack, app); err == nil {
				row.App = sa.AppName
				// By its domain or name, never by an address that holds the
				// server's IP.
				row.Stack = stackLabel(sa.URL)
				if in, ok := s.teamConnection(m.TeamID, sa); ok {
					row.Stack = in.Name
					if d, ipBased := stackDomainOf(in.URL); !ipBased {
						row.Stack += " (" + d + ")"
					}
				}
			}
		}
		out = append(out, row)
	}
	return out
}

// stackLabel names a stack by its domain, or as "a workspace" when its
// address is made from its IP.
func stackLabel(gwURL string) string {
	if d, ipBased := stackDomainOf(gwURL); !ipBased {
		return d
	}
	return "a workspace"
}

func (s *Server) credentialApprove(w http.ResponseWriter, r *http.Request, c *vault.Credential) {
	m := member(r)
	err := s.vault.ApproveBind(r.Context(), m, c.ID, r.PostForm.Get("app"))
	switch {
	case errors.Is(err, vault.ErrForbidden):
		s.credentialForbidden(w, c)
		return
	case errors.Is(err, vault.ErrNotFound):
		s.message(w, http.StatusNotFound, "Request not found", "Nobody is waiting to use this credential for that app. Go to the Credentials page to see the requests.")
		return
	case err != nil:
		panic(err)
	}
	s.needBindDecided(r.Context(), m.TeamID, c.ID, r.PostForm.Get("app"), needApproved, m.AccountID)
	s.renderCredentials(w, r, http.StatusOK, "Approved. Whoever asked can now finish installing the app with Update credentials on its page.")
}

func (s *Server) credentialDecline(w http.ResponseWriter, r *http.Request, c *vault.Credential) {
	m := member(r)
	err := s.vault.Withdraw(r.Context(), m, c.ID, r.PostForm.Get("app"), vault.BindingRequested)
	switch {
	case errors.Is(err, vault.ErrNotFound), errors.Is(err, vault.ErrForbidden):
		s.message(w, http.StatusNotFound, "Request not found", "Nobody is waiting to use this credential of yours for that app. Go to the Credentials page to see the requests.")
		return
	case err != nil:
		panic(err)
	}
	s.needBindDecided(r.Context(), m.TeamID, c.ID, r.PostForm.Get("app"), needDeclined, m.AccountID)
	s.renderCredentials(w, r, http.StatusOK, "Declined. The app cannot use "+c.Label+".")
}

// credentialRevoke is the owner taking an approval back: the binding goes,
// the stack drops the values, and the app is redeployed without them.
func (s *Server) credentialRevoke(w http.ResponseWriter, r *http.Request, c *vault.Credential) {
	m := member(r)
	ref := r.PostForm.Get("app")
	stackID, appID, refOK := parseAppRef(ref)
	err := s.vault.Withdraw(r.Context(), m, c.ID, ref, vault.BindingActive)
	switch {
	case errors.Is(err, vault.ErrNotFound), errors.Is(err, vault.ErrForbidden):
		s.message(w, http.StatusNotFound, "Not in use", "No app uses this credential of yours through that binding. Go to the Credentials page to see where it is used.")
		return
	case err != nil:
		panic(err)
	}
	notice := "Revoked. No app can get " + c.Label + " through that binding any more."
	if !refOK {
		s.renderCredentials(w, r, http.StatusOK, notice)
		return
	}
	rows, err := s.store.AppCreds(m.TeamID, stackID, appID)
	if err != nil {
		panic(err)
	}
	var needs []string
	var keep []appCred
	for _, cr := range rows {
		if cr.CredentialID == c.ID {
			needs = append(needs, cr.Need)
		} else {
			keep = append(keep, cr)
		}
	}
	if err := s.store.SetAppCreds(m.TeamID, stackID, appID, keep); err != nil {
		panic(err)
	}
	s.audit(m.AccountID, "app_credential_revoked", "stack "+stackID+" app "+appID)
	if len(needs) == 0 {
		s.renderCredentials(w, r, http.StatusOK, notice)
		return
	}
	// Only the connection the app was made through hears about it: the
	// stack id, address and operator key must all match the team's record.
	unreached := notice + " The workspace is setting up, so its copy of the values stays as it was until someone on the team updates the app's credentials again."
	sa, err := s.store.StackApp(m.TeamID, stackID, appID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.logFrom(r.Context()).Error("a revoked credential's app could not be read", "app_id", appID, "err", err)
		}
		s.renderCredentials(w, r, http.StatusOK, unreached)
		return
	}
	in, ok := s.teamConnection(m.TeamID, sa)
	if !ok {
		s.renderCredentials(w, r, http.StatusOK, unreached)
		return
	}
	cl, ok := s.installClient(in)
	if !ok {
		s.renderCredentials(w, r, http.StatusOK, unreached)
		return
	}
	// The owner acts on the stack with a teammate's install of it; the
	// audit names which.
	s.audit(m.AccountID, "app_credential_revoke_sent", "stack "+stackID+" app "+appID+" through install "+in.ID)
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()
	log := s.logFrom(r.Context()).With("install_id", in.ID, "app_id", appID)
	a, err := cl.App(ctx, appID)
	if err != nil {
		log.Warn("a revoked credential's values could not be taken back: the workspace did not show the app", "gateway_status", client.StatusCode(err), "err", errText(err))
		s.renderCredentials(w, r, http.StatusOK, unreached)
		return
	}
	rec, known := s.recipes[a.Recipe]
	if !known {
		log.Warn("a revoked credential's values could not be taken back: the app's recipe is not in this console", "recipe", a.Recipe)
		s.renderCredentials(w, r, http.StatusOK, unreached)
		return
	}
	fields := rec.CredentialFields()
	var failed bool
	// Deleting the values is the owner's change too: each goes as theirs,
	// and may wait for approval as its own change.
	var held []client.Held
	for _, n := range needs {
		for _, f := range fields[n] {
			del := s.actingFor(r, in)
			err := cl.DeleteAppCredential(client.WithActing(ctx, del), appID, n+"."+f)
			if del != nil {
				if h := del.Held(); h.Waiting() {
					held = append(held, h)
				}
			}
			if err != nil && client.StatusCode(err) != http.StatusNotFound {
				log.Warn("a revoked credential's value could not be deleted from the workspace", "field", n+"."+f, "gateway_status", client.StatusCode(err), "err", errText(err))
				failed = true
			}
		}
	}
	if failed {
		s.renderCredentials(w, r, http.StatusOK, notice+" The workspace did not delete every value; someone on the team should update the app's credentials.")
		return
	}
	if len(held) > 0 {
		// Not deleted yet: say it waits, with the first change (and how
		// many more); nothing is redeployed until they go live.
		text := changeCredDeleteWaitsText
		if len(held) > 1 {
			text += " " + andMoreChanges(held[0].Change, len(held)-1)
		}
		setHeldLine(w, s.heldLineFor(in, held[0], text))
		s.renderCredentials(w, r, http.StatusOK, notice)
		return
	}
	notice += " The workspace deleted its copy for " + a.Name + "."
	// Only an app that is on the box is redeployed; a removed or never
	// installed app stays as it is.
	if !a.Placed || a.State == "removed" || a.State == "removing" {
		s.renderCredentials(w, r, http.StatusOK, notice+" "+a.Name+" is not installed now, so nothing was redeployed.")
		return
	}
	// The redeploy is the owner's change to what runs: it goes as theirs
	// (acting.go), and may wait for approval.
	acting := s.actingFor(r, in)
	if _, err := cl.QueueInstall(client.WithActing(ctx, acting), appInput("upgrade", appID, false, stateOf(r).account.Email)); err != nil {
		log.Warn("the redeploy after a revoked credential was not queued", "gateway_status", client.StatusCode(err), "err", errText(err))
		notice += " " + a.Name + " now needs a credential: it keeps the old value only until it restarts, and someone on the team must pick another."
	} else if acting != nil && acting.Held().Waiting() {
		notice += " Redeploying " + a.Name + " without it is a change that waits for approval; until it goes live, " + a.Name + " keeps the old value until it restarts."
	} else {
		notice += " " + a.Name + " is being redeployed without it."
	}
	s.renderCredentials(w, r, http.StatusOK, notice)
}

// settlePageForgets settles each forget that waits for its change and that
// the console settles itself (settlePageForget): every forget from an
// app's page, and a template removal's whose run is no longer stepped.
func (s *Server) settlePageForgets(ctx context.Context) {
	var after int64
	for {
		held, err := s.store.settledForgetsAfter(after, accessSweepBatch)
		if err != nil {
			s.log.ErrorContext(ctx, "the access sweep could not read the app forgets that wait for a change", "err", err)
			return
		}
		for _, h := range held {
			if ctx.Err() != nil {
				return
			}
			s.settlePageForget(ctx, h)
		}
		if len(held) < accessSweepBatch {
			return
		}
		after = held[len(held)-1].Seq
	}
}

// settleAppForget settles app appID's held forget now, when the console
// settles it itself, failing quiet: a change that cannot be read still
// waits. The app's page and its forget call it, so neither says it waits
// for a change already settled.
// forgotten says this call dropped the record (its change went live).
func (s *Server) settleAppForget(ctx context.Context, teamID int64, stackID, appID string) (forgotten bool) {
	h, ok, err := s.store.settledForgetOf(teamID, stackID, appID)
	if err != nil || !ok {
		return false
	}
	return s.settlePageForget(ctx, h)
}

// settlePageForget settles forget h by where its change stands: live
// drops the app's record and its bindings; declined, not live or gone
// keeps the record. Either way the wait ends, once (settleHeldForget).
// forgotten says this call dropped the record.
func (s *Server) settlePageForget(ctx context.Context, h heldForgetRow) (forgotten bool) {
	_, ch, out := s.heldChangeOf(ctx, h.TeamID, h.StackID, h.Change)
	if out == heldWaits {
		return false
	}
	done, err := s.store.settleHeldForget(ctx, h)
	if err != nil {
		s.log.ErrorContext(ctx, "an app forget's change could not be settled", "err", err)
		return false
	}
	if !done {
		return false
	}
	what := "stack " + h.StackID + " app " + h.AppID + " change " + strconv.FormatInt(h.Change, 10)
	if out == heldLive {
		s.forgetRecord(ctx, h.TeamID, h.StackID, h.AppID)
		s.audit(0, "app_forgotten", what)
		return true
	}
	state := "gone"
	if ch.State != "" {
		state = string(ch.State)
	}
	s.audit(0, "app_forget_not_live", what+" "+state)
	return false
}

// appForgetWaitsText says forgetting an app's record waits for its change.
const appForgetWaitsText = "Waiting for approval. The console keeps this app's record until the change that deletes it goes live."

// appForgetWaitingRefusal refuses a second forget of an app whose first
// waits for change n.
func appForgetWaitingRefusal(n int64) string {
	return "Deleting this app's record already waits for change #" + strconv.FormatInt(n, 10) + " to go live, so it can't be asked again. If that change is declined, the record stays. Nothing was deleted."
}
