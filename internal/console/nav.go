package console

import (
	"html/template"
	"net/http"
	"strings"
	"sync/atomic"
)

// navInfo is what the sidebar and the page header draw. render fills it in
// from the page's name and data, so no handler has to.
type navInfo struct {
	// Section is the sidebar item the page belongs to.
	Section string
	// Tab is the stack tab the page belongs to: Section, except the stack
	// overview, which has its own tab.
	Tab string
	// Team is the team's name; Stack is the install the page is about, or
	// the account's only install.
	Team  string
	Stack string
	// Base is "/installs/<id>" for Stack, or empty: the sidebar then links
	// to the pages that ask which stack.
	Base string
	// Member is true for an account with access to its team: only then does
	// the sidebar show the workspace. TeamNav adds Team (admins and
	// developers).
	Member  bool
	TeamNav bool
}

// pageSections maps each page to its sidebar item.
var pageSections = map[string]string{
	"home":              "overview",
	"overview":          "overview",
	"install":           "apps",
	"install_new":       "apps",
	"install_edit":      "apps",
	"install_remove":    "apps",
	"market":            "marketplace",
	"market_app":        "marketplace",
	"apps":              "apps",
	"app":               "apps",
	"app_domains":       "apps",
	"app_new":           "marketplace",
	"apps_cleanup":      "apps",
	"backups":           "backups",
	"map":               "map",
	"request":           "marketplace",
	"keys":              "connect",
	"key_created":       "connect",
	"key_revoke":        "connect",
	"calls":             "activity",
	"scans":             "builds",
	"servers":           "servers",
	"server_new":        "servers",
	"server":            "servers",
	"server_delete":     "servers",
	"team":              "team",
	"credentials":       "credentials",
	"credential_new":    "credentials",
	"credential_edit":   "credentials",
	"credential_delete": "credentials",
	"account":           "account",
	"admin":             "admin",
	"admin_servers":     "admin-servers",
	"ask":               "ask",
	"ask_conv":          "ask",
	"ask_metrics":       "ask",
	"ask_apps":          "ask",
	"ask_site":          "ask",
}

// navFor works out the sidebar and header for a page about to be drawn.
func (s *Server) navFor(name string, p *page) navInfo {
	n := navInfo{Section: pageSections[name]}
	n.Tab = n.Section
	if name == "install" {
		n.Tab = "overview"
	}
	if name == "server_delete" && strings.HasPrefix(p.Back, "/admin") {
		n.Section = "admin-servers"
	}
	if p.Hub != nil {
		n.Section = p.Hub.Section
	}
	if p.Account == nil {
		return n
	}
	n.Member = p.Account.TeamRole != ""
	n.TeamNav = p.Account.TeamRole == RoleAdmin || p.Account.TeamRole == RoleDeveloper
	if n.Member {
		n.Team = p.Account.TeamName
	}
	switch {
	case p.Install != nil:
		n.Stack, n.Base = p.Install.Name, "/installs/"+p.Install.ID
	case n.Member:
		// Only the account's own installs, by its id: the same query the
		// list pages use.
		if ins, err := s.store.ListInstalls(p.Account.ID); err == nil && len(ins) == 1 {
			n.Stack, n.Base = ins[0].Name, "/installs/"+ins[0].ID
		}
	}
	return n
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

// appTone is tone for an app's or a binding's state, where running and
// active are good news rather than work in progress.
func appTone(state string) string {
	if state == "running" || state == "active" {
		return "ok"
	}
	if state == "needs-setup" {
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

var templateFuncs = template.FuncMap{"tone": tone, "appTone": appTone, "cssURL": stylesheetURL, "hasDemo": hasDemoVideo}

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

// hubRoutes are the sidebar's way into each stack page when the account has
// no install or more than one. They take no id and show only the account's
// own installs.
var hubRoutes = []hubRoute{
	{"/apps", "Apps", hubInfo{"apps", "/apps", "Each stack runs its own apps. Pick one to see what is installed and what it is doing."}},
	{"/map", "Stack map", hubInfo{"map", "/map", "See how a stack's apps, platform tools and your AI fit together. Pick a stack."}},
	{"/marketplace", "Marketplace", hubInfo{"marketplace", "/market", "Install open-source apps from community recipes. Pick the stack to install them on."}},
	{"/connect", "Connect your AI", hubInfo{"connect", "/keys", "Give your AI one address and one key, and it can commit, fork, build and deploy. Pick the stack it should work on."}},
	{"/activity", "Activity", hubInfo{"activity", "/calls", "Every call your AI makes is logged. Pick a stack to see its calls."}},
	{"/builds", "Repositories & builds", hubInfo{"builds", "/scans", "Every push is scanned before it deploys. Pick a stack to see its repositories."}},
}

func (s *Server) hubPage(rt hubRoute) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st := stateOf(r)
		ins, err := s.store.ListInstalls(st.account.ID)
		if err != nil {
			panic(err)
		}
		hub := rt.hub
		p := page{Title: rt.title, Account: st.account, CSRF: st.session.CSRF, Hub: &hub}
		for _, in := range ins {
			p.Installs = append(p.Installs, rowOf(in))
		}
		s.render(w, http.StatusOK, "hub", p)
	}
}

// hasDemoVideo reports whether the homepage demo video is built into this
// binary; the "See it work" section shows only when it is.
func hasDemoVideo() bool {
	_, err := fontFS.ReadFile("static/hatchyard-demo.webm")
	return err == nil
}
