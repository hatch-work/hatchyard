package console

// Apps from community recipes (engine spec T10, with the parts of T9 and
// T12 the install flow needs): the marketplace's recipe cards, the install
// form, the app pages, and binding credentials from the team vault.
//
// An app belongs to a stack (the gateway's own install id) and to the team
// that installed it from this console: every account's install of one
// gateway shows the same app, and only that team may change it.
//
// Credential values and secret settings only ever travel one way: the
// console resolves them and PUTs them to the stack's gateway
// (/api/apps/{id}/secrets/<need>.<field>), which never gives one back to an
// operator key. No page, error or log line carries a value. The writes are
// in apps_flow.go.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/vault"
)

const (
	// maxApps caps the app rows a page draws, whatever a gateway sends.
	maxApps = 100
)

// appRef is the vault's reference for an app: the stack (the gateway's own
// install id) and the gateway's app id.
func appRef(stackID, appID string) string { return "stack/" + stackID + "/app/" + appID }

// parseAppRef splits an app reference made by appRef.
func parseAppRef(ref string) (stackID, appID string, ok bool) {
	rest, ok := strings.CutPrefix(ref, "stack/")
	if !ok {
		return "", "", false
	}
	stackID, appID, ok = strings.Cut(rest, "/app/")
	return stackID, appID, ok && isInstallID(stackID) && isInstallID(appID)
}

// hostShownRe is a host name the console turns into a link.
var hostShownRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// canDeploy reports whether the signed-in member may install, change or
// remove apps: admins and developers whose access has not ended (spec 3.2).
func (s *Server) canDeploy(r *http.Request) bool {
	m := stateOf(r).member
	return m != nil && !m.Expired(s.now()) && (m.Role == RoleAdmin || m.Role == RoleDeveloper)
}

// deployRefusedWords is why a member who may not change apps is refused.
const deployRefusedWords = "Only admins and developers of your team can install, change or remove apps. Ask one of them, or ask a team admin to change your role."

func (s *Server) deployRefused(w http.ResponseWriter) {
	s.message(w, http.StatusForbidden, "Only admins and developers can do this", deployRefusedWords)
}

// canAdmin reports whether the signed-in member is a team admin whose
// access has not ended. Only they connect, rename or remove a workspace,
// set its domain, manage its keys, remove a platform tool or clean up app
// records (spec 3).
func (s *Server) canAdmin(r *http.Request) bool {
	m := stateOf(r).member
	return m != nil && !m.Expired(s.now()) && m.Role == RoleAdmin
}

func (s *Server) teamAdminRefused(w http.ResponseWriter) {
	s.message(w, http.StatusForbidden, "Only team admins can do this",
		"Only a team admin can connect, rename or remove a workspace, set its domain, manage its keys or remove a platform tool. Ask one of them.")
}

func (s *Server) notOurApp(w http.ResponseWriter) {
	s.message(w, http.StatusForbidden, "Your team did not install this app",
		"This app was not installed from this console by your team, so you can look at it here but not change it. Nothing was changed.")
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
	listingInfo
}

// appRow is an app as the pages draw it. It has no value field.
type appRow struct {
	ID          string
	Name        string
	Recipe      string
	RecipeTitle string
	State       string
	Message     string
	// URLs are the app's addresses on real domain names. Open is the
	// console's own link to it when it has a public address but none of
	// them is a real domain name: that address holds the server's IP.
	URLs     []string
	Open     string
	Size     string
	SizeNote string
	Created  string
	Updated  string
	Settings []settingRow
	Creds    []appCredRow
	DataKept bool
	// DataKeptUntil is the day a server on an older release deletes a
	// removed app's kept data, in words ("18 Dec 2026"). Empty when the
	// server gives no day: its data is then kept until someone deletes it.
	DataKeptUntil string
	CanForget     bool
	// Ours is true when the signed-in member's team installed the app.
	Ours bool
	// OtherConnection is true when the team installed it through another
	// address or operator key for that server: it is read-only here.
	OtherConnection bool
	// NeedsCred lists required needs with no usable credential on the
	// stack; Waiting the needs that wait for an owner's approval.
	NeedsCred []string
	Waiting   []string
	// Setup: NeedsSetup when the app runs but is private until its
	// first-run setup is done; ManualSetup when a person does that setup
	// and then publishes the app. Login is the gateway's login state
	// (ready, revealed or ""); Installer says the signed-in member
	// installed the app, so only they may see its login.
	NeedsSetup  bool
	ManualSetup bool
	Login       string
	Installer   bool
	HasTools    bool
	// Legacy: installed before automatic setup existed.
	Legacy bool
	// CanPublish: the member installed the app or is a team admin.
	CanPublish bool
	// NotInCatalog: its recipe was taken out of the catalog. It keeps
	// running and can be removed, but not upgraded or installed again.
	NotInCatalog bool
	// Deps are what the app uses ("PostgreSQL"), as the gateway recorded
	// them; empty when the gateway does not say (an older one).
	Deps []appDepRow
	// OpState and OpMessage are the gateway's own state and message, set
	// only for a site admin: what went wrong is for us to fix, not for
	// the customer to read.
	OpState, OpMessage string
}

// appDepRow is one requirement of an app as the gateway recorded it.
type appDepRow struct {
	As, Title string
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

// configField is one recipe setting on a form.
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
		Sizes: sizeRowsOf(rec, size), Root: rec.RunsAsRoot(), listingInfo: s.listingInfoOf(rec.Listing, rec.Name+"/", rec.Verified())}
	if row.Title == "" {
		row.Title = rec.Name
	}
	row.Homepage = rec.Homepage
	if row.License == "" {
		row.License = rec.License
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

// appURLs are the app's addresses a page may show: host names that look
// right and are real domain names, not names made from the server's IP.
func appURLs(a gateway.App) []string {
	var out []string
	for _, h := range appHosts(a) {
		if !ipBasedHost(h) {
			out = append(out, "https://"+h)
		}
	}
	return out
}

// appHosts are the app's public host names that look right, real domain
// names first. Only the open route sends anyone to one made from the IP.
func appHosts(a gateway.App) []string {
	var named, ipNamed []string
	for _, h := range a.Hosts {
		if len(h) > 253 || !hostShownRe.MatchString(h) {
			continue
		}
		if ipBasedHost(h) {
			ipNamed = append(ipNamed, h)
		} else {
			named = append(named, h)
		}
	}
	return append(named, ipNamed...)
}

// appOpenable says whether a page offers Open for the app and whether the
// open route sends anyone to it: it has a public host name that looks
// right, and it is not waiting for setup, gone, going or failed.
func appOpenable(a gateway.App) bool {
	switch a.State {
	case "needs-setup", "removed", "removing", "failed":
		return false
	}
	return len(appHosts(a)) > 0
}

// appOpenPath is the console's address that sends a member to an app.
func appOpenPath(installID, appID string) string {
	return "/installs/" + installID + "/apps/" + appID + "/open"
}

// appOpen sends the member to the app's first public address, a real
// domain name when it has one: 302 with a Location header and no body, so
// an address made from the server's IP is in no page. It is 404 for an app
// the page offers no Open for (see appOpenable).
func (s *Server) appOpen(w http.ResponseWriter, r *http.Request, in *Install) {
	_, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	if !appOpenable(a) {
		s.message(w, http.StatusNotFound, "Nothing to open", "This app has no public address yet.")
		return
	}
	w.Header().Set("Location", "https://"+appHosts(a)[0])
	w.WriteHeader(http.StatusFound)
}

// appRowOf draws an app. With r (a signed-in request) and in, it also says
// whether the member's team owns it and which required needs lack a
// usable credential.
func (s *Server) appRowOf(r *http.Request, in *Install, a gateway.App) appRow {
	row := appRow{ID: a.ID, Name: shorten(a.Name), Recipe: shorten(a.Recipe), RecipeTitle: shorten(s.recipeTitle(a.Recipe)),
		State: shorten(a.State), Message: shorten(a.Message), URLs: appURLs(a), Size: shorten(a.Size),
		Created: day(a.CreatedAt), Updated: day(a.UpdatedAt), DataKept: a.DataKept,
		NeedsSetup: a.State == "needs-setup", Login: a.Login, HasTools: hasName(a.Outputs, "api_token"), Legacy: a.Setup == "legacy"}
	if a.Template != "" {
		row.RecipeTitle = "Template: " + shorten(a.Template)
	} else if _, known := s.recipes[a.Recipe]; a.NotInCatalog || !known {
		row.NotInCatalog = true
	}
	row.Deps = s.appDepRowsOf(a)
	if a.State == "removed" && a.DataKept {
		row.DataKeptUntil = dataKeptUntil(a.Message)
	}
	// The gateway's own state and message are for site admins and the
	// server log: a customer sees only the state as shownState puts it,
	// and a message only when it tells them what to do (its setup).
	if r != nil {
		if acct := stateOf(r).account; acct != nil && acct.Admin {
			row.OpState, row.OpMessage = row.State, row.Message
		}
	}
	row.Message = ""
	if shownState(a.State) == shownSettingUp && a.State == "failed" {
		ctx := context.Background()
		if r != nil {
			ctx = r.Context()
		}
		// On every render: Debug, so a failed app does not flood the log.
		// The gateway's health check alerts the operators.
		s.log.DebugContext(ctx, "app failed; the customer sees it as setting up", "app_id", a.ID, "state", a.State, "message", a.Message)
	}
	if a.State == "needs-setup" {
		// Its address is not public yet.
		row.URLs = nil
		// The setup message is a how-to: it may be long.
		row.Message = a.Message
		if m := []rune(a.Message); len(m) > 1200 {
			row.Message = string(m[:1200]) + "…"
		}
	}
	if !isInstallID(a.ID) {
		row.ID = ""
		return row
	}
	if len(row.URLs) == 0 && appOpenable(a) && in != nil {
		row.Open = appOpenPath(in.ID, a.ID)
	}
	rec, known := s.recipes[a.Recipe]
	if known {
		row.ManualSetup = rec.Bootstrap != nil && rec.Bootstrap.Manual
		if sz, ok := rec.Sizes[a.Size]; ok {
			row.SizeNote = cpuText(sz.CPU) + ", " + quantityText(sz.Memory) + " memory"
			if sz.Storage != "" {
				row.SizeNote += ", " + quantityText(sz.Storage) + " disk"
			}
		}
		for _, k := range rec.ConfigOrder {
			c := rec.Config[k]
			sr := settingRow{Name: k, Secret: c.Secret}
			v, set := a.Config[k]
			switch {
			case c.Secret && hasName(a.Credentials, recipes.SettingsNeed+"."+k):
				sr.Value = "set"
			case c.Secret:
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
	m := stateOf(r).member
	if m == nil {
		return row
	}
	if sa, err := s.store.StackApp(m.TeamID, in.InstallID, a.ID); err == nil {
		if !s.sameConnection(in, sa) {
			row.OtherConnection = true
			return row
		}
		row.Ours = true
		row.Installer = sa.CreatedBy == m.AccountID
		row.CanPublish = row.Installer || m.Role == RoleAdmin
		if known && a.State != "removed" && a.State != "removing" {
			row.NeedsCred = s.missingOnStack(r.Context(), m.TeamID, in.InstallID, a, rec)
		}
	}
	return row
}

func hasName(list []string, name string) bool {
	for _, x := range list {
		if x == name {
			return true
		}
	}
	return false
}

// missingOnStack lists the required needs of an app that have no usable
// credential: no row, a binding that is gone or not active, or values the
// stack does not hold.
func (s *Server) missingOnStack(ctx context.Context, teamID int64, stackID string, a gateway.App, rec *recipes.Recipe) []string {
	rows, err := s.store.AppCreds(teamID, stackID, a.ID)
	if err != nil {
		s.logFrom(ctx).Warn("an app's credentials could not be read; none are shown as missing", "app_id", a.ID, "err", err)
		return nil
	}
	chosen := map[string]string{}
	for _, c := range rows {
		chosen[c.Need] = c.CredentialID
	}
	ref := appRef(stackID, a.ID)
	fields := rec.CredentialFields()
	var out []string
	for _, n := range rec.Needs {
		if n.Optional {
			continue
		}
		id, ok := chosen[n.As]
		usable := ok
		if ok {
			b, err := s.vault.BindingOf(ctx, teamID, id, ref)
			usable = err == nil && b.State == vault.BindingActive
		}
		for _, f := range fields[n.As] {
			usable = usable && hasName(a.Credentials, n.As+"."+f)
		}
		if !usable {
			out = append(out, n.As)
		}
	}
	return out
}

// --- loading an app ---

func (s *Server) appNotFound(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "App not found", "This workspace has no app at this address. Go to the workspace's apps to see what it runs.")
}

// loadApp reads the app named by {app} from the install's gateway. The
// install was loaded for the signed-in account by withInstall, so the app
// can only be one on a stack that account added.
func (s *Server) loadApp(w http.ResponseWriter, r *http.Request, in *Install) (*client.Client, gateway.App, bool) {
	appID := r.PathValue("app")
	if !isInstallID(appID) {
		s.appNotFound(w)
		return nil, gateway.App{}, false
	}
	c, ok := s.installClient(in)
	if !ok {
		s.message(w, http.StatusInternalServerError, "This workspace is setting up", s.keyUnreadableText(r, in))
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
		s.message(w, http.StatusBadGateway, "This app cannot be shown yet", s.problemText(r, in, err))
		return nil, gateway.App{}, false
	}
	if a.ID != appID {
		s.appNotFound(w)
		return nil, gateway.App{}, false
	}
	return c, a, true
}

// loadOurApp is loadApp for a change: the member must be allowed to change
// apps and their team must own this one. It checks before anything is
// written.
func (s *Server) loadOurApp(w http.ResponseWriter, r *http.Request, in *Install) (*client.Client, gateway.App, bool) {
	if !s.canDeploy(r) {
		s.deployRefused(w)
		return nil, gateway.App{}, false
	}
	return s.ourApp(w, r, in)
}

// ourApp is loadOurApp after its role check: the app, when the member's
// team owns it and it was made through this connection.
func (s *Server) ourApp(w http.ResponseWriter, r *http.Request, in *Install) (*client.Client, gateway.App, bool) {
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return nil, gateway.App{}, false
	}
	sa, err := s.store.StackApp(stateOf(r).member.TeamID, in.InstallID, a.ID)
	if err != nil {
		s.notOurApp(w)
		return nil, gateway.App{}, false
	}
	if !s.sameConnection(in, sa) {
		s.otherConnection(w)
		return nil, gateway.App{}, false
	}
	return c, a, true
}

// --- which connection an app belongs to ---

// keyFingerprint is the hex SHA-256 of the install's operator key, opened
// from its sealed copy.
func (s *Server) keyFingerprint(in *Install) (string, bool) {
	key, err := s.sealer.Open(in.ID, in.SealedKey)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(key)
	clear(key)
	return hex.EncodeToString(sum[:]), true
}

// sameConnection reports whether the install is the connection the app
// was made through: the same stack id, gateway address and operator key.
// A gateway reports its stack id itself, so the id alone proves nothing;
// only an install that passes may act on the app or receive its values.
func (s *Server) sameConnection(in *Install, sa stackApp) bool {
	if in.InstallID != sa.StackID || in.URL != sa.URL {
		return false
	}
	fp, ok := s.keyFingerprint(in)
	return ok && subtle.ConstantTimeCompare([]byte(fp), []byte(sa.KeySHA256)) == 1
}

// teamConnection finds an install of a member of the team that is the
// app's connection, for a member with no install of it (an owner revoking
// their credential).
func (s *Server) teamConnection(teamID int64, sa stackApp) (*Install, bool) {
	ins, err := s.store.TeamInstallsAt(teamID, sa.StackID, sa.URL)
	if err != nil {
		return nil, false
	}
	for i := range ins {
		if s.sameConnection(&ins[i], sa) {
			return &ins[i], true
		}
	}
	return nil, false
}

func (s *Server) otherConnection(w http.ResponseWriter) {
	s.message(w, http.StatusForbidden, "This app belongs to a different connection to that workspace",
		"This app was installed through a different address or operator key for that workspace, so the console does not act on it or send its values through this install. Use the install it was made with. Nothing was changed or sent.")
}

// --- the apps list ---

func (s *Server) appsPage(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Apps", Account: st.account, CSRF: st.session.CSRF, Install: &row, CanDeploy: s.canDeploy(r), View: "list"}
	// ?view=fit is How it fits together; anything else is the list.
	if r.URL.Query().Get("view") == "fit" {
		p.View, p.Wide = "fit", true
	}
	c, ok := s.installClient(in)
	if !ok {
		p.Reach = s.keyUnreadableNote(r, in)
		s.render(w, http.StatusOK, "apps", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	// The list's freshness version is worked out from this page's own apps
	// read and the newest calls, so the page never carries a newer version
	// than the state it shows (the Overview does the same).
	var (
		apps      []gateway.App
		calls     []gateway.Call
		err, errC error
		wg        sync.WaitGroup
	)
	appsAt := s.now()
	wg.Go(func() { apps, err = c.ListApps(ctx) })
	wg.Go(func() { calls, errC = c.Calls(ctx, gateway.CallFilter{Limit: freshCalls}) })
	wg.Wait()
	// A gateway from before the apps API answers 404: its apps are not
	// known, which is nothing to tell anyone about.
	appsKnown := err == nil || client.StatusCode(err) == http.StatusNotFound
	switch {
	case !appsKnown || errC != nil:
		p.Fresh = s.freshCached(in)
	case err != nil:
		p.Fresh = s.freshPut(in, freshHash(nil, calls[:min(len(calls), freshCalls)]))
	default:
		p.Fresh = s.freshPut(in, freshHash(apps, calls[:min(len(calls), freshCalls)]))
	}
	if err != nil {
		// Without a list there is nothing to refresh.
		p.Fresh = nil
		if client.StatusCode(err) != http.StatusNotFound {
			p.Reach = s.reachNoteOf(r, in, err)
		}
		s.render(w, http.StatusOK, "apps", p)
		return
	}
	s.keepLiveApps(r.Context(), in, apps, appsAt)
	p.AppsRead = true
	p.TeamAdmin = s.canAdmin(r)
	if p.View == "fit" {
		// No read of the API keys only to count them: the MCP clients
		// entry here says "MCP clients" with no count (the Overview,
		// which reads the keys anyway, shows it).
		var tiles []appTile
		now := s.now()
		for _, a := range shownApps(apps) {
			tiles = append(tiles, s.appTileOf(in, a, now))
		}
		p.Fit = buildFit(s.fitInputOf(in, apps, fitReads{Tiles: tiles, BuildsCode: s.workspaceBuildsCode(in.TeamID, in)}))
		s.render(w, http.StatusOK, "apps", p)
		return
	}
	// The list is drawn from the apps just read: search, filter and sort
	// read nothing more.
	p.List = s.appsListOf(r.Context(), in, apps, parseAppsQuery(r.URL.Query()), s.now(), s.workspaceBuildsCode(in.TeamID, in))
	p.List.CanDeploy = p.CanDeploy
	s.render(w, http.StatusOK, "apps", p)
}

// --- cleaning up records of apps that are gone ---

// goneApps lists the team's records of apps on this install's connection
// that the stack positively says are gone: the gateway answers with its
// own install id, then 404 for that app id. Any other answer keeps the
// record. It writes nothing.
func (s *Server) goneApps(r *http.Request, in *Install) ([]stackApp, string) {
	c, ok := s.installClient(in)
	if !ok {
		return nil, s.keyUnreadableText(r, in)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*gatewayTimeout)
	defer cancel()
	if id, err := c.InstallID(ctx); err != nil || id != in.InstallID {
		s.logFrom(r.Context()).Warn("app clean-up stopped: the workspace did not answer as itself", "install_id", in.ID, "gateway_status", client.StatusCode(err), "err", errText(err), "other_install", err == nil)
		return nil, "The workspace did not answer as itself, so nothing can be cleaned up. Try again later."
	}
	mine, err := s.store.StackApps(stateOf(r).member.TeamID, in.InstallID)
	if err != nil {
		panic(err)
	}
	var out []stackApp
	for _, sa := range mine {
		if !s.sameConnection(in, sa) {
			continue
		}
		if _, err := c.App(ctx, sa.AppID); client.StatusCode(err) == http.StatusNotFound {
			out = append(out, sa)
		}
	}
	return out, ""
}

func (s *Server) appsCleanupPage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.renderCleanup(w, r, in, http.StatusOK, "")
}

func (s *Server) renderCleanup(w http.ResponseWriter, r *http.Request, in *Install, status int, notice string) {
	if !s.canAdmin(r) {
		s.message(w, http.StatusForbidden, "Only team admins can do this", "Only an admin of your team can clean up the records of apps that no longer exist.")
		return
	}
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Clean up apps that no longer exist", Account: st.account, CSRF: st.session.CSRF, Install: &row, Notice: notice}
	gone, problem := s.goneApps(r, in)
	p.Error = problem
	for _, sa := range gone {
		p.Apps = append(p.Apps, appRow{ID: sa.AppID, Name: sa.AppName, Created: day(sa.CreatedAt)})
	}
	p.AppsRead = problem == ""
	s.render(w, status, "apps_cleanup", p)
}

// appsCleanup forgets, after a confirmation, the records the stack says
// are gone, and releases their bindings.
func (s *Server) appsCleanup(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.renderCleanup(w, r, in, http.StatusForbidden, "")
		return
	}
	if r.PostForm.Get("confirm") != "yes" {
		s.renderCleanup(w, r, in, http.StatusBadRequest, "Tick the box to confirm. Nothing was cleaned up.")
		return
	}
	st := stateOf(r)
	gone, problem := s.goneApps(r, in)
	if problem != "" {
		s.renderCleanup(w, r, in, http.StatusBadGateway, "")
		return
	}
	for _, sa := range gone {
		s.forgetRecord(r.Context(), st.member.TeamID, in.InstallID, sa.AppID)
		s.audit(st.account.ID, "app_record_cleaned", "stack "+in.InstallID+" app "+sa.AppID)
	}
	s.renderCleanup(w, r, in, http.StatusOK, fmt.Sprintf("Cleaned up %d record(s). Their credentials are no longer bound to them.", len(gone)))
}

// forgetRecord releases every binding to an app and deletes the team's
// record of it. It is the vault's system side: no member is needed,
// because it only takes access away from an app that is gone.
func (s *Server) forgetRecord(ctx context.Context, teamID int64, stackID, appID string) {
	ref := appRef(stackID, appID)
	if bs, err := s.vault.BindingsFor(ctx, teamID, ref); err == nil {
		for _, b := range bs {
			_ = s.vault.ReleaseApp(ctx, teamID, b.CredentialID, ref)
		}
	}
	_ = s.store.DeleteStackApp(teamID, stackID, appID)
}

// --- the install form ---

// configFields builds the setting fields of a recipe, filled from form
// (when the form is drawn again after an error) or the defaults. Secret
// settings always come back empty; with forUpdate only they are drawn.
func configFields(rec *recipes.Recipe, form url.Values, forUpdate bool) []configField {
	var out []configField
	for _, k := range rec.ConfigOrder {
		c := rec.Config[k]
		if forUpdate && !c.Secret {
			continue
		}
		f := configField{Name: k, Input: "config." + k, Type: c.Type, Describe: c.Describe, Values: c.Values, Secret: c.Secret}
		if c.Secret {
			f.Input = "secret." + k
		}
		if c.Min != nil {
			f.Min = fmt.Sprint(*c.Min)
		}
		if c.Max != nil {
			f.Max = fmt.Sprint(*c.Max)
		}
		if c.Default != nil && !c.Secret {
			f.Value = *c.Default
		}
		if form != nil && !c.Secret {
			if c.Type == "bool" {
				f.Value = "false"
				if form.Get(f.Input) != "" {
					f.Value = "true"
				}
			} else {
				f.Value = form.Get(f.Input)
			}
		}
		f.Checked = c.Type == "bool" && f.Value == "true"
		out = append(out, f)
	}
	return out
}

// readSettings reads the settings posted for a recipe: the plain ones
// (config.<name>; empty means the default) and the secret ones
// (secret.<name>). A field the recipe does not declare as such is refused.
// With requireSecrets every secret setting must be given. Errors never
// quote a secret value.
func readSettings(rec *recipes.Recipe, form url.Values, requireSecrets bool) (cfg, secrets map[string]string, problem string) {
	for name := range form {
		key, isConfig := strings.CutPrefix(name, "config.")
		isSecret := false
		if !isConfig {
			if key, isSecret = strings.CutPrefix(name, "secret."); !isSecret {
				continue
			}
		}
		c, ok := rec.Config[key]
		if !ok || isSecret != c.Secret {
			return nil, nil, rec.Name + " has no setting called " + shorten(key) + "."
		}
	}
	cfg, secrets = map[string]string{}, map[string]string{}
	for _, k := range rec.ConfigOrder {
		c := rec.Config[k]
		if c.Secret {
			v := form.Get("secret." + k)
			if v == "" {
				if requireSecrets {
					return nil, nil, "Fill in " + k + "; this app needs it."
				}
				continue
			}
			if err := recipes.CheckSetting(rec, k, v); err != nil {
				return nil, nil, sentence(err.Error())
			}
			secrets[k] = v
			continue
		}
		if c.Type == "bool" {
			cfg[k] = "false"
			if form.Get("config."+k) != "" {
				cfg[k] = "true"
			}
			continue
		}
		if v := strings.TrimSpace(form.Get("config." + k)); v != "" {
			cfg[k] = v
		}
	}
	return cfg, secrets, ""
}

// needFields builds the credential selects for a recipe's needs. current
// is the credential the stack holds values of per need (the app page's
// update form); ref, when set, marks the requests already made for the
// app; picked holds what was posted (a form drawn again).
func (s *Server) needFields(r *http.Request, rec *recipes.Recipe, ref string, current, picked map[string]string) ([]needField, error) {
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
		seen := false
		for _, c := range all {
			if c.Type != n.Type || c.Orphaned() || !s.vault.Can(m, vault.ActionBind, c) {
				continue
			}
			label := c.Label + " (team)"
			if c.Personal() {
				label = c.Label + " (yours)"
			}
			f.Choices = append(f.Choices, credChoice{Value: c.ID, Label: label})
			seen = seen || c.ID == current[n.As]
		}
		if cur := current[n.As]; cur != "" && !seen {
			f.Choices = append([]credChoice{{Value: cur, Label: "Keep the one it uses now"}}, f.Choices...)
		}
		asks, err := s.vault.Askable(ctx, m, n.Type)
		if err != nil {
			return nil, err
		}
		for _, a := range asks {
			who := emails[a.Owner]
			if who == "" || a.ID == current[n.As] {
				continue
			}
			label := "Ask " + who + " to approve theirs"
			if ref != "" {
				if b, err := s.vault.BindingOf(ctx, m.TeamID, a.ID, ref); err == nil {
					if b.State == vault.BindingActive {
						label = "Use " + who + "'s (approved)"
					} else {
						label = "Wait for " + who + " to approve theirs (asked)"
					}
					if want == current[n.As] && current[n.As] == "" {
						want = "ask:" + a.ID
					}
				}
			}
			f.Asks = append(f.Asks, credChoice{Value: "ask:" + a.ID, Label: label})
		}
		if v, ok := picked[n.As]; ok {
			want = v
		}
		for i := range f.Choices {
			f.Choices[i].Selected = f.Choices[i].Value == want
		}
		for i := range f.Asks {
			f.Asks[i].Selected = f.Asks[i].Value == want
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
		out = append(out, "Also installs "+s.recipeTitle(q.Recipe)+" for this app to use.")
	}
	return out
}

func (s *Server) appNewPage(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canDeploy(r) {
		s.deployRefused(w)
		return
	}
	name := r.URL.Query().Get("recipe")
	if name == "" {
		s.renderMarket(w, r, in, http.StatusOK, "")
		return
	}
	rec, ok := s.marketRecipe(name)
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
	size, name := "", rec.Name
	for _, n := range recipes.SizeNames {
		if _, ok := rec.Sizes[n]; ok {
			size = n
			break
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
	if !s.teamSeesSizes(r) {
		// No size picker: the install asks for small (appCreate).
		rr.Sizes = nil
	}
	needs, err := s.needFields(r, rec, "", nil, picked)
	if err != nil {
		panic(err)
	}
	p := page{Title: "Install " + rr.Title, Account: st.account, CSRF: st.session.CSRF, Install: &row, Error: errMsg,
		Recipe: &rr, Name: name, ConfigFields: configFields(rec, form, false), NeedFields: needs, Deps: s.depsText(rec), CanDeploy: true,
		MaxAppName: gateway.MaxAppName}
	for _, f := range needs {
		p.Blocked = p.Blocked || f.Blocked
	}
	s.render(w, status, "app_new", p)
}

// --- one app ---

func (s *Server) appPage(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	if a.Template != "" {
		// A template install the console made has its own page: its steps,
		// retry and remove. One the workspace runs has only its state
		// there, so its app page stays.
		if ti, err := s.store.TemplateInstallByApp(member(r).TeamID, in.InstallID, a.ID); err == nil && !workspaceRuns(ti.MadeBy) {
			http.Redirect(w, r, "/installs/"+in.ID+"/templates/"+ti.ID, http.StatusSeeOther)
			return
		}
	}
	s.renderApp(w, r, in, c, a, http.StatusOK, "", controlNotice(r.URL.Query().Get("done"), a.Name))
}

func (s *Server) renderApp(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, status int, errMsg, notice string) {
	s.renderAppWith(w, r, in, c, a, status, errMsg, notice, nil)
}

// renderAppWith is renderApp with the admin login shown this once.
//
// The page reads the app list, the newest calls, the bundles (and this
// app's tool calls of the last 7 days) and the backup status at once. The
// app is drawn from the list when it is in it, so the freshness version
// (worked out from that same list and the newest calls) is never newer
// than what the page shows.
func (s *Server) renderAppWith(w http.ResponseWriter, r *http.Request, in *Install, c *client.Client, a gateway.App, status int, errMsg, notice string, login *shownLogin) {
	st := stateOf(r)
	// Settle this app's forget first, so the line never says it waits
	// for a change already live or declined (a read error keeps it).
	s.settleAppForget(r.Context(), st.member.TeamID, in.InstallID, a.ID)
	if n, err := s.store.heldForget(st.member.TeamID, in.InstallID, a.ID); err == nil && n > 0 {
		setHeldLine(w, s.heldLineFor(in, client.Held{Change: n}, appForgetWaitsText))
	}
	row := rowOf(*in)
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	var (
		apps                   []gateway.App
		calls, toolCalls       []gateway.Call
		bundle                 *gateway.Bundle
		backups                gateway.BackupStatus
		errA, errC, errB, errS error
		wg                     sync.WaitGroup
	)
	wg.Go(func() { apps, errA = c.ListApps(ctx) })
	wg.Go(func() { calls, errC = c.Calls(ctx, gateway.CallFilter{Limit: freshCalls}) })
	wg.Go(func() {
		bs, err := c.ListBundles(ctx)
		if errB = err; err != nil {
			return
		}
		b, ok := appToolBundle(a, bs)
		if !ok {
			return
		}
		page, err := cachedRead(s, ctx, in.ID, "toolcalls "+b.Name, func(ctx context.Context) (gateway.CallPage, error) {
			return c.CallPage(ctx, gateway.CallFilter{Bundle: b.Name, Since: appToolsSince(s.now()), Limit: appToolLimit, ExcludeInternal: true})
		})
		if errB = err; err == nil {
			bundle, toolCalls = &b, page.Calls
		}
	})
	wg.Go(func() { backups, errS = cachedRead(s, ctx, in.ID, "backups", c.BackupStatus) })
	// Logs and Requests (appmonitor.go): the log read only for members
	// who may read logs, and never for the 5 second refresh, which does
	// not swap the log list; the traffic of the window asked, and of the
	// last hour for Error responses when that is another window.
	mq := monitorQueryOf(r)
	gone := appGone(a.State)
	canLogs := s.canDeploy(r) && !gone
	var (
		logs             gateway.AppLogs
		traffic, hour    gateway.AppTraffic
		errL, errT, errH error
	)
	if canLogs && !passive(r) {
		wg.Go(func() { logs, errL = c.AppLogs(ctx, a.ID, mq.logQuery()) })
	}
	if !gone {
		trafficOf := func(window string) (gateway.AppTraffic, error) {
			return cachedRead(s, ctx, in.ID, "traffic "+a.ID+" "+window, func(ctx context.Context) (gateway.AppTraffic, error) {
				return c.AppTraffic(ctx, a.ID, window)
			})
		}
		wg.Go(func() { traffic, errT = trafficOf(mq.window()) })
		if mq.window() != "1h" {
			wg.Go(func() { hour, errH = trafficOf("1h") })
		}
	}
	wg.Wait()
	// Personal sign-in and roles (appsignin.go) come with the app's own
	// read, made for this page (loadApp), so a page drawn after a save
	// shows what was saved.
	signin := appSignin(a)
	if signin.PS != nil && !appGone(a.State) {
		// Before the freshness line is drawn, so it folds what this page
		// shows (signinwatch.go).
		s.signinBusy.seen(in.ID, a.ID, signin.PS.State, s.now())
	}
	if mq.window() == "1h" {
		hour, errH = traffic, errT
	}
	if errA == nil {
		for _, x := range apps {
			if x.ID == a.ID {
				a = x
				break
			}
		}
	}
	ar := s.appRowOf(r, in, a)
	p := page{Title: ar.Name, Account: st.account, CSRF: st.session.CSRF, Install: &row, App: &ar, Error: errMsg, Notice: notice,
		CanDeploy: s.canDeploy(r) && ar.Ours, Login: login, OwnHead: true, Wide: true}
	switch {
	case r.Method != http.MethodGet:
		// Drawn again after a POST: its poll would fetch the POST's
		// address, so it has no freshness line.
	case errA != nil || errC != nil:
		p.Fresh = s.freshCached(in)
	default:
		p.Fresh = s.freshPut(in, freshHash(apps, calls[:min(len(calls), freshCalls)]))
	}
	if p.CanDeploy && ar.NeedsSetup && ar.ManualSetup && ar.CanPublish {
		// The Finish setup form posts here and is redirected to the
		// stack's setup host; browsers check that redirect against this
		// page's form-action.
		if origin, ok := setupOrigin(in.URL); ok {
			w.Header().Set("Content-Security-Policy", cspWith(origin))
		}
		p.SetupNotice = s.setupNotice(r, c, a)
	}
	rec := unwired(s.recipes[a.Recipe], a)
	ref := appRef(in.InstallID, a.ID)
	current := map[string]string{}
	if ar.Ours {
		rows, err := s.store.AppCreds(st.member.TeamID, in.InstallID, a.ID)
		if err != nil {
			panic(err)
		}
		m := member(r)
		for _, cr := range rows {
			current[cr.Need] = cr.CredentialID
			acr := appCredRow{Need: cr.Need, State: "active"}
			acr.Label, acr.TypeTitle = s.credLabel(r, m, cr.CredentialID)
			b, err := s.vault.BindingOf(r.Context(), st.member.TeamID, cr.CredentialID, ref)
			if err != nil || b.State != vault.BindingActive {
				acr.State = "no longer allowed"
			}
			ar.Creds = append(ar.Creds, acr)
		}
		// Requests that wait for an owner, for needs the stack has nothing
		// new for yet.
		bs, err := s.vault.BindingsFor(r.Context(), st.member.TeamID, ref)
		if err != nil {
			panic(err)
		}
		for _, b := range bs {
			if b.State != vault.BindingRequested {
				continue
			}
			label, typ := s.credLabel(r, m, b.CredentialID)
			need := "?"
			if rec != nil {
				for _, n := range rec.Needs {
					if s.typeTitle(n.Type) == typ || n.Type == typ {
						need = n.As
					}
				}
			}
			ar.Waiting = append(ar.Waiting, need)
			ar.Creds = append(ar.Creds, appCredRow{Need: need, Label: label, TypeTitle: typ, State: "waiting for its owner"})
		}
	}
	if rec != nil && p.CanDeploy {
		var err error
		if p.NeedFields, err = s.needFields(r, rec, ref, current, nil); err != nil {
			panic(err)
		}
		p.ConfigFields = configFields(rec, nil, true)
	}
	var listed []gateway.App
	if errA == nil {
		listed = apps
	}
	var bst *gateway.BackupStatus
	if errS == nil {
		bst = &backups
	}
	p.AppV = s.appViewOf(r, in, a, listed, ar, bundle, toolCalls, errB == nil, bst)
	if open, ok := s.openChanges(r.Context(), c, a.Name); ok && !gone {
		p.AppV.Change = s.appChangeLine(in, open, a.Name)
	}
	p.AppV.Reach = s.reachBoxOf(r, in, a, ar.Ours)
	p.AppV.SignIn = s.signinBoxOf(r, in, a, ar.Ours, signin)
	s.signinOpen(r, p.AppV, a, signin)
	if !gone && !appGone(a.State) {
		base := "/installs/" + in.ID
		if canLogs {
			p.AppV.Logs = s.logsBoxOf(base, a, mq, logs, errL, passive(r))
		}
		p.AppV.Requests = s.requestsBoxOf(base, a, p.AppV.Tile, mq, traffic, errT, hour, errH, canLogs && p.AppV.Logs != nil)
		if p.CanDeploy && s.isSiteApp(a) {
			p.AppV.Upload = newUploadBox(base+"/apps/"+a.ID+"/upload", p.CSRF, "Upload a new version")
		}
	}
	s.render(w, status, "app", p)
}

// credLabel names a credential for the member: its label when they may see
// it, else whose it is; and its type's title. Never a value.
func (s *Server) credLabel(r *http.Request, m vault.Member, id string) (label, typ string) {
	if cred, err := s.vault.Get(r.Context(), m, id); err == nil {
		return cred.Label, s.typeTitle(cred.Type)
	}
	f, err := s.vault.FactsOf(r.Context(), m.TeamID, id)
	if err != nil {
		return "a deleted credential", ""
	}
	label = "a credential you cannot see"
	if f.Owner != 0 {
		if a, err := s.store.AccountByID(f.Owner); err == nil {
			label = "the one " + a.Email + " owns"
		}
	}
	return label, s.typeTitle(f.Type)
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

// keptUntilRe finds the day in the message a server on an older release
// keeps for a removed app whose data it deletes on that day ("removed; the
// data is kept until 2026-12-18"), the day its apps.list gives as
// data_kept_until. Newer servers keep the data until someone deletes it
// and give no day.
var keptUntilRe = regexp.MustCompile(`kept until (\d{4}-\d{2}-\d{2})`)

// dataKeptUntil is that day in words, or "" when msg has none.
func dataKeptUntil(msg string) string {
	m := keptUntilRe.FindStringSubmatch(msg)
	if m == nil {
		return ""
	}
	d, err := time.Parse(time.DateOnly, m[1])
	if err != nil {
		return ""
	}
	return d.Format(billingDate)
}
