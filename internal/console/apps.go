package console

// Apps from community recipes (engine spec T10, with the parts of T9 and
// T12 the install flow needs): the marketplace's recipe cards, the install
// form, the app pages, and binding credentials from the team vault.
//
// Credential values only ever travel one way: the vault resolves them in
// the console and the console PUTs them to the stack's gateway
// (/api/apps/{id}/secrets/<need>.<field>), which never gives one back to an
// operator key. No page, error or log line carries a value.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/vault"
)

const (
	// appRequests is how many of an app's recent requests its page shows.
	appRequests = 8
	// maxApps caps the app rows a page draws, whatever a gateway sends.
	maxApps = 100
)

// appRef is the vault's reference for an app: the console's install row
// and the gateway's app id, so a binding names exactly one app on one stack.
func appRef(installID, appID string) string { return "install/" + installID + "/app/" + appID }

// parseAppRef splits an app reference made by appRef.
func parseAppRef(ref string) (installID, appID string, ok bool) {
	rest, ok := strings.CutPrefix(ref, "install/")
	if !ok {
		return "", "", false
	}
	installID, appID, ok = strings.Cut(rest, "/app/")
	return installID, appID, ok && isInstallID(installID) && isInstallID(appID)
}

// secretSettingRe marks a recipe setting whose value is a secret by its
// name or variable: the form asks for it in a password field, and pages
// say only whether it is set.
var secretSettingRe = regexp.MustCompile(`(?i)(password|passwd|secret|token|api_?key|private_?key)`)

func secretSetting(name string, c recipes.ConfigItem) bool {
	return secretSettingRe.MatchString(name) || secretSettingRe.MatchString(c.Env)
}

// hostShownRe is a host name the console turns into a link.
var hostShownRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// canDeploy reports whether the signed-in member may install, change or
// remove apps: admins and developers (spec 3.2).
func canDeploy(r *http.Request) bool {
	m := stateOf(r).member
	return m != nil && (m.Role == RoleAdmin || m.Role == RoleDeveloper)
}

func (s *Server) deployRefused(w http.ResponseWriter) {
	s.message(w, http.StatusForbidden, "Only admins and developers can do this",
		"Only admins and developers of your team can install, change or remove apps. Ask one of them, or ask a team admin to change your role.")
}

// --- rows the pages draw ---

type sizeRow struct {
	Name    string
	CPU     string
	Memory  string
	Storage string
	Checked bool
}

// recipeRow is a recipe on the marketplace and the install form.
type recipeRow struct {
	Name     string
	Title    string
	Version  string
	Summary  string
	Category string
	Sizes    []sizeRow
	Needs    []string
	Requires []string
	Root     bool
}

// appRow is an app as the pages draw it. It has no value field.
type appRow struct {
	ID          string
	Name        string
	Recipe      string
	RecipeTitle string
	State       string
	Message     string
	URLs        []string
	Size        string
	SizeNote    string
	Created     string
	Updated     string
	Settings    []settingRow
	Creds       []appCredRow
	DataKept    bool
	CanForget   bool
	Waiting     []string // needs whose credential waits for its owner
}

type settingRow struct {
	Name   string
	Value  string
	Secret bool
}

type appCredRow struct {
	Need      string
	TypeTitle string
	Label     string
	State     string
}

// configField is one recipe setting on the install form.
type configField struct {
	Name     string
	Input    string // the form field: config.<name>, or secret.<name>
	Type     string
	Describe string
	Value    string
	Secret   bool
	Checked  bool
	Values   []string
	Min      string
	Max      string
}

// needField is one credential need on a form: a select of the
// credentials the member may bind, and of those they may only ask for.
type needField struct {
	As        string
	Input     string // cred.<as>
	Type      string
	TypeTitle string
	Optional  bool
	Choices   []credChoice
	Asks      []credChoice
	AddLink   string
	Blocked   bool
}

type credChoice struct {
	Value    string
	Label    string
	Selected bool
}

func cpuText(q string) string {
	if v, ok := strings.CutSuffix(q, "m"); ok {
		switch v {
		case "250":
			return "0.25 CPU"
		case "500":
			return "0.5 CPU"
		case "750":
			return "0.75 CPU"
		}
		return q + " CPU"
	}
	return q + " CPU"
}

func quantityText(q string) string {
	for _, u := range []string{"Gi", "Mi", "Ti"} {
		if v, ok := strings.CutSuffix(q, u); ok {
			return v + " " + strings.TrimSuffix(u, "i") + "B"
		}
	}
	return q
}

func sizeRowsOf(rec *recipes.Recipe, checked string) []sizeRow {
	var out []sizeRow
	for _, n := range recipes.SizeNames {
		sz, ok := rec.Sizes[n]
		if !ok {
			continue
		}
		row := sizeRow{Name: n, CPU: cpuText(sz.CPU), Memory: quantityText(sz.Memory), Checked: n == checked}
		if sz.Storage != "" {
			row.Storage = quantityText(sz.Storage)
		}
		out = append(out, row)
	}
	return out
}

func (s *Server) typeTitle(typ string) string {
	if t, ok := s.vault.Types().Get(typ); ok {
		return t.Title
	}
	return typ
}

func (s *Server) recipeTitle(name string) string {
	if r, ok := s.recipes[name]; ok && r.Title != "" {
		return r.Title
	}
	return name
}

func (s *Server) recipeRowOf(rec *recipes.Recipe, size string) recipeRow {
	row := recipeRow{Name: rec.Name, Title: rec.Title, Version: rec.Version, Summary: rec.Summary, Category: rec.Category,
		Sizes: sizeRowsOf(rec, size), Root: rec.RunsAsRoot()}
	if row.Title == "" {
		row.Title = rec.Name
	}
	for _, n := range rec.Needs {
		t := s.typeTitle(n.Type)
		if n.Optional {
			t += " (optional)"
		}
		row.Needs = append(row.Needs, t)
	}
	for _, q := range rec.Requires {
		row.Requires = append(row.Requires, s.recipeTitle(q.Recipe))
	}
	return row
}

// recipeRows is the embedded catalog, by title.
func (s *Server) recipeRows() []recipeRow {
	var out []recipeRow
	for _, n := range s.recipeNames {
		out = append(out, s.recipeRowOf(s.recipes[n], ""))
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Title) < strings.ToLower(out[j].Title) })
	return out
}

// appURLs are the app's addresses, only for host names that look right.
func appURLs(a gateway.App) []string {
	var out []string
	for _, h := range a.Hosts {
		if len(h) <= 253 && hostShownRe.MatchString(h) {
			out = append(out, "https://"+h)
		}
	}
	return out
}

func (s *Server) appRowOf(a gateway.App) appRow {
	row := appRow{ID: a.ID, Name: shorten(a.Name), Recipe: shorten(a.Recipe), RecipeTitle: shorten(s.recipeTitle(a.Recipe)),
		State: shorten(a.State), Message: shorten(a.Message), URLs: appURLs(a), Size: shorten(a.Size),
		Created: day(a.CreatedAt), Updated: day(a.UpdatedAt), DataKept: a.DataKept}
	if !isInstallID(a.ID) {
		row.ID = ""
	}
	if rec, ok := s.recipes[a.Recipe]; ok {
		if sz, ok := rec.Sizes[a.Size]; ok {
			row.SizeNote = cpuText(sz.CPU) + ", " + quantityText(sz.Memory) + " memory"
			if sz.Storage != "" {
				row.SizeNote += ", " + quantityText(sz.Storage) + " disk"
			}
		}
		for _, k := range rec.ConfigOrder {
			c := rec.Config[k]
			v, set := a.Config[k]
			sr := settingRow{Name: k, Secret: secretSetting(k, c)}
			switch {
			case sr.Secret && set && v != "":
				sr.Value = "set"
			case sr.Secret:
				sr.Value = "not set"
			case set:
				sr.Value = shorten(v)
			case c.Default != nil:
				sr.Value = shorten(*c.Default) + " (default)"
			default:
				sr.Value = "not set"
			}
			row.Settings = append(row.Settings, sr)
		}
	}
	switch {
	case a.State == "new", a.State == "removed" && !a.DataKept, a.State == "failed" && !a.Placed:
		row.CanForget = true
	}
	return row
}

// --- loading an app ---

// appGateway opens the install's gateway client, or draws the reason it
// cannot.
func (s *Server) appGateway(w http.ResponseWriter, in *Install) (*client.Client, bool) {
	c, ok := s.installClient(in)
	if !ok {
		s.message(w, http.StatusInternalServerError, "The console cannot reach this stack", keyUnreadable)
	}
	return c, ok
}

func (s *Server) appNotFound(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "App not found", "This stack has no app at this address. Go to the stack's apps to see what it runs.")
}

// loadApp reads the app named by {app} from the install's gateway. The
// install was loaded for the signed-in account by withInstall, so the app
// can only be one on that account's stack.
func (s *Server) loadApp(w http.ResponseWriter, r *http.Request, in *Install) (*client.Client, gateway.App, bool) {
	appID := r.PathValue("app")
	if !isInstallID(appID) {
		s.appNotFound(w)
		return nil, gateway.App{}, false
	}
	c, ok := s.appGateway(w, in)
	if !ok {
		return nil, gateway.App{}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	a, err := c.App(ctx, appID)
	if client.StatusCode(err) == http.StatusNotFound {
		s.appNotFound(w)
		return nil, gateway.App{}, false
	}
	if err != nil {
		s.message(w, http.StatusBadGateway, "The console cannot read this app", gatewayReadProblem(err))
		return nil, gateway.App{}, false
	}
	if a.ID != appID {
		s.appNotFound(w)
		return nil, gateway.App{}, false
	}
	return c, a, true
}

// --- the apps list ---

func (s *Server) appsPage(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Apps", Account: st.account, CSRF: st.session.CSRF, Install: &row, CanDeploy: canDeploy(r)}
	c, ok := s.installClient(in)
	if !ok {
		p.Error = keyUnreadable
		s.render(w, http.StatusOK, "apps", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	apps, err := c.ListApps(ctx)
	if err != nil {
		p.Error = gatewayReadProblem(err)
		s.render(w, http.StatusOK, "apps", p)
		return
	}
	p.AppsRead = true
	for _, a := range apps[:min(len(apps), maxApps)] {
		p.Apps = append(p.Apps, s.appRowOf(a))
	}
	s.render(w, http.StatusOK, "apps", p)
}

// --- the install form ---

// configFields builds the setting fields of a recipe, filled from form
// (when the form is drawn again after an error) or the defaults. Secret
// settings always come back empty.
func configFields(rec *recipes.Recipe, form url.Values) []configField {
	var out []configField
	for _, k := range rec.ConfigOrder {
		c := rec.Config[k]
		f := configField{Name: k, Input: "config." + k, Type: c.Type, Describe: c.Describe, Values: c.Values}
		if secretSetting(k, c) {
			f.Secret, f.Input = true, "secret."+k
		}
		if c.Min != nil {
			f.Min = fmt.Sprint(*c.Min)
		}
		if c.Max != nil {
			f.Max = fmt.Sprint(*c.Max)
		}
		if c.Default != nil && !f.Secret {
			f.Value = *c.Default
		}
		if form != nil {
			if c.Type == "bool" {
				f.Value = "false"
				if form.Get(f.Input) != "" {
					f.Value = "true"
				}
			} else if !f.Secret {
				f.Value = form.Get(f.Input)
			}
		}
		f.Checked = c.Type == "bool" && f.Value == "true"
		out = append(out, f)
	}
	return out
}

// readConfig reads the settings posted for a recipe. An empty value means
// the recipe's default. A field the recipe does not declare is refused.
func readConfig(rec *recipes.Recipe, form url.Values) (map[string]string, string) {
	for name := range form {
		key, isConfig := strings.CutPrefix(name, "config.")
		if !isConfig {
			var isSecret bool
			if key, isSecret = strings.CutPrefix(name, "secret."); !isSecret {
				continue
			}
		}
		c, ok := rec.Config[key]
		if !ok || strings.HasPrefix(name, "secret.") != secretSetting(key, c) {
			return nil, rec.Name + " has no setting called " + shorten(key) + "."
		}
	}
	cfg := map[string]string{}
	for _, k := range rec.ConfigOrder {
		c := rec.Config[k]
		input := "config." + k
		if secretSetting(k, c) {
			input = "secret." + k
		}
		if c.Type == "bool" {
			if form.Get(input) != "" {
				cfg[k] = "true"
			} else {
				cfg[k] = "false"
			}
			continue
		}
		if v := strings.TrimSpace(form.Get(input)); v != "" {
			cfg[k] = v
		}
	}
	return cfg, ""
}

// needFields builds the credential selects for a recipe's needs. current
// is the credential already chosen per need (the app page's update form),
// picked holds what was posted (a form drawn again).
func (s *Server) needFields(r *http.Request, rec *recipes.Recipe, current, picked map[string]string) ([]needField, error) {
	m := member(r)
	ctx := r.Context()
	all, err := s.vault.List(ctx, m)
	if err != nil {
		return nil, err
	}
	members, err := s.store.TeamMembers(m.TeamID)
	if err != nil {
		return nil, err
	}
	emails := map[int64]string{}
	for _, mm := range members {
		emails[mm.AccountID] = mm.Email
	}
	var out []needField
	for _, n := range rec.Needs {
		f := needField{As: n.As, Input: "cred." + n.As, Type: n.Type, TypeTitle: s.typeTitle(n.Type), Optional: n.Optional,
			AddLink: "/credentials/new?type=" + url.QueryEscape(n.Type)}
		want := current[n.As]
		if v, ok := picked[n.As]; ok {
			want = v
		}
		seen := false
		for _, c := range all {
			if c.Type != n.Type || c.Orphaned() || !s.vault.Can(m, vault.ActionBind, c) {
				continue
			}
			label := c.Label + " (team)"
			if c.Personal() {
				label = c.Label + " (yours)"
			}
			f.Choices = append(f.Choices, credChoice{Value: c.ID, Label: label, Selected: c.ID == want})
			seen = seen || c.ID == current[n.As]
		}
		if cur := current[n.As]; cur != "" && !seen {
			f.Choices = append([]credChoice{{Value: cur, Label: "Keep the one it uses now", Selected: want == cur}}, f.Choices...)
		}
		asks, err := s.vault.Askable(ctx, m, n.Type)
		if err != nil {
			return nil, err
		}
		for _, a := range asks {
			who := emails[a.Owner]
			if who == "" {
				continue
			}
			f.Asks = append(f.Asks, credChoice{Value: "ask:" + a.ID, Label: "Ask " + who + " to approve theirs", Selected: "ask:"+a.ID == want})
		}
		f.Blocked = !n.Optional && len(f.Choices) == 0 && len(f.Asks) == 0
		out = append(out, f)
	}
	return out, nil
}

// depsText says what else a recipe installs.
func (s *Server) depsText(rec *recipes.Recipe) []string {
	var out []string
	for _, q := range rec.Requires {
		out = append(out, "Also installs "+s.recipeTitle(q.Recipe)+" for this app: its own copy, not shared with other apps, removed with it.")
	}
	return out
}

func (s *Server) appNewPage(w http.ResponseWriter, r *http.Request, in *Install) {
	if !canDeploy(r) {
		s.deployRefused(w)
		return
	}
	name := r.URL.Query().Get("recipe")
	if name == "" {
		s.renderMarket(w, r, in, http.StatusOK, "")
		return
	}
	rec, ok := s.recipes[name]
	if !ok {
		s.message(w, http.StatusNotFound, "App not in the marketplace", "There is no app by that name in the marketplace. Go back and pick one.")
		return
	}
	s.renderAppNew(w, r, in, rec, http.StatusOK, "", nil)
}

// renderAppNew draws the install form. form is what was posted, for a form
// drawn again after an error: secret settings are never written back.
func (s *Server) renderAppNew(w http.ResponseWriter, r *http.Request, in *Install, rec *recipes.Recipe, status int, errMsg string, form url.Values) {
	st := stateOf(r)
	row := rowOf(*in)
	size, name := "small", rec.Name
	if _, ok := rec.Sizes[size]; !ok {
		size = recipes.SizeNames[0]
		for _, n := range recipes.SizeNames {
			if _, ok := rec.Sizes[n]; ok {
				size = n
				break
			}
		}
	}
	var picked map[string]string
	if form != nil {
		if v := form.Get("size"); v != "" {
			size = v
		}
		name = strings.TrimSpace(form.Get("name"))
		picked = map[string]string{}
		for _, n := range rec.Needs {
			picked[n.As] = form.Get("cred." + n.As)
		}
	}
	rr := s.recipeRowOf(rec, size)
	needs, err := s.needFields(r, rec, nil, picked)
	if err != nil {
		panic(err)
	}
	p := page{Title: "Install " + rr.Title, Account: st.account, CSRF: st.session.CSRF, Install: &row, Error: errMsg,
		Recipe: &rr, Name: name, ConfigFields: configFields(rec, form), NeedFields: needs, Deps: s.depsText(rec), CanDeploy: true,
		MaxAppName: gateway.MaxAppName}
	for _, f := range needs {
		p.Blocked = p.Blocked || f.Blocked
	}
	s.render(w, status, "app_new", p)
}

// choice is one need as posted.
type choice struct {
	need   recipes.Need
	credID string
	ask    bool // ask the owner (RequestBind) instead of binding
	keep   bool // the credential it uses now, unchanged
	none   bool // an optional need left empty
}

// readNeeds checks the credential picked for each need: one the member may
// bind, one they may ask for, the one in use now, or none for an optional
// need.
func (s *Server) readNeeds(r *http.Request, rec *recipes.Recipe, current map[string]string) ([]choice, string, error) {
	m := member(r)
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
			out = append(out, choice{need: n, credID: v, keep: true})
		case strings.HasPrefix(v, "ask:"):
			id := strings.TrimPrefix(v, "ask:")
			asks, err := s.vault.Askable(r.Context(), m, n.Type)
			if err != nil {
				return nil, "", err
			}
			if !slices.ContainsFunc(asks, func(a vault.Askable) bool { return a.ID == id }) {
				return nil, "That " + title + " cannot be asked for. Pick another.", nil
			}
			out = append(out, choice{need: n, credID: id, ask: true})
		default:
			c, err := s.vault.Get(r.Context(), m, v)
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

// applyChoices records the picked credentials and binds them to the app in
// the vault: a bind for those the member may bind, a request to the owner
// for the others. A credential no need uses any more is unbound.
func (s *Server) applyChoices(r *http.Request, in *Install, appID, appName string, picks []choice) error {
	m := member(r)
	ctx := r.Context()
	ref := appRef(in.ID, appID)
	before, err := s.store.AppCreds(in.ID, appID)
	if err != nil {
		return err
	}
	for _, c := range picks {
		switch {
		case c.keep:
			continue
		case c.none:
			if err := s.store.DeleteAppCred(in.ID, appID, c.need.As); err != nil {
				return err
			}
			continue
		case c.ask:
			if err := s.vault.RequestBind(ctx, m, c.credID, ref); err != nil {
				return err
			}
		default:
			if err := s.vault.Bind(ctx, m, c.credID, ref); err != nil {
				return err
			}
		}
		if err := s.store.SetAppCred(appCred{InstallID: in.ID, AppID: appID, AppName: appName, Need: c.need.As, CredentialID: c.credID,
			TeamID: m.TeamID, CreatedBy: m.AccountID, CreatedAt: s.now()}); err != nil {
			return err
		}
	}
	after, err := s.store.AppCreds(in.ID, appID)
	if err != nil {
		return err
	}
	for _, b := range before {
		if !slices.ContainsFunc(after, func(a appCred) bool { return a.CredentialID == b.CredentialID }) {
			// Best effort: a binding the member may not remove stays, and
			// nothing reads it since no need names it.
			_ = s.vault.Release(ctx, m, b.CredentialID, ref)
		}
	}
	return nil
}

// errUnusable is a bound credential the vault will not resolve: its owner
// left, their access ended, or it was deleted.
type errUnusable struct{ need string }

func (e errUnusable) Error() string { return "the credential for " + e.need + " cannot be used" }

// pushCredentials resolves every credential actively bound to the app and
// PUTs each field the recipe reads to the gateway, write-only. It returns
// the required needs that still have no usable credential (waiting for an
// owner, or never chosen).
func (s *Server) pushCredentials(ctx context.Context, c *client.Client, in *Install, teamID int64, appID string, rec *recipes.Recipe) ([]string, error) {
	ref := appRef(in.ID, appID)
	rows, err := s.store.AppCreds(in.ID, appID)
	if err != nil {
		return nil, err
	}
	chosen := map[string]string{}
	for _, row := range rows {
		chosen[row.Need] = row.CredentialID
	}
	fields := rec.CredentialFields()
	var missing []string
	for _, n := range rec.Needs {
		id, ok := chosen[n.As]
		active := false
		if ok {
			b, err := s.vault.BindingOf(ctx, teamID, id, ref)
			active = err == nil && b.State == vault.BindingActive
		}
		if !active {
			// Nothing for this need may stay on the stack.
			for _, f := range fields[n.As] {
				_ = c.DeleteAppCredential(ctx, appID, n.As+"."+f)
			}
			if !n.Optional {
				missing = append(missing, n.As)
			}
			continue
		}
		vals, err := s.vault.Resolve(ctx, teamID, ref, vault.Ref{CredentialID: id})
		if errors.Is(err, vault.ErrUnusable) || errors.Is(err, vault.ErrNotFound) {
			return nil, errUnusable{n.As}
		}
		if err != nil {
			return nil, err
		}
		for _, f := range fields[n.As] {
			name := n.As + "." + f
			if v := vals[f]; v != "" {
				if err := c.PutAppCredential(ctx, appID, name, []byte(v)); err != nil {
					return nil, err
				}
			} else if err := c.DeleteAppCredential(ctx, appID, name); err != nil && client.StatusCode(err) != http.StatusNotFound {
				return nil, err
			}
		}
		clear(vals)
	}
	return missing, nil
}

// appInput is a recipe request for the gateway's queue.
func appInput(action, appID string, purge bool, email string) gateway.InstallInput {
	return gateway.InstallInput{Kind: "recipe", Action: action, App: appID, Purge: purge, RequestedBy: "console:" + normalizeEmail(email)}
}

// appGatewayProblem is the sentence for a gateway that refused an app call.
func appGatewayProblem(err error) (int, string) {
	switch client.StatusCode(err) {
	case http.StatusConflict:
		return http.StatusConflict, "The gateway refused: " + shorten(strings.TrimPrefix(err.Error(), client.ErrConflict.Error()+": "))
	case http.StatusBadRequest:
		return http.StatusBadRequest, "The gateway refused: " + shorten(err.Error())
	}
	return http.StatusBadGateway, gatewayReadProblem(err)
}

func (s *Server) appCreate(w http.ResponseWriter, r *http.Request, in *Install) {
	if !canDeploy(r) {
		s.deployRefused(w)
		return
	}
	st := stateOf(r)
	rec, ok := s.recipes[r.PostForm.Get("recipe")]
	if !ok {
		s.message(w, http.StatusBadRequest, "App not in the marketplace", "There is no app by that name in the marketplace. Nothing was installed.")
		return
	}
	again := func(status int, msg string) { s.renderAppNew(w, r, in, rec, status, msg, r.PostForm) }
	name := strings.TrimSpace(r.PostForm.Get("name"))
	if err := gateway.CheckAppName(name); err != nil {
		again(http.StatusBadRequest, sentence(err.Error())+" Nothing was installed.")
		return
	}
	size := r.PostForm.Get("size")
	cfg, bad := readConfig(rec, r.PostForm)
	if bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was installed.")
		return
	}
	if err := recipes.CheckInputs(rec, size, cfg); err != nil {
		again(http.StatusBadRequest, sentence(err.Error())+" Nothing was installed.")
		return
	}
	picks, bad, err := s.readNeeds(r, rec, nil)
	if err != nil {
		panic(err)
	}
	if bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was installed.")
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusInternalServerError, keyUnreadable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()
	a, err := c.CreateApp(ctx, gateway.AppInput{Name: name, Recipe: rec.Name, Size: size, Config: cfg, CreatedBy: "console:" + normalizeEmail(st.account.Email)})
	if err != nil {
		status, msg := appGatewayProblem(err)
		again(status, msg+" Nothing was installed.")
		return
	}
	if !isInstallID(a.ID) {
		again(http.StatusBadGateway, "The gateway recorded the app but answered in a way this console does not understand. Look at the stack's apps.")
		return
	}
	undo := func() {
		m := member(r)
		for _, p := range picks {
			if !p.none {
				_ = s.vault.Release(r.Context(), m, p.credID, appRef(in.ID, a.ID))
			}
		}
		_ = s.store.DeleteAppCreds(in.ID, a.ID)
		_ = c.DeleteApp(ctx, a.ID)
	}
	if err := s.applyChoices(r, in, a.ID, a.Name, picks); err != nil {
		undo()
		if errors.Is(err, vault.ErrForbidden) || errors.Is(err, vault.ErrNotFound) || errors.Is(err, vault.ErrInvalid) {
			again(http.StatusForbidden, "A credential you picked cannot be used for this app. Nothing was installed.")
			return
		}
		panic(err)
	}
	missing, err := s.pushCredentials(ctx, c, in, st.member.TeamID, a.ID, rec)
	if err != nil {
		undo()
		var unusable errUnusable
		if errors.As(err, &unusable) {
			again(http.StatusBadRequest, "The credential picked for "+unusable.need+" cannot be used. Pick another. Nothing was installed.")
			return
		}
		status, msg := appGatewayProblem(err)
		again(status, msg+" Nothing was installed.")
		return
	}
	s.audit(st.account.ID, "app_created", "install "+in.ID+" app "+a.ID+" recipe "+rec.Name)
	if len(missing) == 0 {
		if _, err := c.QueueInstall(ctx, appInput("add", a.ID, false, st.account.Email)); err != nil {
			undo()
			status, msg := appGatewayProblem(err)
			again(status, msg+" Nothing was installed.")
			return
		}
		s.audit(st.account.ID, "app_request_queued", "install "+in.ID+" app "+a.ID+" add")
	}
	http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID, http.StatusSeeOther)
}

// sentence starts s with a capital letter and ends it with a full stop.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// --- one app ---

func (s *Server) appPage(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	s.renderApp(w, r, in, c, a, http.StatusOK, "", "")
}

func (s *Server) renderApp(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, status int, errMsg, notice string) {
	st := stateOf(r)
	row := rowOf(*in)
	ar := s.appRowOf(a)
	p := page{Title: ar.Name, Account: st.account, CSRF: st.session.CSRF, Install: &row, App: &ar, Error: errMsg, Notice: notice, CanDeploy: canDeploy(r)}
	rec := s.recipes[a.Recipe]
	rows, err := s.store.AppCreds(in.ID, a.ID)
	if err != nil {
		panic(err)
	}
	current := map[string]string{}
	m := member(r)
	ref := appRef(in.ID, a.ID)
	for _, cr := range rows {
		current[cr.Need] = cr.CredentialID
		acr := appCredRow{Need: cr.Need, Label: "a credential you cannot see", State: "active"}
		if cred, err := s.vault.Get(r.Context(), m, cr.CredentialID); err == nil {
			acr.Label = cred.Label
			acr.TypeTitle = s.typeTitle(cred.Type)
		} else if errors.Is(err, vault.ErrNotFound) {
			if owner, ok := s.credOwnerEmail(st.member.TeamID, cr.CredentialID); ok {
				acr.Label = "the one " + owner + " owns"
			}
		}
		if rec != nil {
			for _, n := range rec.Needs {
				if n.As == cr.Need {
					acr.TypeTitle = s.typeTitle(n.Type)
				}
			}
		}
		b, err := s.vault.BindingOf(r.Context(), st.member.TeamID, cr.CredentialID, ref)
		switch {
		case errors.Is(err, vault.ErrNotFound):
			acr.State = "removed"
		case err != nil:
			panic(err)
		case b.State == vault.BindingRequested:
			acr.State = "waiting for its owner"
			ar.Waiting = append(ar.Waiting, cr.Need)
		}
		ar.Creds = append(ar.Creds, acr)
	}
	if rec != nil && p.CanDeploy {
		if p.NeedFields, err = s.needFields(r, rec, current, nil); err != nil {
			panic(err)
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	switch a.State {
	case "installing", "removing":
		p.Refresh = true
	}
	if reqs, err := c.ListInstalls(ctx, maxRequestScan); err == nil {
		p.RequestsRead = true
		for _, q := range reqs[:min(len(reqs), maxRequestScan)] {
			if q.Kind != "recipe" || q.App != a.ID {
				continue
			}
			if len(p.Requests) < appRequests {
				p.Requests = append(p.Requests, requestRowOf(q))
			}
			if q.State == "pending" || q.State == "running" {
				p.Refresh = true
			}
		}
	}
	s.render(w, status, "app", p)
}

// credOwnerEmail names the owner of a team credential the member may not
// see, for "waiting for Maria" rows. It reads the owner only, never the
// label or a value.
func (s *Server) credOwnerEmail(teamID int64, credID string) (string, bool) {
	var owner int64
	if err := s.store.db.QueryRow(`SELECT COALESCE(owner_account_id, 0) FROM credentials WHERE id = ? AND team_id = ?`, credID, teamID).Scan(&owner); err != nil || owner == 0 {
		return "", false
	}
	a, err := s.store.AccountByID(owner)
	if err != nil {
		return "", false
	}
	return a.Email, true
}

// appRequest queues an upgrade, a reinstall or a remove for the app. An
// install or upgrade pushes the bound credentials again first.
func (s *Server) appRequest(w http.ResponseWriter, r *http.Request, in *Install) {
	if !canDeploy(r) {
		s.deployRefused(w)
		return
	}
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	st := stateOf(r)
	action := r.PostForm.Get("action")
	again := func(status int, msg string) { s.renderApp(w, r, in, c, a, status, msg, "") }
	purge := r.PostForm.Get("purge") != ""
	switch action {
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
		rec, ok := s.recipes[a.Recipe]
		if !ok {
			again(http.StatusConflict, "This console does not know the recipe "+shorten(a.Recipe)+", so it cannot send its credentials. Nothing was queued.")
			return
		}
		missing, err := s.pushCredentials(ctx, c, in, st.member.TeamID, a.ID, rec)
		if !s.pushProblem(err, missing, again) {
			return
		}
	}
	s.queueApp(w, r, in, c, a, action, purge, again)
}

// pushProblem draws why credentials could not be pushed or are missing,
// and reports whether the request may go on.
func (s *Server) pushProblem(err error, missing []string, again func(int, string)) bool {
	var unusable errUnusable
	switch {
	case errors.As(err, &unusable):
		again(http.StatusConflict, "The credential for "+unusable.need+" cannot be used any more. Pick another under Update credentials. Nothing was queued.")
		return false
	case err != nil:
		status, msg := appGatewayProblem(err)
		again(status, msg+" Nothing was queued.")
		return false
	case len(missing) > 0:
		again(http.StatusConflict, "This app still has no usable credential for "+strings.Join(missing, ", ")+". Pick one under Update credentials, or wait for its owner to approve. Nothing was queued.")
		return false
	}
	return true
}

func (s *Server) queueApp(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, action string, purge bool, again func(int, string)) {
	st := stateOf(r)
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	if _, err := c.QueueInstall(ctx, appInput(action, a.ID, purge, st.account.Email)); err != nil {
		status, msg := appGatewayProblem(err)
		again(status, msg+" Nothing was queued.")
		return
	}
	detail := "install " + in.ID + " app " + a.ID + " " + action
	if purge {
		detail += " purge"
	}
	s.audit(st.account.ID, "app_request_queued", detail)
	http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID, http.StatusSeeOther)
}

// installAction is the action that deploys an app: add when nothing of it
// is on the box, upgrade otherwise.
func installAction(a gateway.App) string {
	switch {
	case a.State == "new", a.State == "removed", a.State == "failed" && !a.Placed:
		return "add"
	}
	return "upgrade"
}

// appCredentials changes the credentials an app uses (or keeps them),
// resolves and pushes them again, and queues a deploy so the app picks
// them up.
func (s *Server) appCredentials(w http.ResponseWriter, r *http.Request, in *Install) {
	if !canDeploy(r) {
		s.deployRefused(w)
		return
	}
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	st := stateOf(r)
	again := func(status int, msg string) { s.renderApp(w, r, in, c, a, status, msg, "") }
	rec, ok := s.recipes[a.Recipe]
	if !ok {
		again(http.StatusConflict, "This console does not know the recipe "+shorten(a.Recipe)+", so it cannot change its credentials.")
		return
	}
	rows, err := s.store.AppCreds(in.ID, a.ID)
	if err != nil {
		panic(err)
	}
	current := map[string]string{}
	for _, cr := range rows {
		current[cr.Need] = cr.CredentialID
	}
	picks, bad, err := s.readNeeds(r, rec, current)
	if err != nil {
		panic(err)
	}
	if bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was changed.")
		return
	}
	if err := s.applyChoices(r, in, a.ID, a.Name, picks); err != nil {
		if errors.Is(err, vault.ErrForbidden) || errors.Is(err, vault.ErrNotFound) || errors.Is(err, vault.ErrInvalid) {
			again(http.StatusForbidden, "A credential you picked cannot be used for this app. Nothing was changed.")
			return
		}
		panic(err)
	}
	s.audit(st.account.ID, "app_credentials_changed", "install "+in.ID+" app "+a.ID)
	if a.State == "removing" {
		again(http.StatusConflict, "The credentials were saved, but this app is being removed, so nothing was queued.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()
	missing, err := s.pushCredentials(ctx, c, in, st.member.TeamID, a.ID, rec)
	if !s.pushProblem(err, missing, again) {
		return
	}
	s.queueApp(w, r, in, c, a, installAction(a), false, again)
}

// appForget deletes the record of an app with nothing on the box, and its
// bindings.
func (s *Server) appForget(w http.ResponseWriter, r *http.Request, in *Install) {
	if !canDeploy(r) {
		s.deployRefused(w)
		return
	}
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	st := stateOf(r)
	if r.PostForm.Get("confirm") != a.Name {
		s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Type the app's name, "+a.Name+", exactly to delete its record. Nothing was deleted.", "")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	if err := c.DeleteApp(ctx, a.ID); err != nil {
		status, msg := appGatewayProblem(err)
		s.renderApp(w, r, in, c, a, status, msg+" Nothing was deleted.", "")
		return
	}
	rows, err := s.store.AppCreds(in.ID, a.ID)
	if err != nil {
		panic(err)
	}
	for _, cr := range rows {
		_ = s.vault.Release(r.Context(), member(r), cr.CredentialID, appRef(in.ID, a.ID))
	}
	if err := s.store.DeleteAppCreds(in.ID, a.ID); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "app_forgotten", "install "+in.ID+" app "+a.ID)
	http.Redirect(w, r, "/installs/"+in.ID+"/apps", http.StatusSeeOther)
}

// --- bind requests, for the owner ---

// waitRow is a request to use one of the member's credentials.
type waitRow struct {
	CredID string
	Label  string
	Asker  string
	App    string
	Ref    string
	Asked  string
}

// waitingRows lists the requests to use the member's own credentials.
func (s *Server) waitingRows(r *http.Request) ([]waitRow, error) {
	m := member(r)
	bs, err := s.vault.Waiting(r.Context(), m)
	if err != nil {
		return nil, err
	}
	var out []waitRow
	for _, b := range bs {
		c, err := s.vault.Get(r.Context(), m, b.CredentialID)
		if err != nil {
			continue
		}
		row := waitRow{CredID: c.ID, Label: c.Label, Asker: "a former member", App: "an app", Ref: b.AppRef, Asked: day(b.CreatedAt)}
		if acct, err := s.store.AccountByID(b.RequestedBy); err == nil {
			row.Asker = acct.Email
		}
		if inst, app, ok := parseAppRef(b.AppRef); ok {
			if name, ok := s.store.AppNameOf(inst, app); ok {
				row.App = name
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// credentialApprove is the owner letting an app use their credential.
func (s *Server) credentialApprove(w http.ResponseWriter, r *http.Request, c *vault.Credential) {
	ref := r.PostForm.Get("app")
	err := s.vault.ApproveBind(r.Context(), member(r), c.ID, ref)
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
	s.renderCredentials(w, r, http.StatusOK, "Approved. Whoever asked can now finish installing the app with Update credentials on its page.")
}
