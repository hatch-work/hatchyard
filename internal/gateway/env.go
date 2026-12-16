package gateway

// Environment: the settings and secrets a team sets for each built
// component of a site (design: site environment).
//
//   - Every save is a new, numbered, immutable version, kept sealed under
//     the master key and bound to its app, component and version (a blob
//     moved to another app or version does not open). The last
//     model.EnvKeepVersions are kept, and never the one written to the
//     component's Secret or the one the last restart used.
//   - A save made from an older version is refused as stale (409
//     {"error": "stale", "have": N}).
//   - The agent on the box writes the saved version into the component's
//     own Secret <component>-vars at once (GET /api/env/work wakes it),
//     and checks every model.EnvCheckInterval that the Secret still holds
//     the version it wrote, by its keyed mac (model.EnvMAC): a Secret
//     deleted or changed by hand is written again from that version. It
//     also reports whether the deploy file's pod template loads it.
//   - Nothing here restarts the app: a running app takes the new set at
//     its next restart, which only a person (or their AI) asks for
//     (RestartApp records the version that restart used).
//   - A save never touches the team's deploy files: new installs load the
//     Secret already (optional). An older install's file gets the line
//     only when a person asks (env_wire.go), as deploying it restarts
//     the app.
//
// A secret's value is never answered, logged, audited or put in an
// error: only its name.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// The environment tools (env_mcp.go), also the names its changes are
// audited under.
const (
	EnvListTool     = "env.list"
	EnvSetTool      = "env.set"
	EnvVersionsTool = "env.versions"
	EnvUseTool      = "env.use"
	// envWireAudit is the audit name of the deploy-file commit.
	envWireAudit = "env.wire"
	// teamSettingsAudit is the audit name of a change to the team's
	// settings.
	teamSettingsAudit = "team-settings.put"
	// envSealPurpose is the purpose a version's set is sealed under
	// (Secrets.SealInternal), with <app>/<component>/<version> as its id.
	envSealPurpose = "app-env"
	// maxEnvNote is the longest note a save may carry.
	maxEnvNote = 500
)

// EnvAISecretRefusal is the refusal of a secret value sent by an AI while
// the team keeps secret values out of AI chats
// (model.TeamSettingAISecretValues off).
const EnvAISecretRefusal = "Your team keeps secret values out of AI chats; paste it in the console under Environment."

// AppAISecretRefusal is the same refusal for an app's secret setting
// (apps.set_secret, apps.install's secrets), which a person sets on the
// app's page.
const AppAISecretRefusal = "Your team keeps secret values out of AI chats; ask the person to enter it in the console, on the app's page (or to install the app there)."

// aiSecretsNote tells an AI, in the descriptions of apps.install and
// apps.set_secret, what to do when its secret values are refused.
const aiSecretsNote = "Your team may keep secret values out of AI chats: then they are refused, and the person enters them in the console on the app's page."

// aiKeepsSecretsOut says who is an AI while the team keeps secret values
// out of AI chats (model.TeamSettingAISecretValues off): then no secret
// value it sends is taken, by any tool.
func (g *Gateway) aiKeepsSecretsOut(who envChanger) bool {
	return who.ai && !g.teamSetting(model.TeamSettingAISecretValues)
}

// envRuntime is the environment's in-memory part: the agent's wake-up
// when there is something to write.
type envRuntime struct {
	mu sync.Mutex
	// work is closed and replaced when a save waits to be written.
	work chan struct{}
	// saveMu makes the saves of the environment one at a time, teamMu
	// those of the team's settings.
	saveMu, teamMu sync.Mutex
}

// signal closes *ch, waking its waiters, and makes a new one.
func (e *envRuntime) signal(ch *chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if *ch != nil {
		close(*ch)
	}
	*ch = make(chan struct{})
}

// waiter is *ch, made when there is none yet.
func (e *envRuntime) waiter(ch *chan struct{}) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if *ch == nil {
		*ch = make(chan struct{})
	}
	return *ch
}

// envEntry is one variable in a version's sealed set.
type envEntry struct {
	Value    string `json:"value"`
	Secret   bool   `json:"secret"`
	HasValue bool   `json:"has_value"`
}

// envName is one variable as a version's names_json keeps it: a plain
// value, never a secret's.
type envName struct {
	Secret   bool      `json:"secret"`
	Value    string    `json:"value,omitempty"`
	HasValue bool      `json:"has_value"`
	SetAt    time.Time `json:"set_at"`
	SetBy    string    `json:"set_by"`
}

// envNames is a version's names_json: its variables, and what it changed
// from the version before.
type envNames struct {
	Vars    map[string]envName `json:"vars"`
	Added   []string           `json:"added,omitempty"`
	Changed []string           `json:"changed,omitempty"`
	Removed []string           `json:"removed,omitempty"`
}

// envStaleError is a change made from an older version than the last:
// the answer is 409 {"error": "stale", "have": N} (env_api.go), and what
// says it in words.
type envStaleError struct {
	have int
	what string
}

func (e *envStaleError) Error() string { return "stale: " + e.what }

// staleEnv is a save of a component's environment made from an older
// saved version than have.
func staleEnv(have int) *envStaleError {
	return &envStaleError{have: have, what: fmt.Sprintf("the environment was changed since; it is at version %d now. Read it again and make the change from there (base_version %d).", have, have)}
}

// staleTeamSettings is the team's settings sent with an older version
// than have, or with other content at the same one.
func staleTeamSettings(have int) *envStaleError {
	return &envStaleError{have: have, what: fmt.Sprintf("the team's settings here are at version %d, newer than or different from the ones sent. Send the console's current settings with a higher version.", have)}
}

// envTarget is one built component of an app, with the names its plan
// keeps.
type envTarget struct {
	app       App
	tmpl      *templates.Template
	component string
	reserved  []string
}

// envAppTarget finds a's built component component ("" for its only
// one).
func (g *Gateway) envAppTarget(a App, component string) (envTarget, error) {
	switch {
	case gone(a) || a.State == "removing" || a.State == "removed":
		return envTarget{}, refuse(http.StatusConflict, "%s is removed, so it has no settings to change.", a.Name)
	case a.Template == "":
		return envTarget{}, refuse(http.StatusConflict, "%s is a ready-made app: its settings are on its page, not under Environment.", a.Name)
	}
	t, err := g.template(a.Template)
	if err != nil {
		return envTarget{}, err
	}
	var built []string
	for _, c := range t.BuiltComponents() {
		built = append(built, c.Name)
	}
	switch {
	case len(built) == 0:
		return envTarget{}, refuse(http.StatusConflict, "%s has no part built from its own code, so it has no settings of its own.", a.Name)
	case component == "" && len(built) > 1:
		return envTarget{}, refuse(http.StatusBadRequest, "%s has more than one built part (%s): say which with component.", a.Name, strings.Join(built, ", "))
	case component == "":
		component = built[0]
	case !slices.Contains(built, component):
		return envTarget{}, refuse(http.StatusBadRequest, "%s has no built part called %.40q; it has %s.", a.Name, component, strings.Join(built, ", "))
	}
	reserved := append(slices.Clone(model.EnvReservedNames), t.WiredEnvNames(component)...)
	slices.Sort(reserved)
	return envTarget{app: a, tmpl: t, component: component, reserved: slices.Compact(reserved)}, nil
}

// envTargetOf is envAppTarget for the app with id.
func (g *Gateway) envTargetOf(ctx context.Context, id, component string) (envTarget, error) {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return envTarget{}, err
	}
	return g.envAppTarget(a, component)
}

// needSecrets refuses when the gateway has no master key to seal with.
func (g *Gateway) needSecrets() error {
	if g.secrets == nil {
		return refuse(http.StatusServiceUnavailable, "this gateway has no master key, so it keeps no settings")
	}
	return nil
}

// envID is the id a version's set is sealed under.
func envID(app, component string, version int) string {
	return app + "/" + component + "/" + strconv.Itoa(version)
}

// openEnv opens a version's sealed set and reads its names.
func (g *Gateway) openEnv(v store.EnvVersion) (map[string]envEntry, envNames, error) {
	var names envNames
	if err := json.Unmarshal([]byte(v.NamesJSON), &names); err != nil {
		return nil, names, fmt.Errorf("version %d of %s's settings could not be read", v.Version, v.Component)
	}
	pt, err := g.secrets.OpenInternal(envSealPurpose, envID(v.App, v.Component, v.Version), v.Sealed)
	if err != nil {
		return nil, names, fmt.Errorf("version %d of %s's settings could not be opened with this master key", v.Version, v.Component)
	}
	defer clear(pt)
	set := map[string]envEntry{}
	if err := json.Unmarshal(pt, &set); err != nil {
		return nil, names, fmt.Errorf("version %d of %s's settings could not be read", v.Version, v.Component)
	}
	return set, names, nil
}

// savedEnv is the component's state and its saved set (empty before the
// first save).
func (g *Gateway) savedEnv(t envTarget) (store.EnvState, map[string]envEntry, envNames, error) {
	st, err := g.store.GetEnvState(t.app.ID, t.component)
	if err != nil {
		return st, nil, envNames{}, err
	}
	if st.SavedVersion == 0 {
		return st, map[string]envEntry{}, envNames{Vars: map[string]envName{}}, nil
	}
	v, err := g.store.GetEnvVersion(t.app.ID, t.component, st.SavedVersion)
	if err != nil {
		return st, nil, envNames{}, err
	}
	set, names, err := g.openEnv(v)
	return st, set, names, err
}

// envAt is component t's set at version v; version 0 is none.
func (g *Gateway) envAt(t envTarget, v int) (map[string]envEntry, envNames, error) {
	if v == 0 {
		return map[string]envEntry{}, envNames{Vars: map[string]envName{}}, nil
	}
	ver, err := g.store.GetEnvVersion(t.app.ID, t.component, v)
	if err != nil {
		return nil, envNames{}, err
	}
	return g.openEnv(ver)
}

// withWaiting is env, the answer to a save, saying when a change to the
// settings still waits and the save, gone live at once, doesn't include
// it.
func (g *Gateway) withWaiting(ctx context.Context, t envTarget, env AppEnv) AppEnv {
	if env.Change != nil || g.callerHeld(ctx) {
		return env
	}
	if w := g.envWaitingChange(t); w != nil {
		env.Waiting, env.WaitingChange = model.EnvWaitingWords(w.Change), w.Change
	}
	return env
}

// envValues are the values a set writes to the Secret: every variable
// that has one.
func envValues(set map[string]envEntry) map[string]string {
	out := map[string]string{}
	for n, e := range set {
		if e.HasValue {
			out[n] = e.Value
		}
	}
	return out
}

// envStateOf is where a component stands, in model.EnvState* words, with
// the sentence of a problem. vars is how many variables it has.
func envStateOf(st store.EnvState, vars int, now time.Time) (string, string) {
	switch {
	case st.SavedVersion == 0:
		return model.EnvStateOK, ""
	case st.Failures >= model.EnvProblemAfter:
		return model.EnvStateProblem, "The settings could not be written on the server (" + strings.TrimSuffix(st.Problem, ".") + "). Your app keeps running with the ones it has."
	case st.WrittenVersion != st.ReleasedVersion || !st.ReadChecked:
		return model.EnvStateWriting, ""
	case vars == 0 || st.ReadOK:
		return model.EnvStateOK, ""
	case !st.WiredAt.IsZero() && now.Sub(st.WiredAt) < model.EnvWireGrace:
		// The line that loads them is committed and on its way.
		return model.EnvStateWriting, ""
	}
	// An older install whose deploy file has no line for them: adding it
	// is the person's call (env/wire), as it restarts the app.
	return model.EnvStateNotRead, "This app's deploy file doesn't load these settings, so it starts without them. Add the line that loads them under Environment. " + EnvWireNotice
}

// envAnswer is the component's environment as read: never a secret's
// value; with plain false, no plain value either (an observer key).
func (g *Gateway) envAnswer(t envTarget, st store.EnvState, names envNames, plain bool) AppEnv {
	out := AppEnv{App: t.app.ID, Component: t.component, Vars: []EnvVar{}, Reserved: t.reserved,
		SavedVersion: st.SavedVersion, WrittenVersion: st.WrittenVersion, RestartedVersion: st.RestartedVersion, ReadOK: st.ReadOK}
	for _, n := range slices.Sorted(maps.Keys(names.Vars)) {
		v := names.Vars[n]
		ev := EnvVar{Name: n, Secret: v.Secret, HasValue: v.HasValue, SetAt: v.SetAt, SetBy: v.SetBy}
		if !v.Secret && plain {
			ev.Value = v.Value
		}
		out.Vars = append(out.Vars, ev)
	}
	out.State, out.Problem = envStateOf(st, len(names.Vars), g.now())
	out.ReleasedVersion = st.ReleasedVersion
	if st.SavedVersion > st.ReleasedVersion {
		out.Change = g.envWaitingChange(t)
	}
	return out
}

// envWaitingChange is the open change that puts the newest saved version
// of t live, or nil.
func (g *Gateway) envWaitingChange(t envTarget) *model.ChangeAnswer {
	open, err := g.store.ListChanges(store.ChangeFilter{AppID: t.app.ID, Open: true})
	if err != nil {
		return nil
	}
	for _, ch := range open {
		if r := model.ReleaseOf(ch); ch.Kind == model.ChangeKindSettings && r.EnvVersion > 0 && r.EnvComponent == t.component {
			a := model.AnswerOf(ch)
			return &a
		}
	}
	return nil
}

// envChangeSummary is the summary of the change a save waits in: which
// names it adds, changes and removes, never a value.
func envChangeSummary(t envTarget, names envNames, version int) string {
	what := t.app.Name
	if t.component != "" {
		what += " (" + t.component + ")"
	}
	s := fmt.Sprintf("Put version %d of the settings of %s live", version, what)
	var parts []string
	for _, p := range []struct {
		verb string
		list []string
	}{{"adds", names.Added}, {"changes", names.Changed}, {"removes", names.Removed}} {
		if len(p.list) > 0 {
			parts = append(parts, p.verb+" "+strings.Join(p.list, ", "))
		}
	}
	if len(parts) > 0 {
		s += ": " + strings.Join(parts, "; ")
	}
	return clipRunes(s+".", model.MaxChangeSummary)
}

// clipRunes is s cut to at most n characters.
func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// AppEnv reads one built component's environment.
func (g *Gateway) AppEnv(ctx context.Context, id, component string, plain bool) (AppEnv, error) {
	if err := g.needSecrets(); err != nil {
		return AppEnv{}, err
	}
	t, err := g.envTargetOf(ctx, id, component)
	if err != nil {
		return AppEnv{}, err
	}
	return g.readEnv(t, plain)
}

func (g *Gateway) readEnv(t envTarget, plain bool) (AppEnv, error) {
	st, _, names, err := g.savedEnv(t)
	if err != nil {
		return AppEnv{}, asServerError("the settings of "+t.app.Name+" could not be read", err)
	}
	return g.envAnswer(t, st, names, plain), nil
}

// envChanger is who makes a change: the key, the person or AI it is
// recorded as made by, and whether it is an AI (whose secret values the
// team setting may refuse).
type envChanger struct {
	key string
	by  string
	ai  bool
}

// envBy is who a change is recorded as made by: the console's person
// (requested_by) for an operator key, else the key itself.
func envBy(key Key, requestedBy string) string {
	requestedBy = strings.TrimSpace(requestedBy)
	if key.IsOperator() && requestedBy != "" && utf8.RuneCountInString(requestedBy) <= maxRequestedBy {
		return requestedBy
	}
	return key.Name
}

// PatchAppEnv saves a change to a component's environment as a new
// version and wakes the agent to write it.
func (g *Gateway) PatchAppEnv(ctx context.Context, who envChanger, id, component string, p EnvPatch) (AppEnv, error) {
	if err := g.needSecrets(); err != nil {
		return AppEnv{}, err
	}
	t, err := g.envTargetOf(ctx, id, component)
	if err != nil {
		return AppEnv{}, err
	}
	if len(p.Set) == 0 && len(p.Remove) == 0 {
		return AppEnv{}, refuse(http.StatusBadRequest, "Nothing to change: give variables to set or names to remove.")
	}
	if len(p.Set) > model.EnvMaxVars || len(p.Remove) > model.EnvMaxVars {
		return AppEnv{}, refuse(http.StatusBadRequest, "A change may set or remove at most %d variables; a part has no more than that.", model.EnvMaxVars)
	}
	if err := checkEnvNote(p.Note); err != nil {
		return AppEnv{}, err
	}
	aiKeepsOut := g.aiKeepsSecretsOut(who)
	err = g.saveEnvChange(ctx, who, t, func(st store.EnvState, cur map[string]envEntry, names envNames) (map[string]envEntry, envNames, string, error) {
		if aiKeepsOut && aiSendsSecret(p, cur) {
			return nil, envNames{}, "", refuse(http.StatusBadRequest, "%s", EnvAISecretRefusal)
		}
		if p.BaseVersion != st.SavedVersion {
			return nil, envNames{}, "", staleEnv(st.SavedVersion)
		}
		next, nextNames, err := applyEnvPatch(t, cur, names, p, who.by, g.now())
		return next, nextNames, p.Note, err
	})
	if err != nil {
		return AppEnv{}, err
	}
	env, err := g.readEnv(t, true)
	return g.withWaiting(ctx, t, env), err
}

// envChange makes the next set from the saved one: the set, its names
// and the version's note.
type envChange func(st store.EnvState, cur map[string]envEntry, names envNames) (map[string]envEntry, envNames, string, error)

// saveEnvChange saves the set change makes from the saved one, one save
// at a time. A save never touches the deploy files (env_wire.go).
func (g *Gateway) saveEnvChange(ctx context.Context, who envChanger, t envTarget, change envChange) error {
	g.env.saveMu.Lock()
	defer g.env.saveMu.Unlock()
	st, cur, names, err := g.savedEnv(t)
	if err != nil {
		return asServerError("the settings of "+t.app.Name+" could not be read", err)
	}
	if !g.callerHeld(ctx) && st.SavedVersion > st.ReleasedVersion {
		// A save that goes live at once is made on what is live: a newer
		// version that waits for its change is never put live under it.
		if cur, names, err = g.envAt(t, st.ReleasedVersion); err != nil {
			return asServerError("the settings of "+t.app.Name+" could not be read", err)
		}
	}
	next, nextNames, note, err := change(st, cur, names)
	if err != nil {
		return err
	}
	_, err = g.saveEnv(ctx, who, t, st.SavedVersion, next, nextNames, note)
	return err
}

// aiSendsSecret says p, from an AI while the team keeps secret values out
// of AI chats, would bring a secret value in: a value for a variable that
// is secret after the change, that has a secret's name (whatever flag is
// sent: marking it plain is no way in), or that is a secret now; or an
// existing secret turned plain. A secret's name with no value is let
// through.
func aiSendsSecret(p EnvPatch, cur map[string]envEntry) bool {
	for n, ch := range p.Set {
		old, had := cur[n]
		if had && old.Secret && ch.Secret != nil && !*ch.Secret {
			return true
		}
		if ch.Value != nil && (envSecretAfter(n, ch, cur) || model.IsSecretName(n) || (had && old.Secret)) {
			return true
		}
	}
	return false
}

// envSecretAfter is whether variable n is secret once ch is applied to
// set: the flag sent, else the one it has, else its name's default.
func envSecretAfter(n string, ch EnvChange, set map[string]envEntry) bool {
	if ch.Secret != nil {
		return *ch.Secret
	}
	if e, ok := set[n]; ok {
		return e.Secret
	}
	return model.IsSecretName(n)
}

func checkEnvNote(note string) error {
	if utf8.RuneCountInString(note) > maxEnvNote || !utf8.ValidString(note) || strings.ContainsRune(note, 0) {
		return refuse(http.StatusBadRequest, "The note is at most %d characters of text.", maxEnvNote)
	}
	return nil
}

// checkEnvValue refuses a value a variable may not have, naming it.
func checkEnvValue(name, v string) error {
	switch {
	case len(v) > model.EnvMaxValueBytes:
		return refuse(http.StatusBadRequest, "%s's value is too long: a value is at most %d KiB.", model.EnvShownName(name), model.EnvMaxValueBytes>>10)
	case !utf8.ValidString(v) || strings.ContainsRune(v, 0):
		return refuse(http.StatusBadRequest, "%s's value holds characters a setting can't (a NUL, or text that isn't UTF-8).", model.EnvShownName(name))
	}
	return nil
}

// applyEnvPatch applies p to the set cur (with its names) and checks the
// result: every refusal is a sentence naming the variable.
func applyEnvPatch(t envTarget, cur map[string]envEntry, names envNames, p EnvPatch, by string, now time.Time) (map[string]envEntry, envNames, error) {
	next := maps.Clone(cur)
	out := envNames{Vars: maps.Clone(names.Vars)}
	if out.Vars == nil {
		out.Vars = map[string]envName{}
	}
	remove := map[string]bool{}
	for _, n := range p.Remove {
		remove[n] = true
	}
	for _, n := range slices.Sorted(maps.Keys(p.Set)) {
		ch := p.Set[n]
		if problem := model.EnvNameProblem(n, t.reserved); problem != "" {
			return nil, envNames{}, refuse(http.StatusBadRequest, "%s", problem)
		}
		if remove[n] {
			return nil, envNames{}, refuse(http.StatusBadRequest, "%s is both set and removed; give it once.", model.EnvShownName(n))
		}
		old, had := cur[n]
		secret := envSecretAfter(n, ch, cur)
		e := envEntry{Secret: secret}
		switch {
		case ch.Value != nil:
			if err := checkEnvValue(n, *ch.Value); err != nil {
				return nil, envNames{}, err
			}
			e.Value, e.HasValue = *ch.Value, true
		case had && old.Secret && !secret:
			return nil, envNames{}, refuse(http.StatusBadRequest, "%s is secret; to make it plain, give its value too.", model.EnvShownName(n))
		case had:
			e.Value, e.HasValue = old.Value, old.HasValue
		case !secret:
			return nil, envNames{}, refuse(http.StatusBadRequest, "Give %s a value.", model.EnvShownName(n))
		}
		if had && old == e {
			continue
		}
		next[n] = e
		nm := envName{Secret: e.Secret, HasValue: e.HasValue, SetAt: now, SetBy: by}
		if !e.Secret {
			nm.Value = e.Value
		}
		out.Vars[n] = nm
		if had {
			out.Changed = append(out.Changed, n)
		} else {
			out.Added = append(out.Added, n)
		}
	}
	for _, n := range slices.Sorted(maps.Keys(remove)) {
		if _, ok := cur[n]; !ok {
			return nil, envNames{}, refuse(http.StatusBadRequest, "%s isn't set, so it can't be removed.", model.EnvShownName(n))
		}
		delete(next, n)
		delete(out.Vars, n)
		out.Removed = append(out.Removed, n)
	}
	if len(next) > model.EnvMaxVars {
		return nil, envNames{}, refuse(http.StatusBadRequest, "A part may have at most %d variables; this change would make %d.", model.EnvMaxVars, len(next))
	}
	total := 0
	for n, e := range next {
		total += len(n) + len(e.Value)
	}
	if total > model.EnvMaxSetBytes {
		return nil, envNames{}, refuse(http.StatusBadRequest, "The variables come to more than %d KiB together; keep large values elsewhere.", model.EnvMaxSetBytes>>10)
	}
	if len(out.Added)+len(out.Changed)+len(out.Removed) == 0 {
		return nil, envNames{}, refuse(http.StatusBadRequest, "Nothing changed: every variable already has that value.")
	}
	return next, out, nil
}

// saveEnv seals set as the version after base, audits the change by name
// and wakes the agent. It returns the new version.
func (g *Gateway) saveEnv(ctx context.Context, who envChanger, t envTarget, base int, set map[string]envEntry, names envNames, note string) (int, error) {
	plain, err := json.Marshal(set)
	if err != nil {
		return 0, err
	}
	defer clear(plain)
	nj, err := json.Marshal(names)
	if err != nil {
		return 0, err
	}
	v := &store.EnvVersion{App: t.app.ID, Component: t.component, CreatedAt: g.now(), CreatedBy: who.by, Note: strings.TrimSpace(note),
		NamesJSON: string(nj), MAC: model.EnvMAC(g.secrets.envMACKey, envValues(set))}
	// The version is the one after base; AppendEnvVersion refuses it if
	// another save came first (saveMu keeps that from happening here).
	if v.Sealed, err = g.secrets.SealInternal(envSealPurpose, envID(t.app.ID, t.component, base+1), plain); err != nil {
		return 0, err
	}
	err = g.store.AppendEnvVersion(v, base, model.EnvKeepVersions)
	var stale *store.StaleError
	if errors.As(err, &stale) {
		return 0, staleEnv(stale.Have)
	}
	if err != nil {
		return 0, asServerError("the settings of "+t.app.Name+" could not be saved", err)
	}
	// A key's or a token's save waits for its change (H9): the agent
	// writes only the released version. The operator's and the console's
	// go out at once, as before.
	if g.callerHeld(ctx) {
		if _, err := g.openToolChange(ctx, model.ChangeKindSettings, t.app, envChangeSummary(t, names, v.Version),
			model.ChangeRelease{EnvComponent: t.component, EnvVersion: v.Version}); err != nil {
			return 0, err
		}
	} else if _, err := g.store.SetEnvReleased(t.app.ID, t.component, v.Version); err != nil {
		return 0, asServerError("the settings of "+t.app.Name+" could not be saved", err)
	}
	summary, _ := json.Marshal(map[string]any{"app": t.app.ID, "name": t.app.Name, "component": t.component, "version": v.Version,
		"added": names.Added, "changed": names.Changed, "removed": names.Removed, "by": who.by})
	g.audit(ctx, who.key, EnvSetTool, string(summary), StatusOK, "")
	g.appLog(g.sleepLog(), "env", t.app).InfoContext(ctx, "env: saved a new version", "component", t.component, "version", v.Version,
		"added", len(names.Added), "changed", len(names.Changed), "removed", len(names.Removed), "by", who.by)
	g.env.signal(&g.env.work)
	return v.Version, nil
}

// AppEnvVersions is a component's kept history, newest first: who, when
// and which names, never a value.
func (g *Gateway) AppEnvVersions(ctx context.Context, id, component string) ([]EnvVersion, error) {
	t, err := g.envTargetOf(ctx, id, component)
	if err != nil {
		return nil, err
	}
	list, err := g.store.ListEnvVersions(t.app.ID, t.component)
	if err != nil {
		return nil, asServerError("the history of "+t.app.Name+"'s settings could not be read", err)
	}
	out := []EnvVersion{}
	for _, v := range list {
		var names envNames
		_ = json.Unmarshal([]byte(v.NamesJSON), &names)
		out = append(out, EnvVersion{Version: v.Version, CreatedAt: v.CreatedAt, CreatedBy: v.CreatedBy, Note: v.Note,
			Added: names.Added, Changed: names.Changed, Removed: names.Removed})
	}
	return out, nil
}

// UseAppEnvVersion saves an earlier version's set again, as a new
// version: the history stays one line.
func (g *Gateway) UseAppEnvVersion(ctx context.Context, who envChanger, id, component string, version int) (AppEnv, error) {
	if err := g.needSecrets(); err != nil {
		return AppEnv{}, err
	}
	t, err := g.envTargetOf(ctx, id, component)
	if err != nil {
		return AppEnv{}, err
	}
	err = g.saveEnvChange(ctx, who, t, func(st store.EnvState, cur map[string]envEntry, names envNames) (map[string]envEntry, envNames, string, error) {
		if version == st.SavedVersion {
			return nil, envNames{}, "", refuse(http.StatusBadRequest, "Version %d is the one in use already.", version)
		}
		old, err := g.store.GetEnvVersion(t.app.ID, t.component, version)
		if errors.Is(err, store.ErrNotFound) {
			return nil, envNames{}, "", refuse(http.StatusNotFound, "Version %d of %s's settings isn't kept; only the last %d are.", version, t.app.Name, model.EnvKeepVersions)
		}
		if err != nil {
			return nil, envNames{}, "", asServerError("the history of "+t.app.Name+"'s settings could not be read", err)
		}
		set, oldNames, err := g.openEnv(old)
		if err != nil {
			return nil, envNames{}, "", asServerError("the settings of "+t.app.Name+" could not be read", err)
		}
		// A name the template's plan, or Hatchyard, has taken since that
		// version can't come back.
		for _, n := range slices.Sorted(maps.Keys(set)) {
			if problem := model.EnvNameProblem(n, t.reserved); problem != "" {
				return nil, envNames{}, "", refuse(http.StatusBadRequest, "Version %d can't be used again: %s", version, problem)
			}
		}
		next := envNames{Vars: map[string]envName{}}
		for n, e := range set {
			if c, ok := cur[n]; ok && c == e {
				next.Vars[n] = names.Vars[n]
				continue
			}
			nm := oldNames.Vars[n]
			nm.SetAt, nm.SetBy = g.now(), who.by
			next.Vars[n] = nm
			if _, ok := cur[n]; ok {
				next.Changed = append(next.Changed, n)
			} else {
				next.Added = append(next.Added, n)
			}
		}
		for n := range cur {
			if _, ok := set[n]; !ok {
				next.Removed = append(next.Removed, n)
			}
		}
		sort.Strings(next.Added)
		sort.Strings(next.Changed)
		sort.Strings(next.Removed)
		return set, next, fmt.Sprintf("Version %d used again.", version), nil
	})
	if err != nil {
		return AppEnv{}, err
	}
	env, err := g.readEnv(t, true)
	return g.withWaiting(ctx, t, env), err
}

// --- the agent's side ---

// EnvWork is every component with variables of an app on the box, for
// the agent, and whether a save waits to be written. With wait, it holds
// until one does, wait passes, or ctx ends.
func (g *Gateway) EnvWork(ctx context.Context, wait time.Duration) (EnvWork, error) {
	if err := g.needSecrets(); err != nil {
		return EnvWork{}, err
	}
	timer := time.NewTimer(min(wait, model.EnvAgentWait))
	defer timer.Stop()
	for {
		woken := g.env.waiter(&g.env.work)
		w, err := g.envWork(ctx)
		if err != nil || w.Pending || wait <= 0 {
			return w, err
		}
		select {
		case <-woken:
		case <-timer.C:
			return w, nil
		case <-ctx.Done():
			return w, nil
		}
	}
}

func (g *Gateway) envWork(ctx context.Context) (EnvWork, error) {
	states, err := g.store.ListEnvStates()
	if err != nil {
		return EnvWork{}, asServerError("the settings could not be read", err)
	}
	w := EnvWork{MACKey: hex.EncodeToString(g.secrets.envMACKey), Items: []EnvWorkItem{}}
	apps := map[string]App{}
	for _, st := range states {
		a, ok := apps[st.App]
		if !ok {
			a, err = g.GetApp(ctx, st.App)
			if isNotFound(err) {
				continue
			}
			if err != nil {
				return EnvWork{}, asServerError("the apps could not be read", err)
			}
			apps[st.App] = a
		}
		// Only an app whose namespace is on the box: a removed one's
		// versions stay, and are written again if it comes back.
		if !a.Placed || a.State == "removed" || a.State == "removing" {
			continue
		}
		// The agent writes the released version: a newer saved one waits
		// for its change (SavedVersion is what the agent is to write).
		w.Items = append(w.Items, EnvWorkItem{App: a.ID, Namespace: a.Namespace, Component: st.Component,
			SavedVersion: st.ReleasedVersion, WrittenVersion: st.WrittenVersion, WrittenMAC: st.WrittenMAC})
		if st.ReleasedVersion != st.WrittenVersion {
			w.Pending = true
		}
	}
	return w, nil
}

// AppEnvValues is one kept version of a component, as the agent writes
// it: the values and their mac.
func (g *Gateway) AppEnvValues(ctx context.Context, id, component string, version int) (EnvValues, error) {
	if err := g.needSecrets(); err != nil {
		return EnvValues{}, err
	}
	v, err := g.store.GetEnvVersion(id, component, version)
	if errors.Is(err, store.ErrNotFound) {
		return EnvValues{}, refuse(http.StatusNotFound, "version %d of %s's settings is not kept", version, component)
	}
	if err != nil {
		return EnvValues{}, asServerError("the settings could not be read", err)
	}
	set, _, err := g.openEnv(v)
	if err != nil {
		return EnvValues{}, asServerError("the settings could not be read", err)
	}
	return EnvValues{Version: v.Version, Vars: envValues(set), MAC: v.MAC}, nil
}

// ReportAppEnv records what the agent wrote or found for one component.
func (g *Gateway) ReportAppEnv(ctx context.Context, keyName, id string, r EnvReport) error {
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return err
	}
	st, err := g.store.GetEnvState(a.ID, r.Component)
	if err != nil {
		return asServerError("the settings could not be read", err)
	}
	if st.SavedVersion == 0 {
		return refuse(http.StatusNotFound, "%s has no settings for %.40q", a.Name, r.Component)
	}
	log := g.appLog(g.sleepLog(), "env", a)
	switch {
	case r.Problem != "":
		n, err := g.store.SetEnvFailed(a.ID, r.Component, capText(r.Problem, maxMessage))
		if err != nil {
			return asServerError("the report could not be saved", err)
		}
		log.WarnContext(ctx, "env: the agent could not write the settings", "component", r.Component, "failures", n, "problem", capText(r.Problem, maxMessage))
	case r.WrittenVersion < st.WrittenVersion:
		// A report older than one already taken: the later one stands.
		return nil
	case r.WrittenVersion == st.WrittenVersion && !r.Rewrote:
		if r.ReadProblem != "" {
			log.WarnContext(ctx, "env: the agent could not read whether the app loads its settings", "component", r.Component, "problem", capText(r.ReadProblem, maxMessage))
			return nil
		}
		if err := g.store.SetEnvRead(a.ID, r.Component, r.ReadOK); err != nil {
			return asServerError("the report could not be saved", err)
		}
	default:
		v, err := g.store.GetEnvVersion(a.ID, r.Component, r.WrittenVersion)
		if err != nil || v.MAC != r.MAC {
			return refuse(http.StatusBadRequest, "the report names a version of %s's settings this gateway did not save", r.Component)
		}
		readOK := &r.ReadOK
		if r.ReadProblem != "" {
			readOK = nil
			log.WarnContext(ctx, "env: the agent could not read whether the app loads its settings", "component", r.Component, "problem", capText(r.ReadProblem, maxMessage))
		}
		if err := g.store.SetEnvWritten(a.ID, r.Component, r.WrittenVersion, r.MAC, g.now(), readOK); err != nil {
			return asServerError("the report could not be saved", err)
		}
		if r.Rewrote {
			log.WarnContext(ctx, "env: the agent found the settings' Secret missing or changed and wrote it again", "component", r.Component, "version", r.WrittenVersion)
		} else {
			log.InfoContext(ctx, "env: the agent wrote the settings", "component", r.Component, "version", r.WrittenVersion)
		}
	}
	return nil
}

// envWrittenNow is, for each component of a, the version written to its
// Secret now: read just before a restart or a start, it is what the new
// pods load. A version the agent writes after that is not (nil when it
// cannot be read: then nothing is recorded).
func (g *Gateway) envWrittenNow(ctx context.Context, a App) map[string]int {
	written, err := g.store.EnvWritten(a.ID)
	if err != nil {
		g.appLog(g.sleepLog(), "env", a).WarnContext(ctx, "env: the settings version a restart uses could not be read", "err", err.Error())
		return nil
	}
	return written
}

// noteRestart records that a restart or a start of a used, for each
// component, the version envWrittenNow read before it.
func (g *Gateway) noteRestart(ctx context.Context, a App, written map[string]int) {
	if len(written) == 0 {
		return
	}
	if err := g.store.SetEnvRestarted(a.ID, written); err != nil {
		g.appLog(g.sleepLog(), "env", a).WarnContext(ctx, "env: the restart's settings version could not be recorded", "err", err.Error())
	}
}

// --- team settings ---

// TeamSettings is the team's settings the gateway holds: as the console
// last sent them, or every setting at its default (deny) when it never
// has.
func (g *Gateway) TeamSettings() (TeamSettings, error) {
	v, h, js, ok, err := g.store.TeamSettings()
	if err != nil {
		return TeamSettings{}, asServerError("the team's settings could not be read", err)
	}
	out := TeamSettings{Version: v, ContentHash: h, Settings: maps.Clone(model.TeamSettingDefaults)}
	if !ok {
		return out, nil
	}
	var got map[string]bool
	if err := json.Unmarshal([]byte(js), &got); err != nil {
		return TeamSettings{}, asServerError("the team's settings could not be read", err)
	}
	for k, v := range got {
		if _, known := out.Settings[k]; known {
			out.Settings[k] = v
		}
	}
	return out, nil
}

// teamSetting is one team setting in force; its default (deny) when it
// cannot be read.
func (g *Gateway) teamSetting(name string) bool {
	s, err := g.TeamSettings()
	if err != nil {
		return model.TeamSettingDefaults[name]
	}
	return s.Settings[name]
}

// maxContentHash is the longest content hash the console may send.
const maxContentHash = 128

// PutTeamSettings takes the team's settings from the console, whole: a
// version below the one held, or the same with other content, is stale;
// the same version and content changes nothing.
func (g *Gateway) PutTeamSettings(ctx context.Context, keyName string, in TeamSettings) (TeamSettings, error) {
	for k := range in.Settings {
		if _, known := model.TeamSettingDefaults[k]; !known {
			return TeamSettings{}, refuse(http.StatusBadRequest, "there is no team setting called %.40q", k)
		}
	}
	if in.Version < 1 {
		return TeamSettings{}, refuse(http.StatusBadRequest, "the version must be 1 or more")
	}
	if in.ContentHash == "" || len(in.ContentHash) > maxContentHash {
		return TeamSettings{}, refuse(http.StatusBadRequest, "content_hash must be the settings' hash, at most %d characters", maxContentHash)
	}
	g.env.teamMu.Lock()
	defer g.env.teamMu.Unlock()
	cur, err := g.TeamSettings()
	if err != nil {
		return TeamSettings{}, err
	}
	if cur.Version > 0 {
		switch {
		case in.Version == cur.Version && in.ContentHash == cur.ContentHash:
			return cur, nil
		case in.Version <= cur.Version:
			return TeamSettings{}, staleTeamSettings(cur.Version)
		}
	}
	full := maps.Clone(model.TeamSettingDefaults)
	maps.Copy(full, in.Settings)
	js, err := json.Marshal(full)
	if err != nil {
		return TeamSettings{}, err
	}
	if err := g.store.PutTeamSettings(in.Version, in.ContentHash, string(js), g.now()); err != nil {
		return TeamSettings{}, asServerError("the team's settings could not be saved", err)
	}
	summary, _ := json.Marshal(map[string]any{"version": in.Version, "settings": full})
	g.audit(ctx, keyName, teamSettingsAudit, string(summary), StatusOK, "")
	return TeamSettings{Version: in.Version, ContentHash: in.ContentHash, Settings: full}, nil
}
