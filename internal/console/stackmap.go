package console

// The stack map: one page that shows how a stack's parts fit together. The
// gateway your AI connects to, the platform tools (Gitea, Jenkins, ArgoCD,
// the registry), the apps from the marketplace and the services each app
// brings with it, with the lines between them.
//
// The diagram is an <svg> drawn by the template from a layout computed
// here: fixed rows (gateway, platform, apps, what the apps bring), each
// centred, no scripts and no style attributes, so it passes the console's
// Content-Security-Policy. Every colour and line weight comes from classes
// in app.css. A text list under the diagram says the same in words.
//
// The page never shows an id, and never an address that holds the server's
// IP: a stack with a domain of its own shows its tools' and apps' full
// addresses; one without shows names only.

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/vault"
)

// Layout, in SVG user units (1 unit = 1 CSS pixel at full width).
const (
	mapNodeW     = 168
	mapNodeH     = 76
	mapGatewayW  = 248
	mapGapX      = 20
	mapGapY      = 96 // between rows
	mapLineGap   = 36 // between wrapped lines of one row
	mapMargin    = 40 // left and right; the left one holds the AI's bus line
	mapTop       = 20
	mapPerLine   = 5
	mapMaxApps   = 10 // apps drawn; the list has them all
	mapNameChars = 19
)

// platformOrder puts the tools that talk to each other side by side, so
// the lines between them stay short: the registry next to Jenkins, which
// sends it images; Jenkins next to Gitea, which sends it pushes; ArgoCD on
// Gitea's other side. Jenkins is drawn only where it is installed: builds
// run in the gateway's build queue otherwise.
var platformOrder = []string{"registry", "jenkins", "gitea", "argocd"}

var platformTitles = map[string]string{"registry": "Registry", "jenkins": "Jenkins", "gitea": "Gitea", "argocd": "ArgoCD", "rollouts": "Argo Rollouts"}

// platformRoles says what each platform tool does, in words.
var platformRoles = map[string]string{
	"registry": "Keeps the container images built from your repositories. Reached only inside the workspace.",
	"jenkins":  "Builds and scans the code in Gitea on every push, then hands the image to the registry.",
	"gitea":    "Hosts your Git repositories, pull requests and issues.",
	"argocd":   "Deploys from the repositories in Gitea and keeps what runs equal to what Git says.",
}

// platformLinks are the lines between platform tools: from, to, label and
// the sentence the list uses.
var platformLinks = []struct{ from, to, label, words string }{
	{"jenkins", "gitea", "webhook", "Gitea tells Jenkins about every push (webhook)"},
	{"jenkins", "registry", "images", "Jenkins pushes the images it builds to the registry"},
	{"argocd", "gitea", "repository", "ArgoCD reads what to deploy from a repository in Gitea"},
}

// mapNode is one box of the diagram and one entry of the list under it. It
// has no id field: Key is a layout name made from public names only.
type mapNode struct {
	Key   string
	Kind  string // gateway, platform, app or dep
	Name  string
	Short string // the name cut to fit the box
	Kind2 string // the small line in the box: "PLATFORM · PUBLIC"
	// Note, when set, takes the small line's place: a few words a
	// template says about this part ("your data").
	Note string
	// Share says, for a dependency, whether it is a database on the
	// server's shared instance or the app's own, in words.
	Share string
	State string
	Tone  string
	// Public is true when the part has a public address.
	Public    bool
	Tools     int
	Role      string
	Links     []string
	Creds     []string
	CredsNote string
	Addresses []string
	// Open are links to open it: its full addresses on a stack with a domain
	// of its own, else "Open <name>" through the console's /open/ route.
	Open      []mapLink
	ToolsText string
	// ToolGroups are every AI tool it gives, by what each may do.
	ToolGroups   []mapToolGroup
	ToolsSummary string // "Show the 5 tools"
	// ToolsUnknown is true when the gateway's tools could not be read.
	ToolsUnknown bool
	Scan         string
	// Drawn is false for an app past mapMaxApps: listed, not drawn.
	Drawn bool
	// Geometry, set by layout.
	X, Y, W, H             int
	NameX, NameY           int
	DotX, DotY, StateX     int
	StateY, KindX, KindY   int
	ToolsX, ToolsY         int
	ToolsLabel             string
	TitleText              string
	CenterX, Bottom, Right int
}

// mapLink is a link the list shows: where it goes and its text.
type mapLink struct{ Href, Text string }

// mapToolGroup is the AI tools of one scope: "Read" and the tool names.
type mapToolGroup struct {
	Label string
	Names []string
}

// mapEdge is one line. Path is SVG path data made here from numbers only.
type mapEdge struct {
	From, To string
	Kind     string // tools, flow or dep
	Label    string
	Path     string
	TagX     int
	TagY     int
	TagW     int
	TextX    int
	TextY    int
}

// stackMap is the whole diagram.
type stackMap struct {
	Nodes  []*mapNode
	Edges  []mapEdge
	W, H   int
	Label  string
	Hidden int  // apps listed but not drawn
	Bare   bool // drawn under another heading, so no "Diagram" heading of its own
	// Removed is how many removed apps were left out; RemovedText says so.
	Removed     int
	RemovedText string
	// NoDomain is true when the stack has no domain of its own, so no
	// addresses are shown.
	NoDomain bool
	// Readme, when set, is a note on the canvas that links to the full
	// guide (a template's generated doc).
	Readme *mapReadme
}

// mapReadme is the README note drawn in the top right of a template's map.
type mapReadme struct {
	Href                string
	X, Y, W, H          int
	NameX, NameY, MemoY int
}

// addReadme puts the README note in the top right corner, beside the
// gateway, widening the canvas when the gateway leaves no room.
func (m *stackMap) addReadme(href string) {
	const w, h = 132, 50
	r := &mapReadme{Href: href, W: w, H: h, Y: mapTop}
	right := 0
	for _, n := range m.Nodes {
		if n.Drawn && n.Y < mapTop+h+8 && n.Right > right {
			right = n.Right
		}
	}
	r.X = m.W - mapMargin/2 - w
	if r.X < right+24 {
		r.X = right + 24
		m.W = r.X + w + mapMargin/2
	}
	r.NameX, r.NameY, r.MemoY = r.X+14, r.Y+22, r.Y+39
	m.Readme = r
}

// mapInput is everything the map is drawn from, already read from the
// gateway and the console's own records.
type mapInput struct {
	Stack       string
	Reached     bool
	BundlesRead bool
	Bundles     []gateway.Bundle
	Requests    []gateway.InstallRequest
	AppsRead    bool
	Apps        []mapAppIn
	ScansRead   bool
	Scans       []gateway.Scan
	// Platform describes the bundles the console's catalog knows.
	Platform map[string]platformInfo
	// HasDomain is true when the stack has a domain of its own (not one made
	// from the server's IP): only then are full addresses shown.
	HasDomain bool
}

type platformInfo struct {
	Public bool
	Hosts  []string
	// URLs are links to open it: the console's own /open/ address, never the
	// tool's host (see openTool).
	URLs []string
	// Full are its full public addresses (https://gitea.example.com), shown
	// only on a stack with a domain of its own.
	Full []string
}

// mapAppIn is one app with what the console knows about it.
type mapAppIn struct {
	App        gateway.App
	Title      string
	Public     bool
	Prefixes   []string // the recipe's host prefixes
	Deps       []mapDepIn
	BuildRepo  string // org/name when the recipe builds from Git
	NeedsSetup bool
	Creds      []string
	CredsNote  string
}

// mapDepIn is one requires entry of an app's recipe: Shared when it is a
// database on the server's shared instance, Words what the app page says
// of it ("Shared database on this server").
type mapDepIn struct {
	As, Title, Words string
	Shared           bool
}

// --- building ---

// mapNameRe is a bundle name the map draws.
var mapNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

func mapCut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// ipLike finds an IPv4 address written with dots or dashes (as in sslip.io
// names), or something that looks like IPv6.
var ipLike = regexp.MustCompile(`\d{1,3}[.-]\d{1,3}[.-]\d{1,3}[.-]\d{1,3}|[0-9a-fA-F]{0,4}:[0-9a-fA-F]{0,4}:[0-9a-fA-F:]*`)

// addressName is a public host as the map may show it: the host name when
// it carries no IP address, else only its first label.
func addressName(host string) string {
	if !hostShownRe.MatchString(host) {
		return ""
	}
	if !ipBasedHost(host) {
		return host
	}
	first, _, _ := strings.Cut(host, ".")
	if first == "" || ipLike.MatchString(first) {
		return ""
	}
	return first + " (on your workspace's address)"
}

// appMapState is the state words for an app.
func appMapState(a mapAppIn) (string, string) {
	switch a.App.State {
	case "running":
		if a.NeedsSetup {
			return "needs setup", "warn"
		}
		return "running", "ok"
	case "installing":
		return "installing", "warn"
	case "removing":
		return "removing", "warn"
	case "failed":
		return "failed", "bad"
	case "sleeping":
		// No visits for a while; the next one wakes it.
		return "sleeping", "neutral"
	case "waking":
		// A visit woke it; it is starting.
		return "waking", "neutral"
	case "removed":
		return "removed", "neutral"
	case "new":
		if a.NeedsSetup {
			return "needs setup", "warn"
		}
		return "not deployed yet", "neutral"
	}
	if a.NeedsSetup {
		return "needs setup", "warn"
	}
	return shorten(a.App.State), tone(a.App.State)
}

// scopeOrder is the order the scopes of a bundle are listed in; any other
// scope follows, by name.
var scopeOrder = []string{"read", "write", "deploy", "admin"}

// toolGroups is every AI tool of a bundle, grouped by scope in scopeOrder.
// Only names in the bundle's Tools count: a scope naming a tool the bundle
// does not have leaves it out. Tools in no scope come last, as "Tools" when
// the bundle has no scopes at all, else as "Other".
func toolGroups(b gateway.Bundle) []mapToolGroup {
	rank := func(s string) int {
		for i, o := range scopeOrder {
			if s == o {
				return i
			}
		}
		return len(scopeOrder)
	}
	has := map[string]bool{}
	for _, t := range b.Tools {
		has[t.Name] = true
	}
	scopes := make([]string, 0, len(b.Scopes))
	for s, names := range b.Scopes {
		for _, n := range names {
			if has[n] {
				scopes = append(scopes, s)
				break
			}
		}
	}
	sort.Slice(scopes, func(i, j int) bool {
		if ri, rj := rank(scopes[i]), rank(scopes[j]); ri != rj {
			return ri < rj
		}
		return scopes[i] < scopes[j]
	})
	var out []mapToolGroup
	inScope := map[string]bool{}
	for _, s := range scopes {
		g := mapToolGroup{Label: scopeLabel(s)}
		for _, n := range b.Scopes[s] {
			if !has[n] || inScope[n] {
				continue
			}
			inScope[n] = true
			g.Names = append(g.Names, shorten(n))
		}
		out = append(out, g)
	}
	var rest []string
	seen := map[string]bool{}
	for _, t := range b.Tools {
		if t.Name == "" || inScope[t.Name] || seen[t.Name] {
			continue
		}
		seen[t.Name] = true
		rest = append(rest, shorten(t.Name))
	}
	if len(rest) > 0 {
		label := "Other"
		if len(scopes) == 0 {
			label = "Tools"
		}
		out = append(out, mapToolGroup{Label: label, Names: rest})
	}
	return out
}

// scopeLabel is a scope name as people read it: "read" is "Read".
func scopeLabel(s string) string {
	s = shorten(s)
	r, size := utf8.DecodeRuneInString(s)
	return strings.ToUpper(string(r)) + s[size:]
}

// setTools gives a node its tool groups and the words that open them.
func (n *mapNode) setTools(groups []mapToolGroup) {
	n.ToolGroups = groups
	c := 0
	for _, g := range groups {
		c += len(g.Names)
	}
	switch c {
	case 0:
	case 1:
		n.ToolsSummary = "Show the tool"
	default:
		n.ToolsSummary = "Show the " + strconv.Itoa(c) + " tools"
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

func scanWords(sc gateway.Scan) string {
	v := shorten(sc.Verdict)
	if sc.Blocking {
		v += ", deploy stopped"
	}
	return v + " (" + day(sc.ReceivedAt) + ")"
}

// buildStackMap turns what was read into nodes, lines and a layout. The
// same input always gives the same map, whatever order the gateway listed
// things in.
func buildStackMap(in mapInput) *stackMap {
	m := &stackMap{}
	tools := map[string]gateway.Bundle{}
	for _, b := range in.Bundles {
		tools[b.Name] = b
	}
	total := 0
	for _, b := range in.Bundles {
		total += len(b.Tools)
	}
	m.NoDomain = !in.HasDomain

	// The gateway.
	gw := &mapNode{Key: "gateway", Kind: "gateway", Name: "Gateway", Drawn: true,
		Role: "Your AI connects here: one address and one key. Every tool call goes through it and is logged."}
	gw.Kind2 = "YOUR AI CONNECTS HERE"
	if in.Reached {
		gw.State, gw.Tone = "online", "ok"
	} else {
		gw.State, gw.Tone = "not reachable", "bad"
	}
	gw.Tools = total
	gw.ToolsText = plural(total, "AI tool", "AI tools") + " in all"
	if !in.BundlesRead {
		gw.ToolsText = "Not known right now."
	}
	gw.CredsNote = "Keys for your AI are on the Connect your AI page."
	gw.ToolsUnknown = !in.BundlesRead
	var own []mapToolGroup
	for _, n := range gatewayBundles {
		own = append(own, toolGroups(tools[n])...)
	}
	gw.setTools(own)
	m.Nodes = append(m.Nodes, gw)

	// Platform tools: registered bundles, and ones being installed or that
	// failed to install, from the newest request for each.
	latest := map[string]gateway.InstallRequest{}
	reqs := append([]gateway.InstallRequest(nil), in.Requests...)
	sort.SliceStable(reqs, func(i, j int) bool { return reqs[i].CreatedAt.After(reqs[j].CreatedAt) })
	for _, q := range reqs {
		if q.Kind == "recipe" || q.Bundle == "" {
			continue
		}
		if _, seen := latest[q.Bundle]; !seen {
			latest[q.Bundle] = q
		}
	}
	names := map[string]bool{}
	for n := range tools {
		names[n] = true
	}
	for n, q := range latest {
		if q.State == "pending" || q.State == "running" || q.State == "failed" {
			names[n] = true
		}
	}
	for _, n := range gatewayBundles { // the gateway's own tools
		delete(names, n)
	}
	var plat []string
	for _, n := range platformOrder {
		if names[n] {
			plat = append(plat, n)
			delete(names, n)
		}
	}
	var rest []string
	for n := range names {
		if mapNameRe.MatchString(n) {
			rest = append(rest, n)
		}
	}
	sort.Strings(rest)
	plat = append(plat, rest...)
	byKey := map[string]*mapNode{"gateway": gw}
	for _, n := range plat {
		b, registered := tools[n]
		title := platformTitles[n]
		if title == "" {
			title = n
		}
		node := &mapNode{Key: "platform:" + n, Kind: "platform", Name: title, Drawn: true, Role: platformRoles[n]}
		if node.Role == "" {
			node.Role = "A platform tool installed in this workspace."
		}
		q, asked := latest[n]
		switch {
		case asked && (q.State == "pending" || q.State == "running"):
			node.State, node.Tone = "installing", "warn"
			if q.Action == "remove" {
				node.State = "removing"
			}
		case registered:
			node.State, node.Tone = "running", "ok"
		case asked && q.State == "failed":
			node.State, node.Tone = "failed", "bad"
		default:
			node.State, node.Tone = "not known", "neutral"
		}
		info := in.Platform[n]
		node.Public = info.Public
		switch {
		case in.HasDomain && len(info.Full) > 0:
			for _, u := range info.Full {
				node.Open = append(node.Open, mapLink{Href: u, Text: u})
			}
		case len(info.URLs) > 0:
			node.Open = []mapLink{{Href: info.URLs[0], Text: "Open " + title}}
		default:
			for _, h := range info.Hosts {
				node.Addresses = append(node.Addresses, h+" (on your workspace's address)")
			}
		}
		node.Tools = len(b.Tools)
		node.ToolsText = plural(node.Tools, "AI tool", "AI tools")
		node.ToolsUnknown = !in.BundlesRead
		node.setTools(toolGroups(b))
		node.CredsNote = "Set up by the workspace itself: none to bind."
		node.Scan = "Not scanned: platform tools come from pinned releases."
		if n == "jenkins" {
			node.Scan = "No scans yet."
			if !in.ScansRead {
				node.Scan = "Not known right now."
			} else if len(in.Scans) > 0 {
				newest := in.Scans[0]
				for _, sc := range in.Scans {
					if sc.ReceivedAt.After(newest.ReceivedAt) || (sc.ReceivedAt.Equal(newest.ReceivedAt) && sc.Repo < newest.Repo) {
						newest = sc
					}
				}
				node.Scan = plural(len(in.Scans), "repository", "repositories") + " scanned; the newest: " + scanWords(newest)
			}
		}
		m.Nodes = append(m.Nodes, node)
		byKey[node.Key] = node
	}

	// Apps, by name, and what each brings with it. Removed apps are left
	// out: the page says how many.
	var apps []mapAppIn
	for _, a := range in.Apps {
		if a.App.State == "removed" {
			m.Removed++
			continue
		}
		apps = append(apps, a)
	}
	if m.Removed > 0 {
		m.RemovedText = plural(m.Removed, "removed app is", "removed apps are") + " not shown."
	}
	sort.SliceStable(apps, func(i, j int) bool {
		if apps[i].App.Name != apps[j].App.Name {
			return apps[i].App.Name < apps[j].App.Name
		}
		return apps[i].App.CreatedAt.Before(apps[j].App.CreatedAt)
	})
	var appNodes, depNodes []*mapNode
	for i, a := range apps {
		name := shorten(a.App.Name)
		node := &mapNode{Key: "app:" + strconv.Itoa(i), Kind: "app", Name: name, Drawn: i < mapMaxApps, Public: a.Public,
			Role: a.Title + ", from the marketplace."}
		node.State, node.Tone = appMapState(a)
		for _, h := range a.App.Hosts {
			v := addressName(h)
			switch {
			case v == "":
			case in.HasDomain && v == h:
				node.Open = append(node.Open, mapLink{Href: "https://" + h, Text: "https://" + h})
			default:
				node.Addresses = append(node.Addresses, v)
			}
		}
		if len(node.Addresses) == 0 && len(node.Open) == 0 && a.Public {
			for _, p := range a.Prefixes {
				node.Addresses = append(node.Addresses, p+" (once it runs)")
			}
		}
		node.Creds, node.CredsNote = a.Creds, a.CredsNote
		node.ToolsUnknown = !in.BundlesRead
		if b, ok := tools[a.App.Name]; ok && a.App.Name != "apps" {
			node.Tools = len(b.Tools)
			node.setTools(toolGroups(b))
			node.ToolsText = plural(node.Tools, "AI tool", "AI tools") + " of its own"
		} else if _, ok := tools["apps"]; ok {
			node.ToolsText = "None of its own. Your AI can see, install and remove it with the gateway's app tools."
		} else {
			node.ToolsText = "None."
		}
		switch {
		case a.BuildRepo == "":
			node.Scan = "Not built here: it runs a published image."
		case !in.ScansRead:
			node.Scan = "Not known right now."
		default:
			node.Scan = "No scan yet."
			for _, sc := range in.Scans {
				if strings.EqualFold(sc.Repo, a.BuildRepo) {
					node.Scan = scanWords(sc)
				}
			}
		}
		if !node.Drawn {
			m.Hidden++
		}
		m.Nodes = append(m.Nodes, node)
		appNodes = append(appNodes, node)
		byKey[node.Key] = node
		for _, d := range a.Deps {
			dn := &mapNode{Key: node.Key + ":dep:" + d.As, Kind: "dep", Name: d.Title, Drawn: node.Drawn, Public: false,
				Role: "Installed with " + name + " for it alone, and removed with it.", Share: d.Words}
			if d.Words != "" {
				dn.Note = depNote(d.Shared)
			}
			if d.Shared {
				dn.Role = "A database and a login for " + name + " alone, on the " + d.Title + " shared by the apps of this server."
			}
			dn.State, dn.Tone = node.State, node.Tone
			switch {
			case node.State == "needs setup":
				dn.State, dn.Tone = "waiting", "neutral"
			case d.Shared && (node.State == "sleeping" || node.State == "waking"):
				// The shared instance keeps running for the server's
				// other apps; only an app's own one sleeps with it.
				dn.State, dn.Tone = "running", "ok"
			}
			dn.CredsNote = "Made for " + name + " when it installs: none to bind."
			dn.ToolsText = "None."
			dn.Scan = "Not built here: it runs a published image."
			dn.Links = []string{name + " uses it as " + d.As}
			m.Nodes = append(m.Nodes, dn)
			depNodes = append(depNodes, dn)
			byKey[dn.Key] = dn
			if node.Drawn {
				m.Edges = append(m.Edges, mapEdge{From: node.Key, To: dn.Key, Kind: "dep", Label: d.As})
			}
			if d.Shared {
				node.Links = append(node.Links, "Uses a database on the server's shared "+d.Title+" ("+d.As+")")
			} else {
				node.Links = append(node.Links, "Uses its own "+d.Title+" ("+d.As+")")
			}
		}
	}

	// Lines: the gateway to each part it has tools for, then between the
	// platform tools.
	for _, n := range m.Nodes {
		if n.Kind == "gateway" || n.Tools == 0 || !n.Drawn {
			continue
		}
		m.Edges = append(m.Edges, mapEdge{From: "gateway", To: n.Key, Kind: "tools", Label: plural(n.Tools, "tool", "tools")})
		n.Links = append(n.Links, "Your AI reaches it through the gateway: "+n.ToolsText)
		gw.Links = append(gw.Links, "Gives your AI "+n.ToolsText+" for "+n.Name)
	}
	if t, ok := tools["apps"]; ok && len(t.Tools) > 0 {
		gw.Links = append(gw.Links, "Gives your AI "+plural(len(t.Tools), "tool", "tools")+" to see, install and remove apps")
		// The app tools reach every app without tools of its own: one
		// managing line each, the label on the first only.
		label := plural(len(t.Tools), "app tool", "app tools")
		for _, n := range appNodes {
			if n.Tools > 0 || !n.Drawn {
				continue
			}
			m.Edges = append(m.Edges, mapEdge{From: "gateway", To: n.Key, Kind: "manage", Label: label})
			label = ""
			n.Links = append(n.Links, "Your AI sees, installs and removes it with the gateway's app tools")
		}
	}
	if t, ok := tools["builds"]; ok && len(t.Tools) > 0 {
		// The build queue is in the gateway: a push to Gitea builds and
		// scans the code, and the image goes to the registry.
		gw.Links = append(gw.Links, "Builds and scans every push to Gitea in its build queue, and gives your AI "+plural(len(t.Tools), "tool", "tools")+" to see, start and wait for builds")
		if n := byKey["platform:gitea"]; n != nil {
			n.Links = append(n.Links, "Gitea tells the gateway's build queue about every push")
		}
		if n := byKey["platform:registry"]; n != nil {
			n.Links = append(n.Links, "The gateway's build queue pushes the images it builds to the registry")
		}
		// Without Jenkins on the map, nothing else draws the line from a
		// push to an image: draw it between Gitea and the registry.
		g, r := byKey["platform:gitea"], byKey["platform:registry"]
		if g != nil && r != nil && byKey["platform:jenkins"] == nil {
			m.Edges = append(m.Edges, mapEdge{From: g.Key, To: r.Key, Kind: "flow", Label: "builds every push"})
		}
	}
	for _, l := range platformLinks {
		from, to := byKey["platform:"+l.from], byKey["platform:"+l.to]
		if from == nil || to == nil {
			continue
		}
		m.Edges = append(m.Edges, mapEdge{From: from.Key, To: to.Key, Kind: "flow", Label: l.label})
		from.Links = append(from.Links, l.words)
		to.Links = append(to.Links, l.words)
	}

	var platNodes []*mapNode
	for _, n := range m.Nodes {
		if n.Kind == "platform" {
			platNodes = append(platNodes, n)
		}
	}
	m.layout(gw, platNodes, appNodes, depNodes, byKey)
	m.Label = fmt.Sprintf("Map of workspace %s: the gateway your AI connects to, %s and %s, with the lines between them. The list below says the same in words.",
		mapCut(in.Stack, 60), plural(len(platNodes), "platform tool", "platform tools"), plural(len(appNodes), "app", "apps"))
	return m
}

// --- layout ---

// layout places the rows and draws the lines. Each row is centred; a row
// with more than mapPerLine boxes wraps.
func (m *stackMap) layout(gw *mapNode, plat, apps, deps []*mapNode, byKey map[string]*mapNode) {
	drawn := func(ns []*mapNode) []*mapNode {
		var out []*mapNode
		for _, n := range ns {
			if n.Drawn {
				out = append(out, n)
			}
		}
		return out
	}
	rows := [][]*mapNode{{gw}}
	platRow, appRow := -1, -1
	if len(plat) > 0 {
		platRow = len(rows)
		rows = append(rows, plat)
	}
	if a := drawn(apps); len(a) > 0 {
		appRow = len(rows)
		rows = append(rows, a)
	}
	if d := drawn(deps); len(d) > 0 {
		rows = append(rows, d)
	}
	width := mapGatewayW
	for _, r := range rows {
		n := min(len(r), mapPerLine)
		if w := n*mapNodeW + (n-1)*mapGapX; w > width {
			width = w
		}
	}
	m.W = width + 2*mapMargin
	y := mapTop
	rowTop := make([]int, len(rows))
	for ri, r := range rows {
		rowTop[ri] = y
		for start := 0; start < len(r); start += mapPerLine {
			line := r[start:min(start+mapPerLine, len(r))]
			w := 0
			for _, n := range line {
				n.W, n.H = mapNodeW, mapNodeH
				if n.Kind == "gateway" {
					n.W = mapGatewayW
				}
				w += n.W
			}
			w += (len(line) - 1) * mapGapX
			x := (m.W - w) / 2
			for _, n := range line {
				n.X, n.Y = x, y
				n.place()
				x += n.W + mapGapX
			}
			y += mapNodeH
			if start+mapPerLine < len(r) {
				y += mapLineGap
			}
		}
		if ri < len(rows)-1 {
			y += mapGapY
		}
	}
	m.H = y + mapTop + 12

	// Lines from the gateway: to the platform row directly, to an app by
	// the bus on the left, below the platform row.
	var fromGW []*mapEdge
	for i := range m.Edges {
		if m.Edges[i].Kind == "tools" || m.Edges[i].Kind == "manage" {
			fromGW = append(fromGW, &m.Edges[i])
		}
	}
	sort.SliceStable(fromGW, func(i, j int) bool { return byKey[fromGW[i].To].X < byKey[fromGW[j].To].X })
	direct := 0
	for _, e := range fromGW {
		if byKey[e.To].Kind == "platform" || platRow < 0 {
			direct++
		}
	}
	k := 0
	for _, e := range fromGW {
		to := byKey[e.To]
		if to.Kind == "platform" || platRow < 0 {
			k++
			sx := gw.X + gw.W*k/(direct+1)
			e.Path = curve(sx, gw.Bottom, to.CenterX, to.Y)
		} else {
			busY := rowTop[appRow] - 34
			gutter := mapMargin / 2
			e.Path = orth([][2]int{{gw.X, gw.Y + gw.H/2}, {gutter, gw.Y + gw.H/2}, {gutter, busY}, {to.CenterX, busY}, {to.CenterX, to.Y}})
		}
		e.tag(to.CenterX, to.Y-16)
	}
	// Lines between platform tools: arcs under the row, from the facing
	// quarters of the two boxes.
	for i := range m.Edges {
		e := &m.Edges[i]
		from, to := byKey[e.From], byKey[e.To]
		switch e.Kind {
		case "flow":
			side := 1
			if to.X < from.X {
				side = -1
			}
			sx, ex := from.CenterX+side*from.W/4, to.CenterX-side*to.W/4
			steps := abs(to.X-from.X) / (mapNodeW + mapGapX)
			dip := 26 + 12*max(steps-1, 0)
			if from.Y != to.Y { // wrapped onto different lines: a plain curve
				e.Path = curve(sx, from.Bottom, ex, to.Y)
				e.tag((sx+ex)/2, (from.Bottom+to.Y)/2)
				continue
			}
			yb := from.Bottom
			e.Path = fmt.Sprintf("M %d %d C %d %d, %d %d, %d %d", sx, yb, sx, yb+dip, ex, yb+dip, ex, yb+2)
			e.tag((sx+ex)/2, yb+dip*3/4)
		case "dep":
			e.Path = curve(from.CenterX, from.Bottom, to.CenterX, to.Y)
			e.tag(to.CenterX, to.Y-16)
		}
	}
	// Draw order: gateway lines last, so they sit on top.
	sort.SliceStable(m.Edges, func(i, j int) bool { return edgeRank(m.Edges[i].Kind) < edgeRank(m.Edges[j].Kind) })
}

func edgeRank(kind string) int {
	switch kind {
	case "dep":
		return 0
	case "flow":
		return 1
	case "manage":
		return 2
	}
	return 3
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// place sets the positions of the box's text from its corner.
func (n *mapNode) place() {
	n.CenterX, n.Bottom, n.Right = n.X+n.W/2, n.Y+n.H, n.X+n.W
	chars := mapNameChars
	if n.Kind == "gateway" {
		chars = 28
	}
	n.Short = mapCut(n.Name, chars)
	n.TitleText = n.tooltip()
	n.NameX, n.NameY = n.X+14, n.Y+25
	n.DotX, n.DotY = n.X+18, n.Y+44
	n.StateX, n.StateY = n.X+27, n.Y+48
	n.KindX, n.KindY = n.X+14, n.Y+66
	if n.Kind2 == "" {
		vis := "PRIVATE"
		if n.Public {
			vis = "PUBLIC"
		}
		kind := map[string]string{"platform": "PLATFORM", "app": "APP", "dep": "SERVICE"}[n.Kind]
		n.Kind2 = kind + " · " + vis
	}
	if n.Kind == "gateway" && n.Tools > 0 {
		n.ToolsLabel = plural(n.Tools, "tool", "tools")
		n.ToolsX, n.ToolsY = n.Right-14, n.Y+25
	}
}

// tooltip is the text shown on hovering the box: its name and state, then
// every AI tool it gives, a line per scope.
func (n *mapNode) tooltip() string {
	var b strings.Builder
	b.WriteString(n.Name + " · " + n.State)
	if n.Share != "" {
		b.WriteString("\n" + n.Share)
	}
	switch {
	case n.ToolsUnknown:
		b.WriteString("\nIts AI tools are not known right now.")
	case len(n.ToolGroups) == 0 && n.Tools > 0:
		// Tools known by count only (a template's preview): no names.
		b.WriteString("\n" + plural(n.Tools, "AI tool", "AI tools"))
	case len(n.ToolGroups) == 0:
		b.WriteString("\nNo AI tools of its own.")
	}
	for _, g := range n.ToolGroups {
		b.WriteString("\n" + g.Label + ": " + strings.Join(g.Names, ", "))
	}
	return b.String()
}

// tag places an edge's label, centred on x, y.
func (e *mapEdge) tag(x, y int) {
	if e.Label == "" {
		return
	}
	e.TagW = 6*utf8.RuneCountInString(e.Label) + 14
	e.TagX, e.TagY = x-e.TagW/2, y-8
	e.TextX, e.TextY = x, y+3
}

// curve is a vertical S-curve from (x1, y1) down to (x2, y2).
func curve(x1, y1, x2, y2 int) string {
	mid := (y1 + y2) / 2
	return fmt.Sprintf("M %d %d C %d %d, %d %d, %d %d", x1, y1, x1, mid, x2, mid, x2, y2)
}

// orth is a line through points with rounded corners.
func orth(pts [][2]int) string {
	const r = 10
	var b strings.Builder
	fmt.Fprintf(&b, "M %d %d", pts[0][0], pts[0][1])
	for i := 1; i < len(pts)-1; i++ {
		p, c, nx := pts[i-1], pts[i], pts[i+1]
		in := toward(c, p, r)
		out := toward(c, nx, r)
		fmt.Fprintf(&b, " L %d %d Q %d %d, %d %d", in[0], in[1], c[0], c[1], out[0], out[1])
	}
	last := pts[len(pts)-1]
	fmt.Fprintf(&b, " L %d %d", last[0], last[1])
	return b.String()
}

// toward is the point d units from a toward b, along an axis-aligned line.
func toward(a, b [2]int, d int) [2]int {
	sign := func(v int) int {
		switch {
		case v > 0:
			return 1
		case v < 0:
			return -1
		}
		return 0
	}
	dx, dy := sign(b[0]-a[0]), sign(b[1]-a[1])
	d = min(d, max(abs(b[0]-a[0]), abs(b[1]-a[1]))/2)
	return [2]int{a[0] + dx*d, a[1] + dy*d}
}

// --- the page ---

func (s *Server) mapPage(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Map", Account: st.account, CSRF: st.session.CSRF, Install: &row}
	mi := mapInput{Stack: in.Name, Platform: map[string]platformInfo{}}
	if domain, ipBased := stackDomainOf(in.URL); domain != "" && !ipBased {
		mi.HasDomain = true
	}
	urls := s.platformURLs(*in)
	for _, n := range s.catalog.Names() {
		mf, _, err := s.catalog.Get(n)
		if err != nil {
			continue
		}
		info := platformInfo{Public: !mf.Internal() && len(mf.Hosts) > 0}
		for _, h := range mf.Hosts {
			info.Hosts = append(info.Hosts, h.Name)
		}
		if len(urls[n]) > 0 {
			info.URLs = []string{openPath(in.ID, n)}
			if mi.HasDomain {
				info.Full = urls[n]
			}
		}
		mi.Platform[n] = info
	}
	c, ok := s.installClient(in)
	if !ok {
		p.Error = keyUnreadable
		p.Map = buildStackMap(mi)
		s.render(w, http.StatusOK, "map", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	bundles, errB := c.ListBundles(ctx)
	if errB == nil {
		mi.Reached, mi.BundlesRead, mi.Bundles = true, true, bundles
	}
	if reqs, err := c.ListInstalls(ctx, maxRequestScan); err == nil {
		mi.Requests = reqs[:min(len(reqs), maxRequestScan)]
	}
	apps, errA := c.ListApps(ctx)
	if errA == nil {
		mi.Reached, mi.AppsRead = true, true
		for _, a := range apps[:min(len(apps), maxApps)] {
			mi.Apps = append(mi.Apps, s.mapApp(r, in, a))
		}
	}
	if scans, err := c.LatestScans(ctx); err == nil {
		mi.ScansRead, mi.Scans = true, scans
	}
	if errB != nil || errA != nil {
		p.Error = gatewayReadProblem(errB, errA)
	}
	p.AppsRead = mi.AppsRead
	p.Map = buildStackMap(mi)
	s.render(w, http.StatusOK, "map", p)
}

// mapApp gathers what the map says about one app: its recipe's
// dependencies and hosts, and the labels of the credentials bound to it
// when the member's team installed it through this connection.
func (s *Server) mapApp(r *http.Request, in *Install, a gateway.App) mapAppIn {
	out := mapAppIn{App: a, Title: shorten(s.recipeTitle(a.Recipe))}
	rec, known := s.recipes[a.Recipe]
	if known {
		out.Public = len(rec.Hosts) > 0
		for _, h := range rec.Hosts {
			out.Prefixes = append(out.Prefixes, h.Prefix)
		}
		// Shared or its own only as the gateway recorded it; an older
		// gateway says nothing, and neither does the map.
		recorded := map[string]appDepRow{}
		for _, d := range s.appDepRowsOf(a) {
			recorded[d.As] = d
		}
		for _, q := range rec.Requires {
			d := recorded[q.As]
			out.Deps = append(out.Deps, mapDepIn{As: q.As, Title: s.recipeTitle(q.Recipe), Shared: d.Shared, Words: d.Words})
		}
		if b := rec.Source.Build; b != nil {
			out.BuildRepo = repoOf(b.Git)
		}
	}
	out.Public = out.Public || len(a.Hosts) > 0
	m := stateOf(r).member
	if m == nil || !isInstallID(a.ID) {
		out.CredsNote = "Not shown: you are not in a team that can see them."
		return out
	}
	sa, err := s.store.StackApp(m.TeamID, in.InstallID, a.ID)
	if err != nil || !s.sameConnection(in, sa) {
		out.CredsNote = "Not shown: another team or another connection to this workspace installed it."
		return out
	}
	if known && a.State != "removed" && a.State != "removing" {
		out.NeedsSetup = len(s.missingOnStack(r.Context(), m.TeamID, in.InstallID, a, rec)) > 0
	}
	rows, err := s.store.AppCreds(m.TeamID, in.InstallID, a.ID)
	if err != nil {
		panic(err)
	}
	vm := member(r)
	ref := appRef(in.InstallID, a.ID)
	for _, cr := range rows {
		label, typ := s.credLabel(r, vm, cr.CredentialID)
		v := label
		if typ != "" {
			v += " (" + typ + ")"
		}
		if b, err := s.vault.BindingOf(r.Context(), m.TeamID, cr.CredentialID, ref); err != nil || b.State != vault.BindingActive {
			v += ", no longer allowed"
		}
		out.Creds = append(out.Creds, shorten(v))
	}
	if len(out.Creds) == 0 {
		out.CredsNote = "None bound."
	}
	return out
}

// repoOf is org/name from a Git address, or "".
func repoOf(git string) string {
	git = strings.TrimSuffix(strings.TrimSuffix(git, "/"), ".git")
	parts := strings.Split(git, "/")
	if len(parts) < 2 {
		return ""
	}
	return parts[len(parts)-2] + "/" + parts[len(parts)-1]
}
