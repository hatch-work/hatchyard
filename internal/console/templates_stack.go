package console

// App stacks: templates with kind: app-stack (docs/specs/notes/
// stack-bundles.md). A stack is a few ready-made apps, and each is
// installed exactly the way the app order page installs one: the form
// asks for each app's secret settings and credentials; installing checks
// it all and records every app (recordApp: the app record, the sealed
// reveal and setup tokens, the bindings, the values), then the runner
// installs the building blocks the apps need that the workspace lacks
// (runBlock, such as Argo Rollouts for an app that upgrades blue/green),
// then queues each app's install in turn (runApp) and waits for it. No
// namespace, repository, ArgoCD or build: each app gets its own space,
// first-run setup, admin login, address, backups and upgrades from the
// ordinary app path, and has its own page under Apps.
//
// A component's wire: fills values of its app from an app installed
// before it (section 8.1 of the templates spec). The form does not ask
// for them; the console sends the gateway only where each comes from
// (AppInput.Wires), never a value, and the runner queues an app only once
// every app it takes from runs and has the value (wiresReady).
//
// When an app fails, the run stops there and says which app and why; the
// apps before it stay installed (nothing is rolled back). Try again queues
// the failed app again. Removing a stack removes its apps newest first and
// keeps their data until someone deletes it, as removing an app does.
//
// A runApp step's ref is space-separated words: app=<the app's id> from
// the start, then req=<the queued request's id>, and state=<the app's
// state> (running or needs-setup) once it is done.

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// Runner step kinds of an app stack.
const (
	// runApp queues one app's install (kind recipe, action add) and waits
	// for the app to run or wait for its setup.
	runApp = "app"
	// runUnapp queues one app's removal and waits for it.
	runUnapp = "unapp"
	// runForgetApps drops the removed apps' records and credentials.
	runForgetApps = "forget-apps"
)

// stackRef is a stack step's ref, read.
type stackRef struct {
	app, req, state string
	purge           bool
}

func parseStackRef(ref string) stackRef {
	var r stackRef
	for _, w := range strings.Fields(ref) {
		k, v, _ := strings.Cut(w, "=")
		switch k {
		case "app":
			r.app = v
		case "req":
			r.req = v
		case "state":
			r.state = v
		case "purge":
			r.purge = true
		}
	}
	return r
}

func (r stackRef) String() string {
	out := "app=" + r.app
	if r.req != "" {
		out += " req=" + r.req
	}
	if r.state != "" {
		out += " state=" + r.state
	}
	if r.purge {
		out += " purge"
	}
	return out
}

// stackNeed splits a stack need's As, "<component>.<as>".
func stackNeed(as string) (component, need string) {
	component, need, _ = strings.Cut(as, ".")
	return component, need
}

// stackNeeds is every need of every app of the stack as one recipe's
// needs, each As "<component>.<as>", so the app pages' credential pickers
// serve the stack's form: one picker per app and need. A need the stack
// wires from another of its apps is not asked for.
func (s *Server) stackNeeds(t *templates.Template) *recipes.Recipe {
	rec := &recipes.Recipe{Name: t.Name}
	for _, c := range t.Components {
		r, ok := s.recipes[c.Recipe]
		if !ok {
			continue
		}
		for _, n := range r.Needs {
			if recipes.WiredNeed(slices.Collect(maps.Keys(c.Wire)), n.As) {
				continue
			}
			n.As = c.Name + "." + n.As
			rec.Needs = append(rec.Needs, n)
		}
	}
	return rec
}

// stackNeedFields are the stack's credential pickers, each named for its
// app.
func (s *Server) stackNeedFields(r *http.Request, t *templates.Template, picked map[string]string) ([]needField, error) {
	fields, err := s.needFields(r, s.stackNeeds(t), "", nil, picked)
	if err != nil {
		return nil, err
	}
	for i := range fields {
		comp, _ := stackNeed(fields[i].As)
		fields[i].TypeTitle = s.stackPartTitle(t, comp) + ": " + fields[i].TypeTitle
	}
	return fields, nil
}

// stackPartTitle is how a part of the stack is named on its form, such as
// "Ghost (blog)".
func (s *Server) stackPartTitle(t *templates.Template, component string) string {
	for _, c := range t.Components {
		if c.Name == component {
			return s.recipeTitle(c.Recipe) + " (" + c.Name + ")"
		}
	}
	return component
}

// stackInputs are the secret settings of every app of the stack, which
// the person sets at install as on the app order page. They are sent to
// the workspace write-only and never filled in again.
func (s *Server) stackInputs(t *templates.Template) []templateInput {
	var out []templateInput
	for _, c := range t.Components {
		r, ok := s.recipes[c.Recipe]
		if !ok {
			continue
		}
		for _, k := range r.ConfigOrder {
			if _, wired := c.Wire[k]; wired {
				continue // the stack fills it from another of its apps
			}
			if it := r.Config[k]; it.Secret {
				out = append(out, templateInput{Input: "secret." + c.Name + "." + k, Label: s.stackPartTitle(t, c.Name) + ": " + inputLabel(k),
					Describe: it.Describe, Secret: true, Required: true})
			}
		}
	}
	return out
}

// readStackOrders checks the posted form against the plan: each app's
// secret settings and credentials, as the app order page checks them. It
// writes nothing.
func (s *Server) readStackOrders(r *http.Request, t *templates.Template, p *templates.Plan) ([]appOrder, string, error) {
	picks, bad, err := s.readNeeds(r, s.stackNeeds(t), "", nil)
	if err != nil || bad != "" {
		return nil, bad, err
	}
	var out []appOrder
	shown := s.teamSeesSizes(r)
	for _, a := range p.StackApps() {
		rec, ok := s.recipes[a.Recipe]
		if !ok {
			return nil, "This console does not know the recipe " + shorten(a.Recipe) + ".", nil
		}
		cfg := map[string]string{}
		for k, v := range a.Config {
			cfg[k] = v
		}
		// A team whose plan does not show sizes installs every app small.
		size := a.Size
		if !shown {
			size = standardSize
		}
		if err := recipes.CheckInputs(rec, size, cfg); err != nil {
			return nil, s.stackPartTitle(t, a.Component) + ": " + sentence(err.Error()), nil
		}
		settings := map[string]string{}
		for _, k := range rec.SecretSettings() {
			if a.WiredSetting(k) {
				continue
			}
			label := s.stackPartTitle(t, a.Component) + ": " + inputLabel(k)
			v := r.PostForm.Get("secret." + a.Component + "." + k)
			if v == "" {
				return nil, "Fill in " + label + "; this app needs it.", nil
			}
			if err := recipes.CheckSetting(rec, k, v); err != nil {
				return nil, label + ": " + sentence(err.Error()), nil
			}
			settings[k] = v
		}
		o := appOrder{rec: rec, name: a.App, size: size, cfg: cfg, settings: settings, prefixes: a.Prefixes}
		for _, w := range a.Wires {
			// From names the giving component until stackCreate knows its
			// app's id.
			o.wires = append(o.wires, gateway.AppWire{To: w.To, From: w.From, Value: w.Value})
		}
		for _, pk := range picks {
			comp, as := stackNeed(pk.need.As)
			if comp != a.Component {
				continue
			}
			if pk.ask {
				return nil, "A stack cannot wait for a credential's owner yet. Pick one you can use for " + s.stackPartTitle(t, comp) + ", or ask its owner to share it first.", nil
			}
			pk.need.As = as
			o.picks = append(o.picks, pk)
		}
		out = append(out, o)
	}
	return out, "", nil
}

// stackCreate installs an app stack: it checks the form and the plan,
// records every app the way the app order page does (taking them all back
// if one cannot be recorded, so nothing is half made), and writes one
// runApp step per app for the runner.
func (s *Server) stackCreate(w http.ResponseWriter, r *http.Request, in *Install, t *templates.Template, name string) {
	st := stateOf(r)
	m := member(r)
	again := func(status int, msg string) { s.renderTemplateNew(w, r, in, t, status, msg, r.PostForm) }
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(2+3*len(t.Components))*gatewayTimeout)
	defer cancel()
	plan, blocked, err := s.planTemplate(ctx, r, in, c, t, name, false, true)
	if err != nil {
		again(http.StatusBadGateway, s.problemText(r, in, err)+" Nothing was installed.")
		return
	}
	if blocked != "" {
		again(http.StatusConflict, blocked+" Nothing was installed.")
		return
	}
	orders, bad, err := s.readStackOrders(r, t, plan)
	if err != nil {
		panic(err)
	}
	if bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was installed.")
		return
	}
	// Room on the server for every app of the stack, together, before
	// any is recorded. A gateway from before room checks does not know
	// the route: each app's record is then all that is checked.
	room := gateway.RoomInput{What: t.Title, Apps: make([]gateway.RoomApp, 0, len(orders))}
	if room.What == "" {
		room.What = t.Name
	}
	for _, o := range orders {
		room.Apps = append(room.Apps, gateway.RoomApp{Recipe: o.rec.Name, Size: o.size})
	}
	if err := c.CheckRoom(ctx, room); err != nil {
		if st := client.StatusCode(err); st != http.StatusNotFound && st != http.StatusMethodNotAllowed {
			var names []string
			for _, o := range orders {
				names = append(names, o.name+" ("+o.rec.Name+")")
			}
			status, msg, ok := s.roomProblem(r, in, err, room.What, names)
			if !ok {
				status, msg = s.appGatewayProblem(r, in, err)
			}
			again(status, msg+" Nothing was installed.")
			return
		}
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		panic(err)
	}

	// Then write: every app's record, values and bindings; then the
	// team's record of the stack and its steps. A failure takes back every
	// app recorded so far: none was queued yet.
	var made []recorded
	undoAll := func() string {
		var left []string
		for i := len(made) - 1; i >= 0; i-- {
			if msg := s.undoCreate(r, in, c, made[i].app, made[i].bound); msg != "Nothing was installed." {
				left = append(left, msg)
			}
		}
		if len(left) == 0 {
			return "Nothing was installed."
		}
		return "Nothing was installed, but: " + strings.Join(left, " ")
	}
	appIDs := map[string]string{} // component -> its app's id
	parts := plan.StackApps()
	for i, o := range orders {
		for j := range o.wires {
			// The giving app comes before this one, so it is recorded.
			id, ok := appIDs[o.wires[j].From]
			if !ok {
				again(http.StatusInternalServerError, o.name+" takes a value from "+o.wires[j].From+", which was not recorded before it; this is a bug in hatchyard. "+undoAll())
				return
			}
			o.wires[j].From = id
		}
		rc, status, msg := s.recordApp(ctx, r, in, c, o)
		if status != 0 {
			msg = o.name + ": " + msg
			if len(made) > 0 {
				msg += " The apps recorded before it were taken back. " + undoAll()
			}
			again(status, msg)
			return
		}
		made = append(made, rc)
		appIDs[parts[i].Component] = rc.app.ID
		if len(rc.missing) > 0 {
			again(http.StatusConflict, o.name+" has nothing usable for "+strings.Join(rc.missing, ", ")+". "+undoAll())
			return
		}
	}
	now := s.now()
	ti := templateInstall{ID: newTemplateID(), TeamID: m.TeamID, StackID: in.InstallID, StackURL: in.URL, StackPin: in.PinIP, InstallRow: in.ID, AccountID: m.AccountID,
		Template: t.Name, Name: name, PlanJSON: string(planJSON), State: "running", CreatedAt: now, UpdatedAt: now}
	var ids []string
	for _, rc := range made {
		ids = append(ids, rc.app.ID)
	}
	if err := s.store.InsertTemplateInstall(ti, stackInstallSteps(plan, ids)); err != nil {
		if errors.Is(err, errTemplateTaken) {
			again(http.StatusConflict, "Your team already has an install called "+name+" in this workspace. "+undoAll())
			return
		}
		panic(err)
	}
	s.audit(st.account.ID, "template_install_started", "stack "+in.InstallID+" template "+t.Name+" install "+ti.ID+" apps "+strings.Join(ids, ","))
	http.Redirect(w, r, "/installs/"+in.ID+"/templates/"+ti.ID, http.StatusSeeOther)
}

// stackInstallSteps are the runner's steps for an app stack: first the
// building blocks the apps need that the workspace lacks (blockSteps: each
// done only once it is installed and ready), then one runApp per app, in
// the plan's order, each knowing its app's id.
func stackInstallSteps(p *templates.Plan, ids []string) []templateStep {
	out := blockSteps(p)
	n := 0
	for _, st := range p.Steps {
		if st.Kind != templates.StepApp {
			continue
		}
		out = append(out, templateStep{Idx: len(out), Kind: runApp, Title: st.Title, State: "waiting", Ref: stackRef{app: ids[n]}.String()})
		n++
	}
	return out
}

// stackRemoveSteps are the runner's steps for removing an app stack: each
// of its apps, newest first, then the apps' records and credentials.
// steps are the install's steps now, which hold the apps' ids.
func stackRemoveSteps(p *templates.Plan, steps []templateStep, purge bool) []templateStep {
	// The apps' ids in install order: from the install's steps, or from
	// an earlier removal's, which ran newest first.
	var ids []string
	again := false
	for _, sp := range steps {
		switch sp.Kind {
		case runApp:
			ids = append(ids, parseStackRef(sp.Ref).app)
		case runUnapp:
			again = true
			ids = append(ids, parseStackRef(sp.Ref).app)
		}
	}
	if again {
		slices.Reverse(ids)
	}
	plan := p.StackApps()
	var out []templateStep
	for i := len(ids) - 1; i >= 0; i-- {
		if ids[i] == "" {
			continue
		}
		name := "app " + ids[i]
		if i < len(plan) {
			name = plan[i].App
		}
		what := "Remove " + name + "; its data is kept until you delete it"
		if purge {
			what = "Remove " + name + " and delete its data"
		}
		out = append(out, templateStep{Idx: len(out), Kind: runUnapp, Title: what, State: "waiting", Ref: stackRef{app: ids[i], purge: purge}.String()})
	}
	out = append(out, templateStep{Idx: len(out), Kind: runForgetApps, Title: "Forget the apps' records and credentials", State: "waiting"})
	return out
}

// appByID finds an app on the stack by id.
func appByID(list []gateway.App, id string) (gateway.App, bool) {
	i := slices.IndexFunc(list, func(a gateway.App) bool { return a.ID == id })
	if i < 0 {
		return gateway.App{}, false
	}
	return list[i], true
}

// requestOf finds a queued request by id.
func requestOf(reqs []gateway.InstallRequest, id string) (gateway.InstallRequest, bool) {
	i := slices.IndexFunc(reqs, func(q gateway.InstallRequest) bool { return q.ID == id })
	if i < 0 {
		return gateway.InstallRequest{}, false
	}
	return reqs[i], true
}

// lastLine is a request's failure message as people read it: its last
// line, without the program's name.
func lastLine(msg string) string {
	msg = strings.TrimSpace(msg)
	if i := strings.LastIndex(msg, "\n"); i >= 0 {
		msg = strings.TrimSpace(msg[i+1:])
	}
	return strings.TrimPrefix(msg, "hatchyard: ")
}

// appRunning is a runApp step that finished: the app runs, or it is
// installed and waits for its first setup.
func appRunning(ref stackRef, a gateway.App) stepResult {
	ref.state = a.State
	if a.State == "needs-setup" {
		return stepResult{state: "done", ref: ref.String(), detail: a.Name + " is installed and waits for you to finish its setup on its page; it gets its public address once you publish it."}
	}
	d := a.Name + " runs"
	if len(a.Hosts) > 0 {
		d += " at https://" + a.Hosts[0]
	}
	if a.Login == "ready" {
		d += "; its admin login is on its page, shown once, to you"
	}
	return stepResult{state: "done", ref: ref.String(), detail: d + "."}
}

// appFailed is a runApp step that failed: which app, why, and what is
// left as it is.
func appFailed(ref stackRef, name, why string) stepResult {
	if why == "" {
		why = "the workspace gave no reason"
	}
	return stepResult{state: "failed", ref: ref.String(), detail: name + " did not install: " + strings.TrimSuffix(shorten(sentence(why)), ".") +
		". The apps before it stay installed; nothing was rolled back. Open " + name + "'s page to see its log, then try again from here, or remove the install."}
}

// stepApp queues one app's install and waits for it, through the same
// queue request the app order page makes.
func (s *Server) stepApp(ctx context.Context, ops templateOps, p *templates.Plan, steps []templateStep, sp templateStep) stepResult {
	as := stepOf(p, templates.StepApp, nth(steps, sp), func(st templates.Step) *templates.AppStep { return st.App })
	ref := parseStackRef(sp.Ref)
	if as == nil || ref.app == "" {
		return stepResult{state: "failed", ref: sp.Ref, detail: "The plan has no such app; this is a bug in hatchyard."}
	}
	apps, err := ops.ListApps(ctx)
	if err != nil {
		return stepResult{state: "running", ref: sp.Ref, detail: "The workspace could not be reached; trying again."}
	}
	a, ok := appByID(apps, ref.app)
	if !ok {
		return stepResult{state: "failed", ref: sp.Ref, detail: as.App + " is not in the workspace any more: its record was deleted. Remove this install, then install the stack again."}
	}
	if ref.req == "" {
		if appUp(a.State) {
			return appRunning(ref, a) // installed by an earlier turn, or by hand
		}
		if a.State == "stopped" {
			// A member stopped it: queueing its install would start it
			// behind their back. It waits until they start it.
			return stepResult{state: "running", ref: sp.Ref, detail: a.Name + " is stopped. Start it from its page to go on."}
		}
		if res, wait := wiresReady(ref, a, apps); wait {
			return res
		}
		q, err := queueAsMember(ctx, ops, gateway.InstallInput{Kind: "recipe", Action: installAction(a), App: a.ID, RequestedBy: "console:template"})
		if client.StatusCode(err) == http.StatusConflict {
			return stepResult{state: "running", ref: sp.Ref, detail: "Waiting for another change to " + a.Name + " to finish."}
		}
		if err != nil {
			return appFailed(ref, a.Name, "the workspace did not take its install request: "+plainErr(err))
		}
		ref.req = q.ID
		return stepResult{state: "running", ref: ref.String(), detail: "Queued; waiting for the workspace's installer to pick up " + a.Name + "."}
	}
	reqs, err := ops.ListInstalls(ctx, 100)
	if err != nil {
		return stepResult{state: "running", ref: sp.Ref, detail: "The workspace could not be reached; trying again."}
	}
	q, found := requestOf(reqs, ref.req)
	switch {
	case found && q.State == "failed":
		why := lastLine(q.Message)
		if a.State == "failed" && a.Message != "" {
			why = a.Message
		}
		return appFailed(ref, a.Name, why)
	case found && q.State == "running":
		d := "The workspace's installer is setting up " + a.Name + "."
		if q.Progress != "" {
			d = a.Name + ": " + shorten(q.Progress)
		}
		return stepResult{state: "running", ref: sp.Ref, detail: d}
	case found && q.State == model.InstallHeld:
		return stepResult{state: "running", ref: sp.Ref, detail: a.Name + ": " + heldDetail(ctx, ops, q.ChangeID)}
	case found && q.State != "done":
		return stepResult{state: "running", ref: sp.Ref, detail: "Waiting for the workspace's installer to pick up " + a.Name + "."}
	}
	// Done, or no longer in the queue's latest requests: the app's own
	// state says how it went.
	switch {
	case appUp(a.State):
		return appRunning(ref, a)
	case a.State == "failed":
		return appFailed(ref, a.Name, a.Message)
	}
	return stepResult{state: "running", ref: sp.Ref, detail: a.Name + " is starting; waiting for it to answer."}
}

// wiresReady holds an app back until every app it takes a value from runs
// and, for an output, has it: the giving app's first-run setup made it. It
// says so (wait true) or fails the step when a giving app cannot give it.
func wiresReady(ref stackRef, a gateway.App, apps []gateway.App) (stepResult, bool) {
	for _, w := range a.Wires {
		src, ok := appByID(apps, w.From)
		if !ok {
			return appFailed(ref, a.Name, "an app it takes a value from is not in the workspace any more; remove this install, then install the stack again"), true
		}
		switch src.State {
		case "running", "sleeping", "waking": // a sleeping app wakes when the value is used
		case "failed", "removed", "removing", "needs-setup":
			return appFailed(ref, a.Name, "it takes a value from "+src.Name+", which is "+src.State+"; fix "+src.Name+" first"), true
		case "stopped":
			return stepResult{state: "running", ref: ref.String(), detail: src.Name + " is stopped: " + a.Name + " takes a value from it. Start " + src.Name + " from its page to go on."}, true
		default:
			return stepResult{state: "running", ref: ref.String(), detail: "Waiting for " + src.Name + " to run: " + a.Name + " takes a value from it."}, true
		}
		if !recipes.IsAddress(w.Value) && !slices.Contains(src.Outputs, w.Value) {
			return appFailed(ref, a.Name, "it takes a value from "+src.Name+", whose first-run setup did not make it; open "+src.Name+"'s page to see its log"), true
		}
	}
	return stepResult{}, false
}

// stepUnapp queues one app's removal, as its page does, and waits for it.
func (s *Server) stepUnapp(ctx context.Context, ops templateOps, sp templateStep) stepResult {
	ref := parseStackRef(sp.Ref)
	apps, err := ops.ListApps(ctx)
	if err != nil {
		return stepResult{state: "running", ref: sp.Ref, detail: "The workspace could not be reached; trying again."}
	}
	a, ok := appByID(apps, ref.app)
	switch {
	case !ok:
		return stepResult{state: "done", ref: sp.Ref, detail: "It was not in the workspace any more."}
	case ref.req == "" && (a.State == "new" || (a.State == "removed" && !ref.purge) || (a.State == "failed" && !a.Placed && !a.DataKept)):
		return stepResult{state: "done", ref: sp.Ref, detail: a.Name + " was not installed, so there was nothing to remove."}
	}
	if ref.req == "" {
		q, err := queueAsMember(ctx, ops, gateway.InstallInput{Kind: "recipe", Action: "remove", App: a.ID, Purge: ref.purge, RequestedBy: "console:template"})
		if client.StatusCode(err) == http.StatusNotFound {
			return stepResult{state: "done", ref: sp.Ref, detail: "It was not in the workspace any more."}
		}
		if client.StatusCode(err) == http.StatusConflict {
			return stepResult{state: "running", ref: sp.Ref, detail: "Waiting for another change to " + a.Name + " to finish."}
		}
		if err != nil {
			return toolProblem("The workspace did not take the removal of "+a.Name, err)
		}
		ref.req = q.ID
		return stepResult{state: "running", ref: ref.String(), detail: "Waiting for the workspace's installer to pick it up."}
	}
	reqs, err := ops.ListInstalls(ctx, 100)
	if err != nil {
		return stepResult{state: "running", ref: sp.Ref, detail: "The workspace could not be reached; trying again."}
	}
	q, found := requestOf(reqs, ref.req)
	switch {
	case found && q.State == "failed":
		return stepResult{state: "failed", ref: sp.Ref, detail: a.Name + " could not be removed: " + shorten(sentence(lastLine(q.Message))) + " Try again, or remove it from its own page."}
	case found && q.State == model.InstallHeld:
		return stepResult{state: "running", ref: sp.Ref, detail: a.Name + ": " + heldDetail(ctx, ops, q.ChangeID)}
	case found && q.State != "done":
		return stepResult{state: "running", ref: sp.Ref, detail: "The workspace's installer is removing " + a.Name + "."}
	case !found && a.State != "removed":
		return stepResult{state: "running", ref: sp.Ref, detail: "Waiting for the workspace's queue."}
	}
	if ref.purge {
		return stepResult{state: "done", ref: sp.Ref, detail: "Removed " + a.Name + " with its data."}
	}
	return stepResult{state: "done", ref: sp.Ref, detail: "Removed " + a.Name + "; its data is kept until you delete it."}
}

// stepForgetApps drops each removed app's record on the stack, its
// credentials and the team's record of it, then the stack's own. An app
// whose data was kept keeps its record on the stack (it holds the data)
// and in the console, so its page can delete the data sooner.
//
// It forgets them as the run's person (deleteAsMember); with none, it
// forgets nothing. A forget the workspace holds keeps the app's record:
// the step waits for that change (held_forgets) and asks no more.
func (s *Server) stepForgetApps(ctx context.Context, ti *templateInstall, ops templateOps, steps []templateStep) stepResult {
	if runActingOf(ctx) == nil {
		return stepResult{state: "failed", detail: sentence(errNoRunMember.Error())}
	}
	var kept []string
	var waiting []int64
	purged := false
	for _, x := range steps {
		if x.Kind != runUnapp {
			continue
		}
		ref := parseStackRef(x.Ref)
		purged = purged || ref.purge
		keep := false
		n, err := s.store.heldForget(ti.TeamID, ti.StackID, ref.app)
		if err != nil {
			return stepResult{state: "running", detail: "The console could not read what this step waits for; trying again."}
		}
		if n > 0 {
			// Its forget was held: follow that change, never ask again.
			r, live := s.forgetChange(ctx, ops, strconv.FormatInt(n, 10), "")
			if !live {
				if r.state == "failed" {
					_ = s.store.setHeldForget(ti.TeamID, ti.StackID, ref.app, 0, forgetByTemplate)
					return stepResult{state: "failed", detail: "Change #" + strconv.FormatInt(n, 10) + " did not go live, so " + appNameOf(s, ti, ref.app) + " was not forgotten. Try again to ask once more."}
				}
				waiting = append(waiting, n)
				continue
			}
			_ = s.store.setHeldForget(ti.TeamID, ti.StackID, ref.app, 0, forgetByTemplate)
		} else if held, err := deleteAsMember(ctx, ops, ref.app); err != nil && client.StatusCode(err) != http.StatusNotFound {
			if ref.purge || client.StatusCode(err) != http.StatusConflict {
				return toolProblem("The workspace did not forget an app of the stack", err)
			}
			keep = true
		} else if held > 0 {
			// Held for approval: the console keeps the app's record until
			// the change is live.
			if err := s.store.setHeldForget(ti.TeamID, ti.StackID, ref.app, held, forgetByTemplate); err != nil {
				return stepResult{state: "running", detail: "The console could not record what this step waits for; trying again."}
			}
			waiting = append(waiting, held)
			continue
		}
		if creds, err := s.store.AppCreds(ti.TeamID, ti.StackID, ref.app); err == nil {
			for _, c := range creds {
				_ = s.vault.ReleaseApp(ctx, ti.TeamID, c.CredentialID, appRef(ti.StackID, ref.app))
			}
		}
		_ = s.store.SetAppCreds(ti.TeamID, ti.StackID, ref.app, nil)
		if keep {
			name := ref.app
			if sa, err := s.store.StackApp(ti.TeamID, ti.StackID, ref.app); err == nil {
				name = sa.AppName
			}
			kept = append(kept, name)
			continue
		}
		_ = s.store.DeleteStackApp(ti.TeamID, ti.StackID, ref.app)
	}
	if len(waiting) > 0 {
		d := "Waiting for change #" + strconv.FormatInt(waiting[0], 10) + " to forget the apps; the console keeps their records until then."
		if len(waiting) > 1 {
			d += " " + andMoreChanges(waiting[0], len(waiting)-1)
		}
		return stepResult{state: "running", detail: d}
	}
	switch {
	case len(kept) > 0:
		return stepResult{state: "done", detail: "Removed. Kept: the data of " + strings.Join(kept, ", ") + " in the workspace until you delete it, from each app's page in this workspace."}
	case purged:
		return stepResult{state: "done", detail: "Removed with the apps' data."}
	}
	return stepResult{state: "done", detail: "Removed."}
}

// appNameOf is app appID's name as the console records it, else its id.
func appNameOf(s *Server, ti *templateInstall, appID string) string {
	if sa, err := s.store.StackApp(ti.TeamID, ti.StackID, appID); err == nil {
		return sa.AppName
	}
	return appID
}
