package console

// Environment (design: site environment, 5.8): the settings and secrets of
// an app's built components, on the app's Environment page. The gateway
// keeps them (gateway/model/env.go); the console reads and saves them
// through its client and never holds a secret's value: a secret input is
// empty on every page, what is typed goes to the gateway in the save and
// nowhere else, and nothing of it is logged or audited but names.
//
// Admins and developers change them; contributors see the names, the
// plain values and the state. A save never restarts the app: Restart now is
// the app's own Restart control (appcontrol.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The page's fixed sentences.
const (
	envGatewayDown   = "This server can't take changes right now. Your app keeps running with its current settings."
	envStaleText     = "Someone else saved changes. Here is the current list; make your change again."
	envNote          = "These are read when your app runs. A build also gets each plain one its Dockerfile declares with ARG; secrets never go to a build. Values a build uses are stored in the app's image."
	envNotReadText   = "This app's deploy file doesn't load its settings, so it starts without them."
	envWhenStarts    = "It uses these when it starts."
	envSavedText     = "Saved. Your app uses these from its next restart."
	envWiredText     = "Added back. Your app restarts once when the change is deployed, then loads its settings."
	envWireNote      = "This changes the app's deploy file; the app restarts once when the change is deployed."
	envUsedText      = "Saved as a new version. Your app uses it from its next restart."
	envDroppedText   = "Some names weren't added because they can't be used here."
	envRetypeText    = "Type the secret values again."
	envStaleKeptText = "Someone else saved changes while you were editing. Your new rows are kept; make your other changes again."
	envNotOursText   = "Not shown here"
	// envPendingText is the notice when the saved version is not the one
	// the app last restarted with; envRunningText the quiet line when it
	// is. %d is the version.
	envPendingText = "Saved version %d is not running yet."
	envRunningText = "Running version %d"
	// envSecretBadge marks a secret's row next to its name.
	envSecretBadge = "Secret"
)

// envSavePath is the Environment page, and the address a save posts to.
const envSavePath = "/installs/{id}/apps/{app}/env"

// envFormBytes bounds a save's body (bodyCaps): the most one save may set,
// three times over for URL encoding, and each row's name and field names
// as many times, with a form's room for the rest.
const envFormBytes = 3*gateway.EnvMaxSetBytes + envMaxRows*(3*gateway.EnvMaxNameLen+envRowFieldBytes) + maxFormBytes

// envRowFieldBytes is the room one row's field names and separators take
// ("&was.399=&value.399=&secret.399=on&remove.399=on").
const envRowFieldBytes = 64

// envNameTextsJSON is gateway.EnvNameTexts for the page's script.
var envNameTextsJSON = func() string {
	b, err := json.Marshal(gateway.EnvNameTexts)
	if err != nil {
		panic(err)
	}
	return string(b)
}()

// envBlankRows is how many empty rows the page has for new variables:
// one, so the page works without JavaScript. With it, the empty row stays
// hidden until Add variable, which makes more.
const envBlankRows = 1

// envMaxRows bounds the rows one save may post: every variable a
// component may have, and as many new ones.
const envMaxRows = 2 * gateway.EnvMaxVars

// envView is the Environment page.
type envView struct {
	// Action is the page's address, the forms' too; AppHref the app's
	// page.
	Action, AppHref string
	// CanEdit is a member who may change the app; CanRestart offers
	// Restart now (the app is running).
	CanEdit, CanRestart bool
	// StepUp, when set, is why secret values can't be changed yet
	// (stepup.go), and StepUpHref the page that confirms it's you.
	StepUp, StepUpHref string
	Cards              []envCard
	// Note is said under the list; SecretBadge marks a secret's row.
	Note, SecretBadge string
	// The limits and the secret words the page's script checks with, from
	// the gateway model: never typed again in the script.
	Words, Prefixes, NamePattern string
	// WireNote is said next to Add it back.
	WireNote         string
	MaxVars, MaxName int
	// NameTexts is gateway.EnvNameTexts as JSON, the sentences of the
	// script's name check; ShownLen how much of a name they show.
	NameTexts string
	ShownLen  int
}

// envCard is one built component's environment.
type envCard struct {
	Component string
	// Heading is the component's name when the app has more than one.
	Heading string
	// Problem is why it could not be read; the rest is empty then.
	Problem string
	Base    int
	Rows    []envRow
	// Reserved is the names the plan sets, for the script's early check.
	Reserved string
	State    envState
	// Versions is the history, newest first; VersionsRead says it was
	// read.
	Versions     []envVersionRow
	VersionsRead bool
	// Dropped says names asked for in ?names= were left out.
	Dropped string
	// Retype says secret values typed in a refused save were not kept.
	Retype string
}

// envVersionRow is one version in the history: who made it, when, its
// note and the names it changed. Current is the saved version, which Use
// this version does not offer.
type envVersionRow struct {
	Version              int
	Who, When, Note      string
	Added, Changed, Gone string
	Current              bool
}

// envRow is one variable, or an empty row for a new one (New).
type envRow struct {
	Index  int
	Name   string
	Secret bool
	// Value is a plain variable's value; never a secret's.
	Value string
	// Status is a secret's line: "Secret · set 3 days ago by Ana" or
	// "Needs a value".
	Status string
	New    bool
	// Remove is a kept row's Remove box.
	Remove bool
}

// envState is the state line of one component.
type envState struct {
	// Shown is a customer state (shownRunning, shownSettingUp,
	// shownNeedsInput) and Word its label; Line the sentence.
	Shown, Word, Line string
	// Pending says the saved version is not the one the app last
	// restarted with: the page shows a notice, with Restart now when
	// Restart is set. Restart offers Restart now; Wire offers Add it back.
	// Quiet is a settled state, said as one muted line.
	Pending, Restart, Wire, Quiet bool
}

// envComponents are app a's built components (builtComponents).
func (s *Server) envComponents(a gateway.App) []string { return s.builtComponents(a.Template) }

// builtComponents are the built components of the template named tmpl, in
// its order: the ones with an environment. A template the console does
// not ship, and an app from none, have none.
func (s *Server) builtComponents(tmpl string) []string {
	t, ok := s.shippedTemplate(tmpl)
	if !ok {
		return nil
	}
	var out []string
	for _, c := range t.Components {
		if c.Built() {
			out = append(out, c.Name)
		}
	}
	return out
}

// envHref is app a's Environment page in workspace in, or "" when it has
// none or is gone.
func (s *Server) envHref(in *Install, a gateway.App) string {
	if appGone(a.State) {
		return ""
	}
	return s.envHrefFor(in, a.Template, a.ID)
}

// envHrefFor is the Environment page of app appID, made from template
// tmpl, or "" when it has no built component.
func (s *Server) envHrefFor(in *Install, tmpl, appID string) string {
	if len(s.builtComponents(tmpl)) == 0 {
		return ""
	}
	return "/installs/" + in.ID + "/apps/" + appID + "/env"
}

// templateEnv is GET /installs/{id}/templates/{tinst}/env: a setup's
// Environment is its app's, where the browser is sent with the query it
// came with (?names=).
func (s *Server) templateEnv(w http.ResponseWriter, r *http.Request, in *Install) {
	ti, ok := s.loadTemplateInstall(w, r, in)
	if !ok {
		return
	}
	href := ""
	if ti.State == "done" && isInstallID(ti.AppID) {
		href = s.envHrefFor(in, ti.Template, ti.AppID)
	}
	if href == "" {
		s.message(w, http.StatusNotFound, "No environment", "This setup has no settings of its own to change here.")
		return
	}
	if q := r.URL.RawQuery; q != "" {
		href += "?" + q
	}
	http.Redirect(w, r, href, http.StatusSeeOther)
}

// envWho is who set a variable, in words: a person's name, or "an AI".
func envWho(setBy string) string {
	switch {
	case setBy == "":
		return ""
	case strings.HasPrefix(setBy, "mcp:"):
		return "an AI"
	}
	if email, ok := strings.CutPrefix(setBy, "console:"); ok {
		return personName(email)
	}
	if strings.Contains(setBy, "@") {
		return personName(setBy)
	}
	return shorten(setBy)
}

// envRequester is who a change is made by, as the gateway records it.
func envRequester(r *http.Request) string {
	return "console:" + normalizeEmail(stateOf(r).account.Email)
}

// envStateOf is the state line of env for app a.
func envStateOf(env gateway.AppEnv, a gateway.App, canEdit bool) envState {
	switch {
	case env.State == gateway.EnvStateNotRead:
		// Only the gateway says when the deploy file lacks the line: a save
		// never changes the deploy file, Add it back is the person's click.
		line := envNotReadText
		if env.Problem != "" {
			line = env.Problem
		}
		return envState{Shown: shownNeedsInput, Word: shownLabel(shownNeedsInput), Line: line, Wire: canEdit}
	case env.State == gateway.EnvStateProblem:
		return envState{Shown: shownNeedsInput, Word: shownLabel(shownNeedsInput),
			Line: "These settings couldn't be written to the server yet. Hatchyard tries again within " + plainMinutes(gateway.EnvCheckInterval.Minutes()) + "."}
	case env.State == gateway.EnvStateWriting:
		return envState{Shown: shownSettingUp, Word: shownLabel(shownSettingUp), Line: "Saving them on the server."}
	}
	st := envState{Shown: shownRunning, Word: shownLabel(shownRunning), Quiet: true}
	switch {
	case env.SavedVersion == 0:
		st.Line = "No variables yet."
	case appAtRest(a.State):
		st.Line = "Saved version " + strconv.Itoa(env.SavedVersion) + ". " + envWhenStarts
	case env.RestartedVersion < env.SavedVersion:
		st.Line, st.Pending, st.Quiet = fmt.Sprintf(envPendingText, env.SavedVersion), true, false
		st.Restart = canEdit && shownState(a.State) == shownRunning // the gateway state, as CanRestart
	default:
		st.Line = fmt.Sprintf(envRunningText, env.SavedVersion)
	}
	return st
}

// plainMinutes is a whole number of minutes in words.
func plainMinutes(m float64) string { return plural(int(m), "minute", "minutes") }

// envCardOf draws one component's environment, with new rows first for
// the names in prefill (?names=) that may be added.
func (s *Server) envCardOf(env gateway.AppEnv, a gateway.App, canEdit bool, prefill []string) envCard {
	reserved := slices.Clone(gateway.EnvReservedNames)
	for _, n := range env.Reserved {
		if !slices.Contains(reserved, n) {
			reserved = append(reserved, n)
		}
	}
	c := envCard{Component: env.Component, Base: env.SavedVersion, Reserved: strings.Join(reserved, " "), State: envStateOf(env, a, canEdit)}
	now := s.now()
	for i, v := range env.Vars {
		row := envRow{Index: i, Name: v.Name, Secret: v.Secret}
		switch {
		case !v.Secret:
			row.Value = v.Value
		case !v.HasValue:
			row.Status = "Needs a value"
		default:
			row.Status = "Secret"
			if !v.SetAt.IsZero() {
				row.Status += " · set " + agoText(now, v.SetAt)
				if who := envWho(v.SetBy); who != "" {
					row.Status += " by " + who
				}
			}
		}
		c.Rows = append(c.Rows, row)
	}
	if canEdit {
		names, dropped := envPrefill(prefill, env)
		for _, n := range names {
			c.Rows = append(c.Rows, envRow{Index: len(c.Rows), Name: n, Secret: gateway.IsSecretName(n), New: true})
		}
		if dropped {
			c.Dropped = envDroppedText
		}
		for range envBlankRows {
			c.Rows = append(c.Rows, envRow{Index: len(c.Rows), New: true})
		}
	}
	return c
}

// envPrefill are the names of ?names= that env may get as new rows: each
// one the model takes for its plan, not there yet, once, and no more than
// a component may have. dropped says some were left out.
func envPrefill(names []string, env gateway.AppEnv) (keep []string, dropped bool) {
	have := map[string]bool{}
	for _, v := range env.Vars {
		have[v.Name] = true
	}
	for _, n := range names {
		n = strings.TrimSpace(n)
		switch {
		case n == "":
		case have[n] || gateway.EnvNameProblem(n, env.Reserved) != "" || len(env.Vars)+len(keep) >= gateway.EnvMaxVars:
			dropped = true
		default:
			have[n] = true
			keep = append(keep, n)
		}
	}
	return keep, dropped
}

// envPrefillOf is the names ?names= asks to add, comma separated, for the
// component ?component= names, or the first one; nil for the others.
func envPrefillOf(q url.Values, comps []string, comp string) []string {
	want := q.Get("component")
	if want == "" && len(comps) > 0 {
		want = comps[0]
	}
	raw := q.Get("names")
	if comp != want || raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	return parts[:min(len(parts), gateway.EnvMaxVars)]
}

// envVersionsOf is the history as the page draws it, at most
// gateway.EnvKeepVersions versions.
func (s *Server) envVersionsOf(vs []gateway.EnvVersion, saved int) []envVersionRow {
	now := s.now()
	var out []envVersionRow
	for _, v := range vs[:min(len(vs), gateway.EnvKeepVersions)] {
		row := envVersionRow{Version: v.Version, Who: envWho(v.CreatedBy), Note: shorten(v.Note), Current: v.Version == saved,
			Added: strings.Join(v.Added, ", "), Changed: strings.Join(v.Changed, ", "), Gone: strings.Join(v.Removed, ", ")}
		if !v.CreatedAt.IsZero() {
			row.When = agoText(now, v.CreatedAt)
		}
		out = append(out, row)
	}
	return out
}

// envReadProblem is the card's sentence when a component could not be
// read: an older gateway, or one that cannot be reached.
func envReadProblem(err error) string {
	if client.StatusCode(err) == http.StatusNotFound {
		return oldGatewayText
	}
	return envGatewayDown
}

// appEnvPage is GET /installs/{id}/apps/{app}/env.
func (s *Server) appEnvPage(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	done := r.URL.Query().Get("done")
	notice := envNotice(done)
	if notice == "" {
		// Restart now comes back here (appcontrol.go).
		notice = controlNotice(done, a.Name)
	}
	s.renderEnv(w, r, in, c, a, http.StatusOK, "", notice, nil)
}

// envNotice is the page's line after a change, from ?done=.
func envNotice(done string) string {
	switch done {
	case "saved":
		return envSavedText
	case "saved-later":
		return "Saved. " + envWhenStarts
	case "wired":
		return envWiredText
	case "used":
		return envUsedText
	}
	return ""
}

// renderEnv draws app a's Environment page: each built component read
// at once.
//
// kept, when set, is a refused save: its component's rows are drawn from
// what was posted (names, plain values, secret and remove boxes; never a
// secret's value), against the list read now.
func (s *Server) renderEnv(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, status int, errMsg, notice string, kept *envKept) {
	comps := s.envComponents(a)
	if len(comps) == 0 || appGone(a.State) {
		s.message(w, http.StatusNotFound, "No environment", "This app has no settings of its own to change here.")
		return
	}
	st := stateOf(r)
	row := rowOf(*in)
	ar := s.appRowOf(r, in, a)
	canEdit := (s.canDeploy(r) || s.contributorMayChangeEnv(r)) && ar.Ours
	canDeploy := s.canDeploy(r) && ar.Ours
	v := &envView{Action: "/installs/" + in.ID + "/apps/" + a.ID + "/env", AppHref: "/installs/" + in.ID + "/apps/" + a.ID,
		// The gateway state, not shownStateOf: an app whose address is not
		// answering still runs, and a restart is often what fixes it.
		CanEdit: canEdit, CanRestart: canDeploy && shownState(a.State) == shownRunning, Note: envNote, SecretBadge: envSecretBadge,
		Words: strings.Join(gateway.SecretKeyWords, " "), Prefixes: strings.Join(gateway.EnvReservedPrefixes, " "), NamePattern: gateway.EnvNamePattern, WireNote: envWireNote,
		MaxVars: gateway.EnvMaxVars, MaxName: gateway.EnvMaxNameLen,
		NameTexts: envNameTextsJSON, ShownLen: gateway.EnvShownNameLen}
	if canEdit && !s.recentlyConfirmed(r) {
		v.StepUp, v.StepUpHref = stepUpText, stepUpHref(v.Action)
	}
	envs := make([]gateway.AppEnv, len(comps))
	errs := make([]error, len(comps))
	versions := make([][]gateway.EnvVersion, len(comps))
	verrs := make([]error, len(comps))
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for i, comp := range comps {
		wg.Go(func() { envs[i], errs[i] = c.AppEnv(ctx, a.ID, comp) })
		wg.Go(func() { versions[i], verrs[i] = c.AppEnvVersions(ctx, a.ID, comp) })
	}
	wg.Wait()
	for i, comp := range comps {
		card := envCard{Component: comp}
		if errs[i] != nil {
			s.logFrom(r.Context()).InfoContext(r.Context(), "an app's environment could not be read", "install_id", in.ID, "err", errText(errs[i]))
			card.Problem = envReadProblem(errs[i])
		} else {
			card = s.envCardOf(envs[i], a, canEdit, envPrefillOf(r.URL.Query(), comps, comp))
			card.Component = comp
			// Add it back commits to the deploy file: admins' and
			// developers' (appEnvWire).
			card.State.Wire = card.State.Wire && canDeploy
			// Restart now is admins' and developers' (CanRestart).
			card.State.Restart = card.State.Restart && canDeploy
			if canEdit && kept != nil && kept.Component == comp {
				s.keepRows(&card, envs[i], a, *kept)
			}
			if !ar.Ours {
				// Only the connection the app was made through receives
				// its values (sameConnection): names and states only.
				for k := range card.Rows {
					if !card.Rows[k].Secret {
						card.Rows[k].Value, card.Rows[k].Status = "", envNotOursText
					}
				}
			}
			if verrs[i] == nil {
				card.Versions, card.VersionsRead = s.envVersionsOf(versions[i], envs[i].SavedVersion), true
			}
		}
		if len(comps) > 1 {
			card.Heading = comp
		}
		v.Cards = append(v.Cards, card)
	}
	p := page{Title: "Environment of " + ar.Name, Account: st.account, CSRF: st.session.CSRF, Install: &row, App: &ar, Error: errMsg, Notice: notice,
		CanDeploy: canDeploy, Env: v}
	s.render(w, status, "app_env", p)
}

// loadEnvChange loads the app and the component named in the form for a
// change: a member who may change the app, of an app the team owns, and a
// component of its plan.
func (s *Server) loadEnvChange(w http.ResponseWriter, r *http.Request, in *Install, contributors bool) (*client.Client, gateway.App, string, bool) {
	switch {
	case s.canDeploy(r):
	case contributors && s.contributorMayChangeEnv(r):
	case contributors && isContributor(s, r):
		s.message(w, http.StatusForbidden, "Not yet for contributors", envContributorWaitText)
		return nil, gateway.App{}, "", false
	default:
		s.deployRefused(w)
		return nil, gateway.App{}, "", false
	}
	c, a, ok := s.ourApp(w, r, in)
	if !ok {
		return nil, gateway.App{}, "", false
	}
	comp := r.PostForm.Get("component")
	if appGone(a.State) || !slices.Contains(s.envComponents(a), comp) {
		s.appNotFound(w)
		return nil, gateway.App{}, "", false
	}
	return c, a, comp, true
}

// envKept is a refused save of one component, drawn again (renderEnv):
// its rows, and Base, the version the page they came from showed.
type envKept struct {
	Component string
	Base      int
	Rows      []envPosted
}

// keepRows draws card's rows from a refused save, against env, the list
// read now. A secret's value is never kept.
//
// When env is still the version the save was made from, every posted row
// is kept: listed ones with what was typed in them, new ones as typed.
// When it has moved on (someone else saved), the listed rows are env's,
// as they are now, and only the posted new rows are kept, less names env
// now lists: keeping a listed row as the old page had it would undo the
// other person's change, or bring back a name they removed, at the next
// save.
func (s *Server) keepRows(card *envCard, env gateway.AppEnv, a gateway.App, kept envKept) {
	now := s.envCardOf(env, a, true, nil)
	listed := map[string]envRow{}
	var rows []envRow
	for _, row := range now.Rows {
		if row.New {
			continue
		}
		listed[row.Name] = row
		if kept.Base != env.SavedVersion {
			row.Index = len(rows)
			rows = append(rows, row)
		}
	}
	for _, k := range kept.Rows {
		cur, isListed := listed[k.Name]
		if kept.Base != env.SavedVersion && (k.Listed || isListed) {
			continue
		}
		row := envRow{Index: len(rows), Name: k.Name, Secret: k.Secret || cur.Secret, New: !isListed || k.Name == "", Remove: k.Remove && isListed}
		switch {
		case row.Secret:
			row.Status = cur.Status
			if k.Value != "" {
				card.Retype = envRetypeText
			}
		default:
			row.Value = k.Value
		}
		rows = append(rows, row)
	}
	for range envBlankRows {
		rows = append(rows, envRow{Index: len(rows), New: true})
	}
	card.Rows = rows
}

// envChangeFailed draws the page again after the gateway refused or did
// not answer a change: the current list after a stale save, the
// gateway's sentence naming the variable for a refusal, the plain
// sentence when it could not be reached. kept is the save's rows, kept on
// the page after a refusal; nil for other changes.
func (s *Server) envChangeFailed(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, err error, kept *envKept) {
	if _, stale := client.StaleHave(err); stale {
		msg := envStaleText
		if kept != nil {
			msg = envStaleKeptText
		}
		s.renderEnv(w, r, in, c, a, http.StatusConflict, msg, "", kept)
		return
	}
	switch code := client.StatusCode(err); code {
	case http.StatusBadRequest, http.StatusConflict, http.StatusForbidden:
		s.renderEnv(w, r, in, c, a, code, shorten(client.RefusalText(err)), "", kept)
		return
	case http.StatusNotFound:
		s.renderEnv(w, r, in, c, a, http.StatusNotImplemented, oldGatewayText, "", kept)
		return
	}
	s.logFrom(r.Context()).WarnContext(r.Context(), "an app's environment could not be changed", "install_id", in.ID, "err", errText(err))
	s.renderEnv(w, r, in, c, a, http.StatusBadGateway, envGatewayDown, "", kept)
}

// appEnvSave is POST /installs/{id}/apps/{app}/env: one component's rows
// saved against the version the page showed (base). Only what changed
// from the list read now is sent, and a secret's value only when one was
// typed. A refusal draws the page again with the rows kept.
func (s *Server) appEnvSave(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, comp, ok := s.loadEnvChange(w, r, in, true)
	if !ok {
		return
	}
	base, rows, ok := envPostedOf(r.PostForm)
	if !ok {
		// Not a form this page draws: the page again, as it is now.
		s.renderEnv(w, r, in, c, a, http.StatusBadRequest, envStaleText, "", nil)
		return
	}
	kept := &envKept{Component: comp, Base: base, Rows: rows}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	cur, err := c.AppEnv(ctx, a.ID, comp)
	if err != nil {
		s.envChangeFailed(w, r, in, c, a, err, kept)
		return
	}
	if base != cur.SavedVersion {
		// Changed since the page was drawn: what was posted is compared
		// with nothing older, and keepRows keeps only the new rows.
		s.renderEnv(w, r, in, c, a, http.StatusConflict, envStaleKeptText, "", kept)
		return
	}
	p, problem := envPatchOf(rows, cur)
	if problem != "" {
		s.renderEnv(w, r, in, c, a, http.StatusBadRequest, problem, "", kept)
		return
	}
	if needsStepUp(cur, p) && !s.recentlyConfirmed(r) {
		s.renderEnv(w, r, in, c, a, http.StatusForbidden, stepUpText, "", kept)
		return
	}
	page := "/installs/" + in.ID + "/apps/" + a.ID + "/env"
	if len(p.Set) == 0 && len(p.Remove) == 0 {
		http.Redirect(w, r, page, http.StatusSeeOther)
		return
	}
	p.BaseVersion = base
	p.RequestedBy = envRequester(r)
	saved, err := c.PatchAppEnv(ctx, a.ID, comp, p)
	if err != nil {
		s.envChangeFailed(w, r, in, c, a, err, kept)
		return
	}
	s.audit(stateOf(r).account.ID, "app_env_saved", "stack "+in.InstallID+" app "+a.ID+" component "+comp+
		" version "+strconv.Itoa(saved.SavedVersion)+" names "+strings.Join(envNames(p), ","))
	done := "saved"
	if appAtRest(a.State) {
		done = "saved-later"
	}
	http.Redirect(w, r, withWaiting(page+"?done="+done, saved), http.StatusSeeOther)
}

// envNames are the names a change touches, sorted.
func envNames(p gateway.EnvPatch) []string {
	out := slices.Clone(p.Remove)
	for n := range p.Set {
		out = append(out, n)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// envPosted is one row of a posted Environment form.
type envPosted struct {
	Name string
	// Listed is a row the page listed (was.i), not a new one (name.i).
	Listed bool
	Value  string
	Secret bool
	Remove bool
}

// envPostedOf reads the Environment form: base, the version the page
// showed, and rows i from 0 to rows-1, each was.i (a listed row's name)
// or name.i (a new row's), value.i, secret.i and remove.i. was.i marks a
// row the page drew from the gateway's list, by name only. Empty new rows
// are left out. ok is false when the form isn't one the page draws.
func envPostedOf(form url.Values) (base int, rows []envPosted, ok bool) {
	base, err := strconv.Atoi(form.Get("base"))
	n, err2 := strconv.Atoi(form.Get("rows"))
	if err != nil || err2 != nil || base < 0 || n < 0 || n > envMaxRows {
		return 0, nil, false
	}
	for i := range n {
		k := strconv.Itoa(i)
		row := envPosted{Value: form.Get("value." + k), Secret: form.Get("secret."+k) == "on", Remove: form.Get("remove."+k) == "on"}
		if was := form.Get("was." + k); was != "" {
			row.Name, row.Listed = was, true
		} else {
			row.Name = strings.TrimSpace(form.Get("name." + k))
			if row.Name == "" && row.Value == "" {
				continue
			}
		}
		rows = append(rows, row)
	}
	return base, rows, true
}

// envPatchOf is the change rows ask of cur, the list at the version the
// page showed, or a plain sentence naming the variable when the rows are
// refused before anything is sent.
func envPatchOf(rows []envPosted, cur gateway.AppEnv) (gateway.EnvPatch, string) {
	p := gateway.EnvPatch{Set: map[string]gateway.EnvChange{}}
	existing := map[string]gateway.EnvVar{}
	for _, v := range cur.Vars {
		existing[v.Name] = v
	}
	seen := map[string]bool{}
	count := len(cur.Vars)
	size := 0
	yes, no := true, false
	for _, row := range rows {
		name, value, secret := row.Name, row.Value, row.Secret
		if name == "" {
			return p, gateway.EnvNameProblem("", nil)
		}
		old, ok := existing[name]
		if ok && !row.Listed {
			return p, shorten(name) + " is already in the list. Change it there."
		}
		if seen[name] {
			return p, shorten(name) + " is in the list twice. Keep one of them."
		}
		seen[name] = true
		if len(value) > gateway.EnvMaxValueBytes {
			return p, shorten(name) + "'s value is larger than " + strconv.Itoa(gateway.EnvMaxValueBytes>>10) + " KiB."
		}
		if ok {
			if row.Remove {
				p.Remove = append(p.Remove, name)
				count--
				continue
			}
			var ch gateway.EnvChange
			switch {
			case old.Secret && !secret && value == "":
				return p, shorten(name) + " is a secret. To make it plain, type its value."
			case old.Secret:
				if value != "" {
					ch.Value = &value
				}
				if !secret {
					ch.Secret = &no
				}
			default:
				if value != old.Value {
					ch.Value = &value
				}
				if secret {
					ch.Secret = &yes
				}
			}
			if ch.Value != nil || ch.Secret != nil {
				p.Set[name] = ch
				size += len(name) + len(value)
			}
			continue
		}
		if row.Remove {
			continue
		}
		if problem := gateway.EnvNameProblem(name, cur.Reserved); problem != "" {
			return p, problem
		}
		ch := gateway.EnvChange{Secret: &no}
		if secret {
			ch.Secret = &yes
		}
		if !secret || value != "" {
			// A secret with no value yet is kept as "Needs a value".
			ch.Value = &value
		}
		p.Set[name] = ch
		size += len(name) + len(value)
		count++
	}
	if count > gateway.EnvMaxVars {
		return p, "An app can have at most " + strconv.Itoa(gateway.EnvMaxVars) + " variables. Remove some first."
	}
	if size > gateway.EnvMaxSetBytes {
		return p, "These changes are larger than " + strconv.Itoa(gateway.EnvMaxSetBytes>>10) + " KiB together. Save them in smaller parts."
	}
	return p, ""
}

// appEnvWire is POST /installs/{id}/apps/{app}/env/wire: Add it back,
// the line in the component's deploy file that loads its settings.
func (s *Server) appEnvWire(w http.ResponseWriter, r *http.Request, in *Install) {
	// A commit to the deploy file: it goes as the member (acting, from
	// withInstall), so it waits for approval as theirs.
	c, a, comp, ok := s.loadEnvChange(w, r, in, false)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	if err := c.WireAppEnv(ctx, a.ID, comp, envRequester(r)); err != nil {
		s.envChangeFailed(w, r, in, c, a, err, nil)
		return
	}
	s.audit(stateOf(r).account.ID, "app_env_wired", "stack "+in.InstallID+" app "+a.ID+" component "+comp)
	http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID+"/env?done=wired", http.StatusSeeOther)
}

// appEnvUse is POST /installs/{id}/apps/{app}/env/use: Use this version,
// an earlier version's content saved again as a new version.
func (s *Server) appEnvUse(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, comp, ok := s.loadEnvChange(w, r, in, true)
	if !ok {
		return
	}
	version, err := strconv.Atoi(r.PostForm.Get("version"))
	if err != nil || version < 1 {
		s.appNotFound(w)
		return
	}
	if !s.recentlyConfirmed(r) {
		// An earlier version can bring back secret values.
		s.renderEnv(w, r, in, c, a, http.StatusForbidden, stepUpText, "", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	saved, err := c.UseAppEnvVersion(ctx, a.ID, comp, version, envRequester(r))
	if err != nil {
		s.envChangeFailed(w, r, in, c, a, err, nil)
		return
	}
	s.audit(stateOf(r).account.ID, "app_env_used", "stack "+in.InstallID+" app "+a.ID+" component "+comp+
		" version "+strconv.Itoa(version)+" saved as "+strconv.Itoa(saved.SavedVersion))
	http.Redirect(w, r, withWaiting("/installs/"+in.ID+"/apps/"+a.ID+"/env?done=used", saved), http.StatusSeeOther)
}

// envContributorWaitText refuses a contributor's environment change on a
// workspace whose Hatchyard does not hold changes for approval yet.
const envContributorWaitText = "A contributor's change to an app's environment waits for approval, and this workspace's Hatchyard doesn't hold changes for approval yet. Ask an admin or a developer to make it, or to upgrade the workspace."

// contributorMayChangeEnv reports whether r's member is a contributor
// whose environment change goes to the gateway as theirs (acting), so it
// waits for approval there. On an older gateway, or one whose release is
// not known, a contributor's save could go through as the operator's:
// refused.
func (s *Server) contributorMayChangeEnv(r *http.Request) bool {
	a := client.ActingFrom(r.Context())
	return isContributor(s, r) && a != nil && !a.OnRequest
}

// isContributor reports whether r's member is a contributor whose access
// has not ended. Any other role, such as an observer, is not.
func isContributor(s *Server, r *http.Request) bool {
	m := stateOf(r).member
	return m != nil && !m.Expired(s.now()) && m.Role == RoleContributor
}
