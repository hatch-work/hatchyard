package console

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// The overview is the team's home: one page across every stack of the
// team (the installs of each member whose access has not ended), led by
// two charts (app health, and builds over the last 14 days), then what
// needs attention and the newest activity. The long lists are on each
// workspace's own pages. It is read-only for every role. Nobody grants repositories or
// apps one by one today, so a contributor sees the team's stacks like
// everyone else, read-only, without the AI calls' details and without the
// team admin's to-dos.

func decodeSnap(body string) *stackSnap {
	if body == "" {
		return nil
	}
	var sn stackSnap
	if json.Unmarshal([]byte(body), &sn) != nil {
		return nil
	}
	return &sn
}

// --- what the page draws ---

// overviewRecent is how many rows of activity the overview shows; the
// rest is on each workspace's Activity page.
const overviewRecent = 5

type overviewView struct {
	Stack, Repo  string // the filters, as chosen
	StackChoices []filterChoice
	RepoChoices  []filterChoice
	Filtered     bool
	// Fresh is the freshness line: the page polls it and swaps its
	// [data-live] regions when the team's stored reads change.
	Fresh *freshLine
	// Unreached says, for each stack that did not answer, which data is shown.
	Unreached []string
	// Health is the app health ring and Builds the 14-day build chart,
	// each drawn already (see charts.go).
	Health, Builds template.HTML
	Attention      []attentionRow
	// Recent is the newest activity, overviewRecent rows at most.
	Recent []ovActivity
	Stacks []ovStack
	// LatestScan is the newest scan across the stacks and repositories
	// shown, or nil when there is none.
	LatestScan *ovScan
	// ReadOnly is a contributor's view.
	ReadOnly bool
}

type filterChoice struct {
	Value    string
	Selected bool
}

type attentionRow struct {
	Tone, Text, Link, LinkText string
}

type ovActivity struct {
	When, Stack, Who, What, Result, Tone, Detail string
	// Avatar is the person's, or one with "AI" for an AI key's call.
	Avatar Avatar
	AI     bool
	at     time.Time
}

type ovStack struct {
	Name, Domain, Link, Read string
	// Short tells it apart from another workspace with the same name.
	Short string
	// Tools are links to the platform tools the stack's data shows it has.
	Tools []ovToolLink
}

type ovToolLink struct{ Title, URL string }

// ovScan is the overview's Latest scan card.
type ovScan struct {
	Repo, Commit, Stack, When, Verdict, Tone, Link string
	Sum                                            gateway.ScanSummary
	Vulns                                          vulnTally
	at                                             time.Time
}

// home is the start page. With no workspace yet it is the getting-started
// page; otherwise it is the team's overview.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	ins, err := s.store.ListInstalls(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	if to := s.landingInstall(st.account.ID, ins); to != "" {
		http.Redirect(w, r, "/installs/"+to, http.StatusSeeOther)
		return
	}
	s.renderTeamOverview(w, r, ins)
}

// teamOverview is GET /workspaces: the team's overview, except that a team
// admin of an unplaced team (billing on, teamUnplaced) goes to Choose a plan.
func (s *Server) teamOverview(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	if s.billingOn() && st.member.Role == RoleAdmin {
		unplaced, err := s.teamUnplaced(st.member.TeamID)
		if err != nil {
			panic(err)
		}
		if unplaced {
			http.Redirect(w, r, "/billing/plans", http.StatusSeeOther)
			return
		}
	}
	ins, err := s.store.ListInstalls(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	s.renderTeamOverview(w, r, ins)
}

func (s *Server) renderTeamOverview(w http.ResponseWriter, r *http.Request, ins []Install) {
	st := stateOf(r)
	p := page{Title: "Overview", Account: st.account, CSRF: st.session.CSRF, TeamAdmin: st.member.Role == RoleAdmin,
		OpenClients: s.openClients()}
	if len(ins) == 0 {
		if s.billingOn() {
			// A team with no plan and nothing on its way says so, in the
			// words /api/workspace uses.
			unplaced, err := s.teamUnplaced(st.member.TeamID)
			if err != nil {
				panic(err)
			}
			pending, err := s.store.CheckoutPending(st.member.TeamID)
			if err != nil {
				panic(err)
			}
			switch {
			case pending:
				p.Notice = pendingTitle + ": " + linePaymentPending
			case unplaced && st.member.Role == RoleAdmin:
				p.Notice = lineNoPlanAdmin
			case unplaced:
				p.Notice = lineNoPlanMember
			}
		}
		s.render(w, http.StatusOK, "home", p)
		return
	}
	p.Overview = s.overviewOf(r, s.dedupeStacks(ins, st.account.ID))
	s.render(w, http.StatusOK, "overview", p)
}

// stackIdentity is what makes two installs the same stack: the gateway's
// install id, its address and the operator key's fingerprint. The install
// id alone is what the gateway says of itself, so it proves nothing.
func (s *Server) stackIdentity(in Install) string {
	fp, ok := s.keyFingerprint(&in)
	if !ok {
		return "row " + in.ID // cannot tell: never merged with another
	}
	return in.InstallID + " " + in.URL + " " + fp
}

// dedupeStacks keeps one install per stack: two members who both added the
// same server with the same key see it once, through the viewer's own
// install when there is one, else the earliest added.
func (s *Server) dedupeStacks(ins []Install, viewer int64) []Install {
	byID := map[string]int{}
	var out []Install
	for _, in := range ins {
		id := s.stackIdentity(in)
		j, ok := byID[id]
		if !ok {
			byID[id] = len(out)
			out = append(out, in)
			continue
		}
		mine, theirs := in.AccountID == viewer, out[j].AccountID == viewer
		if (mine && !theirs) || (mine == theirs && in.CreatedAt.Before(out[j].CreatedAt)) {
			out[j] = in
		}
	}
	return out
}

func (s *Server) overviewOf(r *http.Request, ins []Install) *overviewView {
	st := stateOf(r)
	siteAdmin := st.account != nil && st.account.Admin
	q := r.URL.Query()
	v := &overviewView{Stack: q.Get("stack"), Repo: q.Get("repo"), ReadOnly: st.member.Role == RoleContributor}
	reads, fresh := s.gatherOverview(r.Context(), st.member.TeamID, ins)
	v.Fresh = fresh

	// Filter choices come from everything, before filtering.
	stackNames, repoNames := map[string]bool{}, map[string]bool{}
	for _, sr := range reads {
		stackNames[sr.In.Name] = true
		if sr.Snap != nil {
			for _, rp := range sr.Snap.Repos {
				repoNames[rp.Name] = true
			}
			for _, b := range sr.Snap.Builds {
				repoNames[b.Repo] = true
			}
		}
	}
	if !stackNames[v.Stack] {
		v.Stack = ""
	}
	if !repoNames[v.Repo] {
		v.Repo = ""
	}
	v.Filtered = v.Stack != "" || v.Repo != ""
	v.StackChoices = choices(stackNames, v.Stack)
	v.RepoChoices = choices(repoNames, v.Repo)

	appStates := map[string]int{}
	daily := map[string][2]int{}
	var activity []ovActivity
	byRowID, byGatewayID := map[string]string{}, map[string]string{}
	stackRepo := func(name string) bool { return v.Repo == "" || name == v.Repo }
	short := s.shortIDs(st.member.TeamID, ins)
	for _, sr := range reads {
		byRowID[sr.In.ID], byGatewayID[sr.In.InstallID] = sr.In.Name, sr.In.Name
		row := rowOf(sr.In)
		// Every stack listed is the team's, so every member may open it.
		stk := ovStack{Name: row.Name, Domain: row.Domain, Link: "/installs/" + sr.In.ID, Short: short[sr.In.ID]}
		// The sweep may have stored the apps of a stack never read in full
		// (ReadAt zero): that is not a read to date.
		read := sr.Snap != nil && !sr.ReadAt.IsZero()
		switch {
		// A workspace the console cannot reach is ours to fix: it shows
		// no status of its own, only when its data is from; site admins
		// see why (Unreached) and so does the server log.
		case sr.Problem != "" && read:
			stk.Read = "Showing data from " + day(sr.ReadAt)
		case sr.Problem != "" || !read:
			stk.Read = "Nothing read from it yet"
		default:
			stk.Read = "Read " + day(sr.ReadAt)
		}
		if v.Stack != "" && sr.In.Name != v.Stack {
			continue
		}
		stk.Tools = s.stackToolLinks(sr)
		v.Stacks = append(v.Stacks, stk)
		if sr.Problem != "" {
			s.log.WarnContext(r.Context(), "overview: a workspace did not answer; the customer sees it as setting up", "install_id", sr.In.ID, "problem", sr.Problem)
			if read {
				v.Unreached = append(v.Unreached, "Couldn't reach "+sr.In.Name+", showing data from "+day(sr.ReadAt)+": "+sr.Problem)
			} else {
				v.Unreached = append(v.Unreached, "Couldn't reach "+sr.In.Name+", so nothing from it is shown yet: "+sr.Problem)
			}
		}
		if sr.Snap == nil {
			continue
		}
		sn := sr.Snap
		if len(sn.Missing) > 0 {
			v.Unreached = append(v.Unreached, sr.In.Name+" did not give its "+strings.Join(sn.Missing, ", ")+" this time.")
		}
		for _, sc := range sn.Scans {
			if !stackRepo(sc.Repo) || (v.LatestScan != nil && !sc.At.After(v.LatestScan.at)) {
				continue
			}
			word, tone := scanVerdict(sc.Verdict)
			v.LatestScan = &ovScan{Repo: sc.Repo, Commit: sc.Commit, Stack: sr.In.Name, When: day(sc.At), Verdict: word, Tone: tone,
				Link: "/installs/" + sr.In.ID + "/scans", Sum: sc.Sum, Vulns: sc.Vulns, at: sc.At}
		}
		for _, d := range sn.Daily {
			if stackRepo(d.Repo) {
				c := daily[d.Day]
				daily[d.Day] = [2]int{c[0] + d.Passed, c[1] + d.Failed}
			}
		}
		for _, b := range sn.Builds {
			if !stackRepo(b.Repo) || !buildNeedsAttention(b.State) {
				continue
			}
			row := attentionRow{Tone: "warn", Text: "The build of " + b.Repo + " was stopped by a check on " + sr.In.Name + "."}
			if b.State == "blocked" {
				row.Text = fmt.Sprintf("A security scan stopped the deploy of %s on %s: %d secrets, %d high.", b.Repo, sr.In.Name, b.Sum.Secrets, b.Sum.High)
			}
			if b.Scanned {
				row.Link, row.LinkText = "/installs/"+sr.In.ID+"/scans", "See the scan"
			}
			v.Attention = append(v.Attention, row)
		}
		for _, d := range sn.Deploys {
			if v.Repo != "" && d.Name != argoName(v.Repo) {
				continue
			}
			// Deploy health is ours to look after: only site admins see it.
			if !siteAdmin || !deployNeedsAttention(d) {
				continue
			}
			if healthTone(d.Health) == "bad" {
				v.Attention = append(v.Attention, attentionRow{Tone: "warn", Text: d.Name + " is " + strings.ToLower(d.Health) + " on " + sr.In.Name + "."})
			} else {
				v.Attention = append(v.Attention, attentionRow{Tone: "warn", Text: "The blue/green switch of " + d.Name + " failed on " + sr.In.Name + "."})
			}
		}
		// Apps belong to no repository: the ring counts them all, and only
		// their attention rows keep to a repository filter.
		for _, a := range sn.Apps {
			if !appGone(a.State) {
				appStates[a.shown()]++
			}
		}
		if v.Repo == "" {
			for _, a := range sn.Apps {
				if !a.needsAttention() {
					continue
				}
				link := "/installs/" + sr.In.ID + "/apps"
				if a.ID != "" {
					link += "/" + a.ID
				}
				row := attentionRow{Tone: "warn", Text: a.Name + " on " + sr.In.Name + " needs your input to finish its setup."}
				linkText := "Finish setup"
				if a.notAnswering() {
					row.Text, linkText = a.Name+" on "+sr.In.Name+": "+healthReason(a.Health, s.now()), healthButton
				}
				if !v.ReadOnly { // a contributor cannot finish it
					row.Link, row.LinkText = link, linkText
				}
				v.Attention = append(v.Attention, row)
			}
			for _, c := range sn.Calls {
				act := ovActivity{at: c.At, When: day(c.At), Stack: sr.In.Name, Who: "API key " + c.Key, Avatar: aiAvatar, AI: true, What: c.Tool, Result: callWords(c.Status), Tone: tone(c.Status)}
				if v.ReadOnly {
					// A contributor sees the tool, not whose key or what it touched.
					act.Who = "a teammate's API key"
				} else {
					act.Detail = c.Target
				}
				activity = append(activity, act)
			}
		}
	}
	if v.Repo == "" {
		activity = append(activity, s.peopleActivity(r, byRowID, byGatewayID, v.Stack)...)
		v.Attention = append(v.Attention, s.teamAttention(st.member, ins, v.Stack)...)
	}
	sort.SliceStable(activity, func(i, j int) bool { return activity[i].at.After(activity[j].at) })
	sort.SliceStable(v.Attention, func(i, j int) bool { return v.Attention[i].Tone == "bad" && v.Attention[j].Tone != "bad" })
	v.Recent = activity[:min(len(activity), overviewRecent)]
	v.Health = donut(appHealthShown(appStates))
	v.Builds = stackedBars(lastDays(daily, s.now()))
	return v
}

// lastDays lays the daily build counts out on the chart's days, oldest
// first, today last.
func lastDays(daily map[string][2]int, now time.Time) []barDay {
	y, m, d := now.UTC().Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	out := make([]barDay, buildDays)
	for i := range out {
		at := today.AddDate(0, 0, i-(buildDays-1))
		c := daily[at.Format("2006-01-02")]
		out[i] = barDay{Label: at.Format("Jan 2"), Passed: c[0], Failed: c[1]}
	}
	out[buildDays-1].Label = "Today"
	return out
}

// What needs a look, the same on the overview and for the bell on every
// page: a build that failed or was blocked, an unhealthy deploy or failed
// blue/green switch, an app waiting for setup or that did not install.
func buildNeedsAttention(state string) bool { return state == "failed" || state == "blocked" }

func deployNeedsAttention(d snapDeploy) bool {
	return healthTone(d.Health) == "bad" || d.BlueGreen == "switch failed"
}

// needsAttention reports whether a stored read's app asks the customer to
// act: only when it needs their input, its first-run setup or an address
// that is not answering (shownStateWith). A failed app is ours to fix.
func (a snapApp) needsAttention() bool { return a.shown() == shownNeedsInput }

// notAnswering is appNotAnswering for a stored read's app.
func (a snapApp) notAnswering() bool { return !a.SetupStopped && runsNotAnswering(a.State, a.Health) }

// snapNeedsAttention reports whether a stack's read has anything for a
// customer's Needs attention. Deploy health is for site admins only, so it
// never lights the bell.
func snapNeedsAttention(sn *stackSnap) bool {
	if sn == nil {
		return false
	}
	for _, b := range sn.Builds {
		if buildNeedsAttention(b.State) {
			return true
		}
	}
	for _, a := range sn.Apps {
		if a.needsAttention() {
			return true
		}
	}
	return false
}

// teamNeedsAttention lights the bell on pages other than the overview:
// anything the team's overview would list under Needs attention, read
// from the stored reads only, so no page asks a gateway for it. The answer
// is kept per team and role for bellFor, and forgotten when the team's
// overview is read again, so most pages read no snapshot at all.
func (s *Server) teamNeedsAttention(a *Account) bool {
	if a == nil || a.TeamRole == "" {
		return false
	}
	now := s.now()
	if on, ok := s.bell.get(a.TeamID, a.TeamRole, now); ok {
		return on
	}
	// Taken before the reads: an answer from reads older than a refresh
	// that ends meanwhile is not kept.
	gen := s.bell.generation(a.TeamID)
	ins, err := s.store.ListInstalls(a.TeamID)
	if err != nil {
		return false
	}
	// Two members' installs of the same stack hold the same read, so the
	// answer is the same without merging them (which would open every
	// install's key).
	on := false
	for _, in := range ins {
		if c, err := s.store.OverviewCache(in.ID); err == nil && snapNeedsAttention(decodeSnap(c.Body)) {
			on = true
			break
		}
	}
	if !on {
		m := &Membership{TeamID: a.TeamID, Role: a.TeamRole}
		on = len(s.teamAttention(m, ins, "")) > 0
	}
	s.bell.put(a.TeamID, a.TeamRole, on, now, gen)
	return on
}

// workspaceNeedsAttention is the bell inside one workspace: its stored read
// and the team's to-dos about it, nothing about the team's other
// workspaces. Both reads are local.
func (s *Server) workspaceNeedsAttention(a *Account, id string) bool {
	if a == nil || a.TeamRole == "" {
		return false
	}
	if c, err := s.store.OverviewCache(id); err == nil && snapNeedsAttention(decodeSnap(c.Body)) {
		return true
	}
	in, err := s.store.Install(a.TeamID, id)
	if err != nil {
		return false
	}
	m := &Membership{TeamID: a.TeamID, Role: a.TeamRole}
	return len(s.teamAttention(m, []Install{in}, in.Name)) > 0
}

// bellFor is how long the bell's answer for a team is kept.
const bellFor = 60 * time.Second

// bellCache keeps the bell's answer per team and role (a team admin's also
// counts access about to end). It is safe for concurrent use. Each forget
// moves the team's generation on, and put keeps an answer only when the
// generation is still the one taken before its reads.
type bellCache struct {
	mu  sync.Mutex
	m   map[bellKey]bellEntry
	gen map[int64]uint64 // per team, moved on by forget(team)
	all uint64           // moved on by forget(0)
}

type bellKey struct {
	team int64
	role Role
}

type bellEntry struct {
	on bool
	at time.Time
}

func (c *bellCache) get(team int64, role Role, now time.Time) (on, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[bellKey{team, role}]
	if !ok || now.Sub(e.at) >= bellFor || now.Before(e.at) {
		return false, false
	}
	return e.on, true
}

// generation is the team's generation now, for put.
func (c *bellCache) generation(team int64) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.all + c.gen[team]
}

// put keeps an answer worked out from reads made at generation gen, unless
// the team's answers were forgotten since.
func (c *bellCache) put(team int64, role Role, on bool, now time.Time, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.all+c.gen[team] != gen {
		return
	}
	if c.m == nil {
		c.m = map[bellKey]bellEntry{}
	}
	for k, e := range c.m { // keep it small: drop stale answers
		if now.Sub(e.at) >= bellFor {
			delete(c.m, k)
		}
	}
	c.m[bellKey{team, role}] = bellEntry{on: on, at: now}
}

// forget drops the team's answers, for every role; team 0 drops them all.
func (c *bellCache) forget(team int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if team == 0 {
		c.all++
	} else {
		if c.gen == nil {
			c.gen = map[int64]uint64{}
		}
		c.gen[team]++
	}
	for k := range c.m {
		if team == 0 || k.team == team {
			delete(c.m, k)
		}
	}
}

func choices(set map[string]bool, chosen string) []filterChoice {
	var names []string
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]filterChoice, 0, len(names))
	for _, n := range names {
		out = append(out, filterChoice{Value: n, Selected: n == chosen})
	}
	return out
}

// argoName is the ArgoCD application the build job makes for a repository.
func argoName(repo string) string {
	return strings.NewReplacer("/", "-", ".", "-", "_", "-").Replace(strings.ToLower(repo))
}

func healthTone(h string) string {
	switch h {
	case "Healthy":
		return "ok"
	case "Degraded", "Missing":
		return "bad"
	case "Progressing", "Suspended":
		return "warn"
	}
	return "neutral"
}

func appWords(state string) string {
	if state == "" {
		return "Not known"
	}
	return stateLabel(state)
}

// words is appWords for a stored read's app, its health included.
func (a snapApp) words() string {
	if a.State == "" {
		return appWords("")
	}
	return shownLabel(a.shown())
}

func callWords(status string) string {
	switch status {
	case "ok":
		return "Done"
	case "refused":
		return "Refused"
	case "rate_limited":
		return "Over the limit"
	case "upstream_error", "handler_error":
		return "Not completed"
	case "upstream_timeout":
		return "Timed out"
	case "not_found":
		return "No such tool"
	case "revoked":
		return "Key revoked"
	case "unauthenticated":
		return "Not signed in"
	}
	return "Not completed"
}

// peopleActions are the console audit rows the overview shows, in words.
var peopleActions = map[string]string{
	"install_added":                "connected a workspace",
	"install_removed":              "removed a workspace from the console",
	"install_renamed":              "renamed a workspace",
	"install_request_queued":       "asked a workspace to add or remove a tool",
	"install_base_domain":          "set a workspace's base domain",
	"install_base_domain_verified": "checked a workspace's base domain",
	"app_created":                  "added an app",
	"app_request_queued":           "asked a workspace to change an app",
	"app_setup_opened":             "opened an app's setup page",
	"app_credentials_changed":      "changed an app's credentials",
	"app_forgotten":                "cleared a removed app",
	"key_created":                  "created an API key",
	"key_revoked":                  "revoked an API key",
	"order_created":                "set up a workspace",
	"order_deleted":                "removed a workspace",
	"workspace_suspended":          "suspended a workspace",
	"workspace_restored":           "restored a workspace",
	"team_invite_created":          "invited someone to the team",
	"member_role_changed":          "changed someone's role",
	"member_removed":               "removed someone from the team",
}

// adminAction is a team admin's action, which a contributor never sees.
func adminAction(a string) bool {
	return strings.HasPrefix(a, "team_") || strings.HasPrefix(a, "member_")
}

// peopleActivity is what the team's members did in the console since they
// joined it, newest first. A row names a stack only by its name; ids in
// the log stay there. A contributor sees only their own actions, as
// "You", and no team admin action.
func (s *Server) peopleActivity(r *http.Request, byRowID, byGatewayID map[string]string, stack string) []ovActivity {
	st := stateOf(r)
	readOnly := st.member.Role == RoleContributor
	members, err := s.store.TeamMembers(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	emails, joined, avatars := map[int64]string{}, map[int64]time.Time{}, map[int64]Avatar{}
	var ids []int64
	for _, m := range members {
		if readOnly && m.AccountID != st.account.ID {
			continue
		}
		emails[m.AccountID], joined[m.AccountID] = m.Email, m.CreatedAt
		avatars[m.AccountID] = avatarOf(m.AccountID, m.Email, m.AvatarStyle, m.AvatarColour, m.AvatarPhoto)
		ids = append(ids, m.AccountID)
	}
	actions := make([]string, 0, len(peopleActions))
	for a := range peopleActions {
		if readOnly && adminAction(a) {
			continue
		}
		actions = append(actions, a)
	}
	sort.Strings(actions)
	rows, err := s.store.AuditOf(ids, actions, 200)
	if err != nil {
		panic(err)
	}
	var out []ovActivity
	for _, a := range rows {
		if a.At.Before(joined[a.AccountID]) {
			continue // before they were in this team
		}
		name := ""
		f := strings.Fields(a.Detail)
		if len(f) >= 2 {
			switch f[0] {
			case "install":
				name = byRowID[f[1]]
			case "stack":
				name = byGatewayID[f[1]]
			}
		}
		if stack != "" && name != stack {
			continue
		}
		who := personName(emails[a.AccountID])
		if readOnly {
			who = "You"
		}
		out = append(out, ovActivity{at: a.At, When: day(a.At), Stack: name, Who: who, Avatar: avatars[a.AccountID], What: peopleActions[a.Action], Result: "Done", Tone: "ok"})
	}
	if readOnly {
		return out
	}
	// What Hatchyard support did in the account (viewas.go, ops_ssh.go).
	support, err := s.store.supportOf(st.member.TeamID, 50)
	if err != nil {
		panic(err)
	}
	for _, a := range support {
		name := ""
		if f := strings.Fields(a.Detail); len(f) >= 2 && f[0] == "install" {
			name = byRowID[f[1]]
		}
		if stack != "" && name != stack {
			continue
		}
		out = append(out, ovActivity{at: a.At, When: day(a.At), Stack: name, Who: "Hatchyard support", Avatar: supportAvatar,
			What: supportWords[a.Kind], Result: "Done", Tone: "ok"})
	}
	return out
}

// teamAttention is the team's own to-dos for member m: contributors whose
// access ends soon and base domains not checked yet, both for admins only:
// only they can set a domain.
func (s *Server) teamAttention(m *Membership, ins []Install, stack string) []attentionRow {
	var out []attentionRow
	if m.Role == RoleAdmin && stack == "" {
		// Without the member list there is no to-do to show; the rest of
		// the page still draws.
		members, _ := s.store.TeamMembers(m.TeamID)
		soon := s.now().Add(14 * 24 * time.Hour)
		for _, o := range members {
			if o.Role == RoleContributor && !o.Expires.IsZero() && o.Expires.After(s.now()) && o.Expires.Before(soon) {
				out = append(out, attentionRow{Tone: "warn", Text: o.Email + "'s access ends " + day(o.Expires) + ".", Link: "/team", LinkText: "Open team"})
			}
		}
	}
	if m.Role == RoleAdmin {
		for _, in := range ins {
			if in.BaseDomain == "" || in.BaseVerified || (stack != "" && in.Name != stack) {
				continue
			}
			out = append(out, attentionRow{Tone: "warn", Text: "The base domain " + in.BaseDomain + " on " + in.Name + " is not checked yet, so no app gets a name under it.",
				Link: "/installs/" + in.ID + "/edit", LinkText: "Check DNS"})
		}
	}
	return out
}
