package console

// The app page (v4): one app in two columns. The main column has the head
// (name, what it is, its state and one button), Works with, Logs,
// Requests (with Error responses), MCP tools, Credentials and Remove; the
// rail has Address, State, Size, Backups, Facts and Changes. Logs and
// Requests are in appmonitor.go.
//
// Everything here is drawn from the page's own reads: the app list (the
// freshness version is worked out from it), the gateway's bundles and
// this app's tool calls of the last 7 days, the backup status, and the
// console's own records. Nothing guesses: links between apps come from
// recorded wires that have words, and sizes are the recipe's presets in
// plain words.

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// appChanges is how many of the app's own changes Changes lists.
const appChanges = 8

// appToolDays is how many days MCP tools counts calls over, and
// appToolLimit the most calls it reads: a full page says "1000+".
const (
	appToolDays  = 7
	appToolLimit = 1000
)

// appToolsSince is where MCP tools' window starts: UTC midnight 6 days
// before now, so the counts and the 7 day bars cover the same calls.
func appToolsSince(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1-appToolDays)
}

// appView is the app page as a customer sees it.
type appView struct {
	// Gone is an app removed or being removed (appGone): the Remove
	// section offers no Remove.
	Gone bool
	Tile appTile
	// About is "<Kind> · <first sentence of the recipe's summary>".
	About string
	// OpenURL and OpenLabel are the head's button: "Open <App>" to the
	// app, or "Finish setup" to #setup. OpenURL is "" while it cannot be
	// opened: no button, or a disabled one while it sets up (OpenWait).
	OpenURL, OpenLabel string
	// OpenWait shows Open disabled, while the app sets up.
	OpenWait bool
	// CanRestart, CanStop and CanStart are the head's controls for a
	// member who may change the app (the page's CanDeploy): Restart while
	// it runs, Stop while it runs or sets up, Start while it is stopped.
	// ConfirmStop draws Stop's second step (?confirm=stop) in their place.
	CanRestart, CanStop, CanStart, ConfirmStop bool
	// Pending is the State line when a change saved while the app was
	// stopped waits for its start (the gateway's deploy_pending).
	Pending string
	// LastBuild is the newest build of the repository the app is built
	// from, on a workspace that builds code; nil hides it.
	LastBuild *buildLine
	// Release is a new version on its way for an app built from code,
	// from the cached overview read; nil hides it.
	Release *releaseLine
	// Change is the change queue's line for this app
	// (changequeue_lines.go); nil when no change of it is open.
	Change *changesLine
	// Works is each linked app, from recorded wires with words only.
	// Suggest is one partner app to add when there are none.
	Works     []worksRow
	Suggest   *suggestion
	WorksRead bool
	// Tools are the app's MCP tools, ToolBars the 7 daily bars and
	// ToolsLine "<n> tool calls in the last 7 days, from <k> API keys".
	// ToolsWait is the line while the app is not running; ToolsNone the
	// line for an app with no tools; ToolsRead says the tools are known.
	Tools     []appToolRow
	ToolBars  template.HTML
	ToolsLine string
	ToolsWait string
	ToolsNone string
	ToolsRead bool
	// Address is the app's domain or what stands in for it; Copy is the
	// domain to copy, "" when it has none. Domains are its other names.
	Address, Copy, Domains string
	// OwnDomain: the workspace has a name of its own, so a member may add
	// a domain; DomainsHref is the app's domains page.
	OwnDomain   bool
	DomainsHref string
	// SizeWord, SizeNote and SizeBars are the size in plain words, shown
	// only when ShowSize: the team's plan shows sizes (plan.go).
	SizeWord, SizeNote string
	SizeBars           int
	ShowSize           bool
	// Backup is Backups, nil when the backups could not be read.
	Backup *backupBox
	Facts  appFacts
	// Changes are this app's Workspace changes, at most appChanges.
	Changes []changeRow
	// Logs and Requests (spec 4a, appmonitor.go); nil hides the section:
	// a member who may not read logs, a removed app, an older gateway.
	Logs     *logsBox
	Requests *requestsBox
	// Workspace is the workspace's name; Base its address.
	Workspace, Base string
	// Reach is Who can reach it (appreach.go); nil hides it.
	Reach *reachBox
	// SignIn is personal sign-in and roles inside the app
	// (appsignin.go), on the Reach card; nil hides it.
	SignIn *signinBox
	// LoginWord is the admin login's heading: "Emergency admin login"
	// while personal sign-in is on, when Emergency says so and only team
	// admins see it (LoginHidden for everyone else).
	LoginWord              string
	Emergency, LoginHidden bool
	// Upload is "Upload a new version" for a site a member may change
	// (sites_upload.go); nil hides it.
	Upload *uploadBox
	// EnvHref is the app's Environment page (appenv.go), "" when it has
	// no built component.
	EnvHref string
}

// worksRow is one linked app: its tile's name, page, state and word, the
// link as a sentence ("crm sends email through lists.") and who uses
// whom ("crm uses lists.").
type worksRow struct{ Name, Href, State, Word, Sentence, Uses string }

// suggestion is a partner app to add: "Add <Title>" to its marketplace
// page in this workspace.
type suggestion struct{ Title, Href string }

// appToolRow is one MCP tool: its name, the first line of its description
// and its calls in the last 7 days. (toolRow is the marketplace's.)
type appToolRow struct {
	Name, Line string
	Calls      int
}

// buildLine is the head's Last build: Outcome is "Passed", "Stopped by a
// check" or "Building now".
type buildLine struct{ Outcome, Commit, When, Repo, Href string }

// releaseLine is the head's New version while a blue/green release is on
// its way: Word is always a customer state ("Setting up"), Line says why
// it waits when we know, in plain words.
type releaseLine struct{ Word, Line string }

// lineWaitsForRoom is the New version line while the new version waits
// for the previous one to stop.
const lineWaitsForRoom = "The new version is waiting for room in this app's limit; it starts when the previous version stops."

// releaseOf is the New version line for deploy d: Setting up while its
// blue/green switch is on its way or held for room, with the reason when
// it is held; nil otherwise. It never carries Kubernetes words or counts.
func releaseOf(d snapDeploy) *releaseLine {
	switch {
	case d.WaitsForRoom:
		return &releaseLine{Word: shownLabel(shownSettingUp), Line: lineWaitsForRoom}
	case d.BlueGreen == "switching":
		return &releaseLine{Word: shownLabel(shownSettingUp)}
	}
	return nil
}

// backupBox is Backups: "Last backed up <ago>" or "Not backed up yet",
// and the last 7 nights.
type backupBox struct {
	Last   string
	Nights []nightMark
	// Item is the app's backup item, for Back up now.
	Item string
}

// nightMark is one of the last 7 nights: its weekday and whether the app
// was backed up that day.
type nightMark struct {
	Label string
	Done  bool
}

// appFacts is Facts: who added the app and when, how, the software and
// its docs.
type appFacts struct {
	ByName               string
	By                   Avatar
	Added, How, Software string
	DocsURL, DocsLabel   string
}

// sizeWords is a recipe size preset in plain words: its name, who it is
// for, and how many of three bars its mark fills.
func sizeWords(size string) (word, note string, bars int) {
	switch size {
	case "small":
		return "Small", "For a few people", 1
	case "medium":
		return "Medium", "For a team of up to about 20", 2
	case "large":
		return "Large", "For a busy team, or lots of data", 3
	}
	return inputLabel(size), "", 0
}

// builtinBundles are the gateway's own bundles: never an app's tools,
// whatever the app is called.
var builtinBundles = []string{"apps", "changes", "env", "hatchyard", gateway.NetworkBundleName, "scans", "templates"}

// appToolBundle is the bundle of app a's MCP tools: the one the gateway
// keeps for an app's own tools (gateway.AppToolBundle, "app-<name>"), else
// the bundle named after the app, else after its recipe.
func appToolBundle(a gateway.App, bundles []gateway.Bundle) (gateway.Bundle, bool) {
	for _, name := range []string{gateway.AppToolBundle(a.Name), a.Name, a.Recipe} {
		if name == "" || slices.Contains(builtinBundles, name) {
			continue
		}
		for _, b := range bundles {
			if b.Name == name {
				return b, true
			}
		}
	}
	return gateway.Bundle{}, false
}

// toolDay is one of the bars: its weekday and calls.
type toolDay struct {
	Label string
	Calls int
}

// toolBar is one bar as drawn.
type toolBar struct {
	Class, X, Y, H, TX, Label, Title string
}

// Where the bars are drawn: 26 apart, 14 wide, on a 40 high plot over the
// weekday labels.
const (
	toolBarStep = 26
	toolBarW    = 14
	toolBarPlot = 40.0
	toolBarBase = 46.0
	toolBarsW   = toolBarStep * appToolDays
)

var toolBarsTmpl = template.Must(template.New("toolbars").Parse(`<svg class="mini" width="{{.W}}" height="64" viewBox="0 0 {{.W}} 64" role="img" aria-label="{{.Label}}" focusable="false" xmlns="http://www.w3.org/2000/svg"><line class="base" x1="0" x2="{{.W}}" y1="46.5" y2="46.5"/>{{range .Bars}}<rect class="{{.Class}}" x="{{.X}}" y="{{.Y}}" width="14" height="{{.H}}" rx="1.5"><title>{{.Title}}</title></rect><text class="ax" x="{{.TX}}" y="60" text-anchor="middle">{{.Label}}</text>{{end}}</svg>`))

// toolBars draws the daily tool calls as bars, one a day; a day with none
// is a thin mark on the base line.
func toolBars(days []toolDay) template.HTML {
	most := 1
	var counts []string
	for _, d := range days {
		most = max(most, d.Calls)
		counts = append(counts, d.Label+" "+strconv.Itoa(d.Calls))
	}
	v := struct {
		W     int
		Label string
		Bars  []toolBar
	}{W: toolBarsW, Label: "Tool calls per day, last " + strconv.Itoa(len(days)) + " days: " + strings.Join(counts, ", ") + "."}
	for i, d := range days {
		h, class := 1.5, "z"
		if d.Calls > 0 {
			h, class = max(3, toolBarPlot*float64(d.Calls)/float64(most)), "b"
		}
		x := i*toolBarStep + 6
		v.Bars = append(v.Bars, toolBar{Class: class, X: strconv.Itoa(x), Y: num(toolBarBase - h), H: num(h),
			TX: strconv.Itoa(x + toolBarW/2), Label: d.Label, Title: d.Label + ": " + plural(d.Calls, "tool call", "tool calls")})
	}
	var buf bytes.Buffer
	if err := toolBarsTmpl.Execute(&buf, v); err != nil {
		panic(err) // the template is fixed; this is a bug
	}
	return template.HTML(buf.String())
}

// appToolsOf fills MCP tools from bundle b and its calls since 7 days
// before now: each tool with its calls, the daily bars and the line.
func appToolsOf(v *appView, b gateway.Bundle, calls []gateway.Call, now time.Time) {
	per := map[string]int{}
	keys := map[string]bool{}
	start := appToolsSince(now)
	days := make([]toolDay, appToolDays)
	for i := range days {
		days[i].Label = start.AddDate(0, 0, i).Weekday().String()[:3]
	}
	total := 0
	for _, c := range calls {
		if !aiCall(c) || c.Bundle != b.Name || c.At.Before(start) {
			continue
		}
		per[c.Tool]++
		keys[c.KeyName] = true
		total++
		if d := int(c.At.UTC().Sub(start) / (24 * time.Hour)); d >= 0 && d < appToolDays {
			days[d].Calls++
		}
	}
	for _, t := range b.Tools {
		v.Tools = append(v.Tools, appToolRow{Name: shorten(t.Name), Line: shorten(firstLine(t.Description)), Calls: per[t.Name]})
	}
	v.ToolBars = toolBars(days)
	if total == 0 {
		v.ToolsLine = "No tool calls in the last 7 days"
		return
	}
	count := plural(total, "tool call", "tool calls")
	if len(calls) >= appToolLimit {
		count = strconv.Itoa(appToolLimit) + "+ tool calls"
	}
	v.ToolsLine = count + " in the last 7 days, from " + plural(len(keys), "API key", "API keys")
}

// backupBoxOf is Backups for app id from the workspace's backup status:
// the last good backup and which of the last 7 nights (UTC days) have
// one. A copy taken just before a restore does not count.
func backupBoxOf(st gateway.BackupStatus, id string, now time.Time) *backupBox {
	b := &backupBox{Last: "Not backed up yet", Item: "app:" + id}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	var item *gateway.BackupItem
	for i := range st.Items {
		if st.Items[i].ID == b.Item {
			item = &st.Items[i]
		}
	}
	if item != nil && !item.LastGood.IsZero() {
		b.Last = "Last backed up " + agoText(now, item.LastGood)
	}
	for i := appToolDays - 1; i >= 0; i-- {
		d := today.AddDate(0, 0, -i)
		m := nightMark{Label: d.Weekday().String()[:3]}
		if item != nil {
			for _, sn := range item.Snapshots {
				t := sn.Time.UTC()
				if sn.Reason != "pre-restore" && !t.Before(d) && t.Before(d.AddDate(0, 0, 1)) {
					m.Done = true
				}
			}
		}
		b.Nights = append(b.Nights, m)
	}
	return b
}

// worksOf is Works with for app a: each link between a and another shown
// app that a recorded wire makes and the templates' says: words name,
// from a's side. The same links as How it fits together (buildFit).
func worksOf(fi fitInput, a gateway.App) []worksRow {
	byID := map[string]fitApp{}
	for _, x := range fi.Apps {
		byID[x.ID] = x
	}
	self, ok := byID[a.ID]
	if !ok {
		return nil
	}
	var out []worksRow
	seen := map[string]bool{}
	row := func(o fitApp, sentence, uses string) worksRow {
		return worksRow{Name: o.Name, Href: o.Href, State: o.State, Word: o.Word, Sentence: sentence, Uses: uses}
	}
	for _, w := range self.Wires {
		g, ok := byID[w.From]
		if !ok || g.ID == self.ID || seen[">"+g.ID] {
			continue
		}
		says, ok := fi.Says[wireKey{Taker: self.Recipe, Giver: g.Recipe}]
		if !ok {
			continue
		}
		seen[">"+g.ID] = true
		out = append(out, row(g, self.Name+" "+says.Uses+" "+g.Name+".", self.Name+" uses "+g.Name+"."))
	}
	for _, o := range fi.Apps {
		if o.ID == self.ID || seen["<"+o.ID] {
			continue
		}
		for _, w := range o.Wires {
			if w.From != self.ID {
				continue
			}
			says, ok := fi.Says[wireKey{Taker: o.Recipe, Giver: self.Recipe}]
			if !ok {
				continue
			}
			seen["<"+o.ID] = true
			out = append(out, row(o, self.Name+" "+says.UsedBy+" "+o.Name+".", o.Name+" uses "+self.Name+"."))
			break
		}
	}
	return out
}

// suggestOf is one partner app for an app with no links: a recipe the
// templates' says: words link with a's recipe, in the catalog and not yet
// in the workspace; the first by name. nil when there is none.
func (s *Server) suggestOf(in *Install, apps []gateway.App, a gateway.App) *suggestion {
	have := map[string]bool{}
	for _, x := range apps {
		if x.State != "removed" {
			have[x.Recipe] = true
		}
	}
	var picks []string
	for k := range s.wireWords {
		other := ""
		switch a.Recipe {
		case k.Taker:
			other = k.Giver
		case k.Giver:
			other = k.Taker
		}
		if _, known := s.recipes[other]; other == "" || other == a.Recipe || have[other] || !known {
			continue
		}
		picks = append(picks, other)
	}
	if len(picks) == 0 {
		return nil
	}
	slices.Sort(picks)
	return &suggestion{Title: shorten(s.recipeTitle(picks[0])), Href: "/installs/" + in.ID + "/market/" + url.PathEscape(picks[0])}
}

// lastBuildLine is the head's Last build for app a, from the cached
// overview read; nil when a is not built from Git or nothing was built.
func (s *Server) lastBuildLine(in *Install, a gateway.App, now time.Time) *buildLine {
	rec, ok := s.recipes[a.Recipe]
	if !ok || rec.Source.Build == nil {
		return nil
	}
	repo := repoOf(rec.Source.Build.Git)
	c, err := s.store.OverviewCache(in.ID)
	if err != nil || repo == "" {
		return nil
	}
	sn := decodeSnap(c.Body)
	if sn == nil {
		return nil
	}
	var last *snapBuild
	for i := range sn.Builds {
		b := &sn.Builds[i]
		if strings.EqualFold(b.Repo, repo) && (last == nil || b.At.After(last.At)) {
			last = b
		}
	}
	if last == nil {
		return nil
	}
	l := &buildLine{Outcome: "Passed", Repo: shorten(repo), Href: "/installs/" + in.ID + "/scans"}
	switch last.State {
	case "passed":
	case "running":
		l.Outcome = "Building now"
	default:
		l.Outcome = "Stopped by a check"
	}
	l.Commit = shorten(last.Commit[:min(len(last.Commit), 7)])
	if !last.At.IsZero() {
		l.When = agoText(now, last.At)
	}
	return l
}

// releaseLineOf is the head's New version for app a, from the cached
// overview read's deploy of the repository a is built from; nil when a is
// not built from Git or no new version is on its way.
func (s *Server) releaseLineOf(in *Install, a gateway.App) *releaseLine {
	rec, ok := s.recipes[a.Recipe]
	if !ok || rec.Source.Build == nil {
		return nil
	}
	repo := repoOf(rec.Source.Build.Git)
	c, err := s.store.OverviewCache(in.ID)
	if err != nil || repo == "" {
		return nil
	}
	sn := decodeSnap(c.Body)
	if sn == nil {
		return nil
	}
	for _, d := range sn.Deploys {
		if d.Name == argoName(repo) {
			return releaseOf(d)
		}
	}
	return nil
}

// appFactsOf is Facts for app a: who added it (the console's record),
// how, the software and its docs.
func (s *Server) appFactsOf(r *http.Request, in *Install, a gateway.App, rec *recipes.Recipe, title string) appFacts {
	f := appFacts{How: "Added on its own", Software: strings.TrimSpace(title + " " + shorten(a.RecipeVersion))}
	if !a.CreatedAt.IsZero() {
		f.Added = a.CreatedAt.UTC().Format("Jan 2, 2006")
	}
	m := stateOf(r).member
	if m != nil {
		if sa, err := s.store.StackApp(m.TeamID, in.InstallID, a.ID); err == nil {
			f.Added = sa.CreatedAt.UTC().Format("Jan 2, 2006")
			if members, err := s.store.TeamMembers(m.TeamID); err == nil {
				for _, tm := range members {
					if tm.AccountID == sa.CreatedBy {
						f.ByName = personName(tm.Email)
						f.By = avatarOf(tm.AccountID, tm.Email, tm.AvatarStyle, tm.AvatarColour, tm.AvatarPhoto)
					}
				}
			}
		}
	}
	switch {
	case builtFromCode(rec):
		f.How = "Built from your code"
	case a.Template != "":
		f.How = "From a setup"
	case m != nil:
		if _, err := s.store.TemplateInstallByApp(m.TeamID, in.InstallID, a.ID); err == nil {
			f.How = "From a setup"
		}
	}
	if rec != nil {
		f.DocsURL = rec.Homepage
		if rec.Listing != nil && rec.Listing.DocsURL != "" {
			f.DocsURL = rec.Listing.DocsURL
		}
		if f.DocsURL != "" {
			f.DocsLabel = title + " docs"
		}
	}
	return f
}

// appViewOf draws app a of workspace in from the page's reads: apps (nil
// when not read), the tools' bundle and calls (toolsKnown says the bundles
// were read), and the backup status (nil when not read).
func (s *Server) appViewOf(r *http.Request, in *Install, a gateway.App, apps []gateway.App, ar appRow,
	bundle *gateway.Bundle, toolCalls []gateway.Call, toolsKnown bool, bst *gateway.BackupStatus) *appView {
	now := s.now()
	base := "/installs/" + in.ID
	t := s.appTileOf(in, a, now)
	if appGone(a.State) {
		// Being removed reads as removed: it is on no way back.
		t.State, t.Word = shownRemoved, stateLabel("removed")
	}
	v := &appView{Tile: t, Workspace: in.Name, Base: base, Address: t.Address, Gone: appGone(a.State)}
	rec := s.recipes[a.Recipe]
	title := ar.RecipeTitle
	if rec != nil {
		v.About = firstSentence(shorten(rec.Summary))
	}
	if t.Kind != "" && v.About != "" {
		v.About = t.Kind + " · " + v.About
	} else if v.About == "" {
		v.About = t.Kind
	}
	// live: it runs as far as the server knows, whether or not its
	// address answers (the gateway state, not shownStateOf): Restart,
	// Stop and Open stay offered, since restarting is often the fix.
	live := t.State == shownRunning || t.NotAnswering
	switch {
	case t.NotAnswering:
		if t.Open != "" {
			v.OpenURL, v.OpenLabel = t.Open, "Open "+title
		}
	case t.State == shownNeedsInput:
		v.OpenURL, v.OpenLabel = "#setup", "Finish setup"
	case t.State == shownRemoved:
		// Nothing to open and nothing on its way: the Remove section
		// says what is kept.
		v.Tile.Line, v.Tile.Address = "Install it again to bring it back.", "None while it is removed"
		v.Address = v.Tile.Address
	case t.State == shownSettingUp:
		v.OpenLabel, v.OpenWait = "Open "+title, true
	case t.State == shownStopped:
		// Nothing to open while it is stopped: Start is the head's button.
	default:
		if t.Open != "" {
			v.OpenURL, v.OpenLabel = t.Open, "Open "+title
		}
	}
	v.CanRestart = live
	// The gateway cannot stop an app built from the customer's code.
	v.CanStop = (live || t.State == shownSettingUp) && !builtFromCode(rec)
	v.CanStart = t.State == shownStopped
	if a.DeployPending {
		v.Pending = "Changes are saved and apply when " + t.Name + " starts."
	}
	v.ConfirmStop = v.CanStop && r.URL.Query().Get("confirm") == "stop"
	if live && t.Open != "" && strings.Contains(t.Address, ".") && !strings.ContainsAny(t.Address, " ") {
		v.Copy = t.Address
	}
	var others []string
	for _, u := range appURLs(a) {
		if pu, err := url.Parse(u); err == nil && pu.Host != "" && pu.Host != t.Address && live {
			others = append(others, pu.Host)
		}
	}
	v.Domains = strings.Join(others, ", ")
	if _, ipBased := stackDomainOf(in.URL); !ipBased {
		v.OwnDomain = true
	}
	if isInstallID(a.ID) {
		v.DomainsHref = base + "/apps/" + a.ID + "/domains"
	}
	if v.ShowSize = s.teamSeesSizes(r); v.ShowSize {
		v.SizeWord, v.SizeNote, v.SizeBars = sizeWords(a.Size)
	}
	if s.workspaceBuildsCode(in.TeamID, in) {
		v.LastBuild = s.lastBuildLine(in, a, now)
		v.Release = s.releaseLineOf(in, a)
	}
	if apps != nil {
		v.WorksRead = true
		var tiles []appTile
		for _, x := range shownApps(apps) {
			tiles = append(tiles, s.appTileOf(in, x, now))
		}
		v.Works = worksOf(s.fitInputOf(in, apps, fitReads{Tiles: tiles}), a)
		if len(v.Works) == 0 {
			v.Suggest = s.suggestOf(in, apps, a)
		}
	}
	switch {
	case live:
	case t.State == shownSettingUp, t.State == shownNeedsInput:
		v.ToolsWait = "MCP clients can call these once " + t.Name + " is running."
	case t.State == shownStopped:
		v.ToolsWait = "MCP clients can call these again once " + t.Name + " is started."
	}
	v.ToolsRead = toolsKnown
	switch {
	case bundle != nil:
		appToolsOf(v, *bundle, toolCalls, now)
	case toolsKnown && live:
		v.ToolsNone = t.Name + " has no MCP tools yet."
	}
	if bst != nil {
		v.Backup = backupBoxOf(*bst, a.ID, now)
	}
	v.Facts = s.appFactsOf(r, in, a, rec, title)
	v.EnvHref = s.envHref(in, a)
	for _, c := range s.workspaceChanges(r, in, apps, 200) {
		if c.AppID == a.ID && len(v.Changes) < appChanges {
			v.Changes = append(v.Changes, c)
		}
	}
	return v
}

// builtFromCode reports whether an app of recipe rec is built from the
// customer's code (Facts' How says "Built from your code").
func builtFromCode(rec *recipes.Recipe) bool { return rec != nil && rec.Source.Build != nil }
