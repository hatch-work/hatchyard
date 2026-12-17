package console

import (
	"context"
	"html/template"
	"net/http"
	"strings"
	"sync/atomic"
	"unicode"
)

// navInfo is what the sidebar, the top bar and the page header draw.
// render fills it in from the page's name and data, so no handler has to.
type navInfo struct {
	// Section is the sidebar item the page belongs to.
	Section string
	// Team is the team's name; Stack is the workspace (install) the page
	// is about, or the account's only one.
	Team  string
	Stack string
	// StackShort tells Stack apart from another workspace with its name.
	StackShort string
	// Base is "/installs/<id>" for Stack, or empty: the sidebar then links
	// to the pages that ask which workspace.
	Base string
	// Member is true for an account with access to its team: only then does
	// the sidebar show the workspace. TeamNav adds Team & invites (admins
	// and developers).
	Member  bool
	TeamNav bool
	// BillingNav adds Billing: team admins only, and only while billing
	// is on.
	BillingNav bool
	// Domains adds Domains, where a team admin buys domains, when domain
	// buying is on.
	Domains bool
	// Role is the person's role in words, for the profile menu; Avatar is
	// the one they chose.
	Role   string
	Avatar Avatar
	// Switch is the workspace switcher: the account's own workspaces, the
	// only ones it can open.
	Switch []switchLink
	// Crumbs is the trail from the section down to this page, the page
	// itself last with no link; Back is the page one level up. Both are
	// empty on a section's own page.
	Crumbs []crumb
	Back   *crumb
	// Attention lights the bell: something on the team's overview needs a
	// look. It comes from the stored reads, never a gateway call.
	Attention bool
	// Overview is the sidebar's Overview item: the workspace's own overview
	// on a workspace's pages, else the team's. OverviewCurrent marks it when
	// this page is that one.
	Overview        string
	OverviewCurrent bool
	// BuildsCode shows Code & builds in the sidebar: only a workspace that
	// builds code has it. AppCount is the apps in the last stored read,
	// known only when one is stored. AddApps is where Add apps goes.
	BuildsCode    bool
	AppCount      int
	AppCountKnown bool
	AddApps       string
	// Network shows Private network in the sidebar, and VPN is the
	// header's VPN line: only while the workspace's private network is on
	// (the console's copy, network.go), and VPN only for a viewer with a
	// VPN device there.
	Network bool
	VPN     *vpnIndicator
}

// crumb is one step of a breadcrumb trail.
type crumb struct{ Label, Href string }

// switchLink is one workspace in the switcher.
type switchLink struct {
	Name, Href string
	// Short tells it apart from another workspace with the same name.
	Short   string
	Current bool
}

// pageSections maps each page to its sidebar item.
var pageSections = map[string]string{
	"home":              "overview",
	"suggest":           "suggest",
	"report":            "report",
	"access":            "apps",
	"overview":          "overview",
	"install":           "overview",
	"install_new":       "",
	"billing":           "billing",
	"billing_plans":     "billing",
	"billing_confirm":   "billing",
	"domains":           "domains",
	"domains_buy":       "domains",
	"domain":            "domains",
	"install_edit":      "",
	"install_remove":    "",
	"server_power":      "",
	"market":            "marketplace",
	"market_app":        "marketplace",
	"marketplace":       "marketplace",
	"apps":              "apps",
	"app":               "apps",
	"app_domains":       "apps",
	"app_env":           "apps",
	"app_new":           "marketplace",
	"apps_cleanup":      "apps",
	"templates":         "apps",
	"template_run":      "apps",
	"template_new":      "marketplace",
	"backups":           "backups",
	"request":           "marketplace",
	"keys":              "connect",
	"key_created":       "connect",
	"key_revoke":        "connect",
	"calls":             "activity",
	"changes":           "changes",
	"scans":             "builds",
	"servers":           "hosting",
	"server_new":        "hosting",
	"server":            "hosting",
	"server_delete":     "hosting",
	"admin_servers":     "hosting",
	"admin_server":      "hosting",
	"ops_device":        "hosting",
	"team":              "team",
	"credentials":       "credentials",
	"credential_new":    "credentials",
	"credential_edit":   "credentials",
	"credential_delete": "credentials",
	"account":           "account",
	"admin":             "admin",
	"health":            "admin-health",
	"admin_testruns":    "admin-testruns",
	"admin_testrun":     "admin-testruns",
	"search":            "",
	"network":           "network",
}

// sectionSubs are the sections that live inside a workspace, with the
// page under /installs/<id> each opens. The switcher keeps a person in
// the same section when they change workspace.
var sectionSubs = map[string]string{
	"apps": "/apps", "marketplace": "/market", "builds": "/scans",
	"backups": "/backups", "activity": "/calls", "connect": "/keys", "changes": "/changes", "network": "/network",
}

// sectionRoot is the label and address of a section's own page, the first
// step of a trail.
func (n navInfo) sectionRoot() crumb {
	label := map[string]string{"apps": "Apps", "marketplace": "Add apps", "builds": "Code & builds",
		"backups": "Backups", "activity": "Activity", "connect": "Connect your AI", "credentials": "Credentials",
		"hosting": "Hosting", "team": "Team & invites", "admin": "People & invites", "overview": "Overview",
		"billing": "Billing", "domains": "Domains", "changes": "Changes", "network": netTitle}[n.Section]
	href := map[string]string{"marketplace": "/marketplace", "connect": "/connect", "builds": "/builds", "activity": "/activity",
		"credentials": "/credentials", "hosting": "/servers", "team": "/team", "admin": "/admin", "overview": "/workspaces",
		"billing": "/billing", "domains": "/domains", "changes": "/changes"}[n.Section]
	if sub, ok := sectionSubs[n.Section]; ok {
		if n.Base != "" {
			href = n.Base + sub
		} else if href == "" {
			href = sub
		}
	}
	return crumb{label, href}
}

// navFor works out the sidebar, top bar and header for a page about to be
// drawn.
func (s *Server) navFor(ctx context.Context, name string, p *page) navInfo {
	n := navInfo{Section: pageSections[name]}
	if p.Hub != nil {
		n.Section = p.Hub.Section
	}
	if p.Account == nil {
		return n
	}
	n.Member = p.Account.TeamRole != ""
	n.TeamNav = p.Account.TeamRole == RoleAdmin || p.Account.TeamRole == RoleDeveloper
	n.BillingNav = s.billingOn() && p.Account.TeamRole == RoleAdmin
	n.Domains = s.domainsOn() && p.Account.TeamRole == RoleAdmin
	n.Avatar = accountAvatar(p.Account)
	n.Role = "No team access"
	if n.Member {
		n.Team = p.Account.TeamName
		n.Role = "Team " + string(p.Account.TeamRole)
	}
	if p.Account.Admin {
		n.Role += " · site admin"
	}
	switch {
	case p.Install != nil:
		// Inside a workspace the bell is about that workspace.
		n.Attention = s.workspaceNeedsAttention(p.Account, p.Install.ID)
	case p.Overview != nil && !p.Overview.Filtered:
		n.Attention = len(p.Overview.Attention) > 0
	default:
		n.Attention = s.teamNeedsAttention(p.Account)
	}
	var current string
	var shown *Install
	if p.Install != nil {
		n.Stack, n.Base, current = p.Install.Name, "/installs/"+p.Install.ID, p.Install.ID
		shown = &Install{ID: p.Install.ID, InstallID: p.Install.Install}
	}
	if n.Member {
		// Only the team's installs, by its id: the same query the list
		// pages use.
		if ins, err := s.store.ListInstalls(p.Account.TeamID); err == nil {
			if p.Install == nil && len(ins) == 1 {
				n.Stack, n.Base = ins[0].Name, "/installs/"+ins[0].ID
				shown = &ins[0]
			}
			short := s.shortIDs(p.Account.TeamID, ins)
			n.StackShort = short[current]
			for _, in := range ins {
				sub := sectionSubs[n.Section]
				if n.Section == "network" && !s.networkShown(ctx, &in) {
					sub = "" // its network is off: its overview, not a page saying so
				}
				n.Switch = append(n.Switch, switchLink{Name: in.Name, Short: short[in.ID], Href: "/installs/" + in.ID + sub, Current: in.ID == current})
			}
		}
	}
	n.AddApps = "/marketplace"
	if n.Base != "" {
		n.AddApps = n.Base + "/market"
	}
	if n.Member && shown != nil {
		n.BuildsCode = s.workspaceBuildsCode(p.Account.TeamID, shown)
		n.AppCount, n.AppCountKnown = s.workspaceAppCount(shown)
		// The release check needs the row's address: load it whole.
		full, err := s.store.Install(p.Account.TeamID, shown.ID)
		if n.Network = err == nil && s.networkShown(ctx, &full); n.Network {
			n.VPN = s.vpnIndicatorFor(shown.ID, p.Account.ID)
		}
	}
	n.Overview = "/workspaces"
	if p.Install != nil {
		n.Overview = "/installs/" + p.Install.ID
	}
	switch name {
	case "home", "overview":
		n.OverviewCurrent = n.Overview == "/workspaces"
	case "install":
		n.OverviewCurrent = p.Install != nil && n.Overview == "/installs/"+p.Install.ID
	}
	n.Crumbs = s.crumbsFor(name, p, n)
	if len(n.Crumbs) > 1 {
		n.Back = &n.Crumbs[len(n.Crumbs)-2]
	}
	return n
}

// crumbsFor is the trail down to a page below a section's own page, or nil
// for a section's own page.
func (s *Server) crumbsFor(name string, p *page, n navInfo) []crumb {
	root := n.sectionRoot()
	here := crumb{Label: p.Title}
	switch name {
	case "app", "apps_cleanup", "templates", "key_created", "key_revoke", "domains_buy", "domain",
		"credential_new", "credential_edit", "credential_delete", "server", "server_new", "admin_servers":
		return []crumb{root, here}
	case "admin_server":
		return []crumb{root, {"Servers", "/admin/servers"}, here}
	case "admin_testrun":
		return []crumb{root, {"Test runs", "/admin/testruns"}, here}
	case "server_delete":
		if strings.HasPrefix(p.Back, "/admin") {
			return []crumb{root, {"Servers", "/admin/servers"}, here}
		}
		if p.Order != nil {
			return []crumb{root, {p.Order.Name, "/servers/" + p.Order.ID}, here}
		}
		return []crumb{root, here}
	case "app_domains", "app_env":
		if p.App != nil && p.App.ID != "" {
			label := map[string]string{"app_domains": "Domains", "app_env": "Environment"}[name]
			return []crumb{root, {p.App.Name, n.Base + "/apps/" + p.App.ID}, {Label: label}}
		}
		return []crumb{root, here}
	case "template_run":
		return []crumb{root, {"Template installs", n.Base + "/templates"}, here}
	case "market_app":
		// The item page draws its own single way back: the breadcrumb on
		// the public listing, a link to the workspace's marketplace on a
		// workspace's own listing.
		return nil
	case "app_new":
		if p.Recipe != nil {
			return []crumb{root, {"Building blocks", n.Base + "/market#blocks-h"}, {p.Recipe.Title, n.Base + "/market/" + p.Recipe.Name}, {Label: "Install"}}
		}
		return []crumb{root, here}
	case "template_new":
		if p.Tmpl != nil {
			return []crumb{root, {"Templates", n.Base + "/market#templates-h"}, {p.Tmpl.Title, n.Base + "/market/templates/" + p.Tmpl.Template}, {Label: "Install"}}
		}
		return []crumb{root, here}
	case "request":
		return []crumb{root, here}
	case "billing_plans":
		// Change plan is below Billing; Choose a plan, for a team with
		// no plan, is a page of its own.
		if p.ChangePlan {
			return []crumb{root, here}
		}
	case "install_edit", "install_remove", "server_power":
		if p.Install != nil {
			return []crumb{{"All workspaces", "/workspaces"}, {p.Install.Name, "/installs/" + p.Install.ID}, here}
		}
	case "install_new":
		if p.Account.Admin {
			return []crumb{{"Hosting", "/servers"}, here}
		}
		return []crumb{{"All workspaces", "/workspaces"}, here}
	}
	return nil
}

// initials are up to two letters from an email address's name part, for
// the profile button.
func initials(email string) string {
	local, _, _ := strings.Cut(email, "@")
	var out []rune
	for _, part := range strings.FieldsFunc(local, func(r rune) bool { return r == '.' || r == '_' || r == '-' || r == '+' }) {
		for _, r := range part {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				out = append(out, unicode.ToUpper(r))
				break
			}
		}
		if len(out) == 2 {
			break
		}
	}
	if len(out) == 0 {
		return "?"
	}
	return string(out)
}

// tone picks a status pill's colour from the words of a state.
func tone(state string) string {
	v := strings.ToLower(state)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(v, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("fail", "block", "refus", "error", "revoked", "turned off", "expired", "denied"):
		return "bad"
	case has("ready", "done", "clean", "installed", "success") || v == "on" || v == "ok":
		return "ok"
	case has("pending", "running", "install", "starting", "creating", "booting", "waiting", "deleting", "queued", "open", "started", "limited"):
		return "warn"
	}
	return "neutral"
}

// appTone is tone for a binding's state, where running and active are
// good news rather than work in progress. An app's state takes shownTone.
func appTone(state string) string {
	if state == "running" || state == "active" {
		return "ok"
	}
	switch state {
	case "needs-setup":
		return "warn"
	}
	return tone(state)
}

// cssURL is the stylesheet's address with a hash of its bytes, set when the
// console loads its files, so every build links a fresh address.
var cssURL atomic.Value

func stylesheetURL() string {
	if v, ok := cssURL.Load().(string); ok {
		return v
	}
	return "/static/app.css"
}

var templateFuncs = template.FuncMap{"goLiveTitle": func() string { return goLiveTitle }, "goLiveLead": func() string { return goLiveLead },
	"goLiveOpen": func() string { return goLiveOpen }, "goLiveMissing": func() string { return goLiveMissing }, "goLiveAdd": func() string { return goLiveAdd },
	"addFormAddress": func() string { return addFormAddress }, "addFormPattern": func() string { return addFormPattern }, "addFormOnline": func() string { return addFormOnline },
	"uptimeTitle": func() string { return uptimeTitle },
	"tone":        tone, "appTone": appTone, "stateLabel": stateLabel, "shownTone": shownTone, "stClass": stClass, "requestLabel": requestLabel, "requestTone": requestTone, "cssURL": stylesheetURL, "script": scriptURL, "hasDemo": hasDemoVideo,
	"healthCount": healthCount, "healthStat": healthStat, "issueLink": issueLink,
	"toolCount": func(n int) string { return plainCount(n, "tool", "tools") }, "initial": iconInitial, "sourceLabel": sourceLabel, "keysWord": keysWord,
	"partCount": func(n int) string { return plainCount(n, "part", "parts") }}

// iconInitial is the letter an icon tile shows for something with no icon
// of its own: the first letter or digit of its name, in capitals.
func iconInitial(name string) string {
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return string(unicode.ToUpper(r))
		}
	}
	return "?"
}

// hubInfo is a page that asks which stack to open a section on.
type hubInfo struct {
	Section string
	Sub     string // the install page under /installs/<id>
	Lead    string
}

type hubRoute struct {
	path  string
	title string
	hub   hubInfo
}

// hubRoutes are the sidebar's way into each workspace page when the
// account has no install or more than one. They take no id and show only the account's
// own installs.
var hubRoutes = []hubRoute{
	{"/apps", "Apps", hubInfo{"apps", "/apps", "Each workspace runs its own apps. Pick one to see what is installed and what it is doing."}},
	{"/connect", "Connect your AI", hubInfo{"connect", "/keys", "Connect an MCP client with this workspace's MCP address and an API key. Pick the workspace."}},
	{"/activity", "Activity", hubInfo{"activity", "/calls", "Every MCP tool call is recorded. Pick a workspace to see its calls."}},
	{"/changes", "Changes", hubInfo{"changes", "/changes", "Changes wait for approval, then go live in your team's windows. Pick a workspace to see its changes."}},
	{"/builds", "Code & builds", hubInfo{"builds", "/scans", "Every push is scanned before it deploys. Pick a workspace to see its repositories."}},
	{"/backups", "Backups", hubInfo{"backups", "/backups", "Each workspace backs up its own apps and data. Pick a workspace to see its backups."}},
}

func (s *Server) hubPage(rt hubRoute) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st := stateOf(r)
		ins, err := s.store.ListInstalls(st.member.TeamID)
		if err != nil {
			panic(err)
		}
		hub := rt.hub
		p := page{Title: rt.title, Account: st.account, CSRF: st.session.CSRF, Hub: &hub, TeamAdmin: st.member.Role == RoleAdmin}
		if hub.Section == "builds" {
			// Only a workspace that builds code has Code & builds.
			var code []Install
			for i := range ins {
				if s.workspaceBuildsCode(st.member.TeamID, &ins[i]) {
					code = append(code, ins[i])
				}
			}
			ins = code
		}
		p.Installs = s.installRows(st.member.TeamID, ins)
		s.render(w, http.StatusOK, "hub", p)
	}
}

// hasDemoVideo reports whether the homepage demo video is built into this
// binary; the "See it work" section shows only when it is.
func hasDemoVideo() bool {
	_, err := fontFS.ReadFile("static/hatchyard-demo.webm")
	return err == nil
}
