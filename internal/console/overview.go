package console

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The overview is the team's home: one page across every stack of the
// team (the installs of each member whose access has not ended), with what
// needs attention first, then repositories, builds, deploys, apps and
// activity. It is read-only for every role. Nobody grants repositories or
// apps one by one today, so a contributor sees the team's stacks like
// everyone else, read-only, without the AI calls' details and without the
// team admin's to-dos.

// overviewPage is how many rows a section of the overview shows at once.
const overviewPage = 20

// stackRead is one stack as the overview has it this time.
type stackRead struct {
	In      Install
	Snap    *stackSnap
	ReadAt  time.Time // when Snap was read; zero when never
	Problem string    // why the newest try failed, "" when it did not
	Own     bool      // the signed-in account's own install: its pages may be linked
}

// gatherOverview reads every stack, from the cache when it is fresh, and
// otherwise from the gateway, overviewParallel at a time, each within
// overviewStackTimeout. A stack that fails keeps its last good read.
func (s *Server) gatherOverview(ctx context.Context, ins []Install, viewer int64) []stackRead {
	out := make([]stackRead, len(ins))
	sem := make(chan struct{}, overviewParallel)
	var wg sync.WaitGroup
	for i := range ins {
		out[i] = stackRead{In: ins[i], Own: ins[i].AccountID == viewer}
		c, err := s.store.OverviewCache(ins[i].ID)
		if err == nil {
			out[i].Snap, out[i].ReadAt, out[i].Problem = decodeSnap(c.Body), c.ReadAt, c.Problem
			if s.now().Sub(c.TriedAt) < overviewFresh && s.now().Sub(c.TriedAt) >= 0 {
				continue
			}
		}
		wg.Add(1)
		go func(sr *stackRead) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			snap, problem := s.readStackSafely(ctx, &sr.In)
			now := s.now()
			if problem != nil {
				sr.Problem = problem.msg
				if err := s.store.PutOverviewProblem(sr.In.ID, problem.msg, now); err != nil {
					fmt.Fprintf(s.log, "hatchyard console: the overview could not note a stack it could not read: %v\n", err)
				}
				return
			}
			body, _ := json.Marshal(snap)
			sr.Snap, sr.ReadAt, sr.Problem = snap, now, ""
			if err := s.store.PutOverviewRead(sr.In.ID, string(body), now); err != nil {
				fmt.Fprintf(s.log, "hatchyard console: the overview could not keep what it read: %v\n", err)
			}
		}(&out[i])
	}
	wg.Wait()
	return out
}

// readStackSafely reads one stack within its time limit. A panic in the
// read is a failed read, not a crashed console.
func (s *Server) readStackSafely(ctx context.Context, in *Install) (snap *stackSnap, problem *overviewProblem) {
	ctx, cancel := context.WithTimeout(ctx, s.overviewTimeout)
	defer cancel()
	defer func() {
		if v := recover(); v != nil {
			snap, problem = nil, problemOdd
		}
	}()
	snap, err := s.readStack(ctx, in)
	if err != nil {
		if ctx.Err() != nil {
			return nil, problemNoAnswer
		}
		return nil, overviewProblemOf(err)
	}
	return snap, nil
}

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

type overviewView struct {
	Stack, Repo  string // the filters, as chosen
	StackChoices []filterChoice
	RepoChoices  []filterChoice
	Filtered     bool
	// Unreached says, for each stack that did not answer, which data is shown.
	Unreached []string
	Stats     struct{ Stacks, Repos, Builds, Apps, Attention int }
	Attention []attentionRow
	Repos     []ovRepo
	ReposP    pager
	Builds    []ovBuild
	BuildsP   pager
	Deploys   []ovDeploy
	DeploysP  pager
	Apps      []ovApp
	AppsP     pager
	Activity  []ovActivity
	ActivityP pager
	Stacks    []ovStack
	// ReadOnly is a contributor's view.
	ReadOnly bool
}

type filterChoice struct {
	Value    string
	Selected bool
}

type pager struct {
	From, To, Total int
	Prev, Next      string
}

type attentionRow struct {
	Tone, Text, Link, LinkText string
}

type ovRepo struct {
	Name, Stack, Commit, Message, Author, When string
	AI                                         bool
}

type ovBuild struct {
	Repo, Stack, State, Tone, Commit, When, By, Findings string
	Scanned                                              bool
	Secrets, High, Misconfig, CodeErrors                 int
}

type ovDeploy struct {
	Name, Stack, Revision, Health, HealthTone, Sync, BlueGreen, BlueGreenTone, URL string
}

type ovApp struct {
	Name, Recipe, Version, Stack, State, Tone, URL, Link string
}

type ovActivity struct {
	When, Stack, Who, What, Result, Tone, Detail string
	AI                                           bool
	at                                           time.Time
}

type ovStack struct {
	Name, Domain, Link, State, Tone, Read string
}

// home is the start page. With no stack and no server yet it is the
// getting-started page; otherwise it is the team's overview.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	ins, err := s.store.TeamInstalls(st.member.TeamID, s.now())
	if err != nil {
		panic(err)
	}
	orders, err := s.store.ListOrders(st.account.ID)
	if err != nil {
		panic(err)
	}
	p := page{Title: "Overview", Account: st.account, CSRF: st.session.CSRF, OrderingOff: s.provision == nil}
	for _, o := range orders {
		s.expireOrder(&o)
		if o.State == orderDeleted {
			continue
		}
		p.Orders = append(p.Orders, orderRowOf(o))
	}
	if len(ins) == 0 {
		s.render(w, http.StatusOK, "home", p)
		return
	}
	p.Overview = s.overviewOf(r, dedupeStacks(ins, st.account.ID))
	s.render(w, http.StatusOK, "overview", p)
}

// dedupeStacks keeps one install per gateway: two members who both added a
// server see it once, through the viewer's own install when there is one.
func dedupeStacks(ins []Install, viewer int64) []Install {
	byGW := map[string]int{}
	var out []Install
	for _, in := range ins {
		if j, ok := byGW[in.InstallID]; ok {
			if in.AccountID == viewer && out[j].AccountID != viewer {
				out[j] = in
			}
			continue
		}
		byGW[in.InstallID] = len(out)
		out = append(out, in)
	}
	return out
}

func (s *Server) overviewOf(r *http.Request, ins []Install) *overviewView {
	st := stateOf(r)
	q := r.URL.Query()
	v := &overviewView{Stack: q.Get("stack"), Repo: q.Get("repo"), ReadOnly: st.member.Role == RoleContributor}
	reads := s.gatherOverview(r.Context(), ins, st.account.ID)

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

	var repos []ovRepo
	var builds []ovBuild
	var deploys []ovDeploy
	var apps []ovApp
	var activity []ovActivity
	byRowID, byGatewayID := map[string]string{}, map[string]string{}
	stackRepo := func(name string) bool { return v.Repo == "" || name == v.Repo }
	for _, sr := range reads {
		byRowID[sr.In.ID], byGatewayID[sr.In.InstallID] = sr.In.Name, sr.In.Name
		row := rowOf(sr.In)
		stk := ovStack{Name: row.Name, Domain: row.Domain}
		if sr.Own {
			stk.Link = "/installs/" + sr.In.ID
		}
		switch {
		case sr.Problem != "" && sr.Snap != nil:
			stk.State, stk.Tone, stk.Read = "Couldn't reach", "warn", "Showing data from "+day(sr.ReadAt)
		case sr.Problem != "":
			stk.State, stk.Tone, stk.Read = "Couldn't reach", "bad", "Nothing read from it yet"
		default:
			stk.State, stk.Tone, stk.Read = "Connected", "ok", "Read "+day(sr.ReadAt)
		}
		if v.Stack != "" && sr.In.Name != v.Stack {
			continue
		}
		v.Stacks = append(v.Stacks, stk)
		if sr.Problem != "" {
			if sr.Snap != nil {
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
		for _, rp := range sn.Repos {
			if !stackRepo(rp.Name) {
				continue
			}
			repos = append(repos, ovRepo{Name: rp.Name, Stack: sr.In.Name, Commit: rp.Commit, Message: rp.Message, Author: rp.Author, AI: rp.AI, When: when(rp.At)})
		}
		for _, b := range sn.Builds {
			if !stackRepo(b.Repo) {
				continue
			}
			ob := ovBuild{Repo: b.Repo, Stack: sr.In.Name, State: buildWords(b.State), Tone: buildTone(b.State), Commit: b.Commit, When: when(b.At), By: b.By,
				Scanned: b.Scanned, Secrets: b.Sum.Secrets, High: b.Sum.High, Misconfig: b.Sum.Misconfig, CodeErrors: b.Sum.CodeErrors}
			if sr.Own && b.Scanned {
				ob.Findings = "/installs/" + sr.In.ID + "/scans"
			}
			builds = append(builds, ob)
			switch b.State {
			case "failed":
				v.Attention = append(v.Attention, attentionRow{Tone: "bad", Text: "The build of " + b.Repo + " failed on " + sr.In.Name + ".", Link: ob.Findings, LinkText: "See findings"})
			case "blocked":
				v.Attention = append(v.Attention, attentionRow{Tone: "bad", Text: fmt.Sprintf("A security scan stopped the deploy of %s on %s: %d secrets, %d high.", b.Repo, sr.In.Name, b.Sum.Secrets, b.Sum.High), Link: ob.Findings, LinkText: "See findings"})
			}
		}
		for _, d := range sn.Deploys {
			if v.Repo != "" && d.Name != argoName(v.Repo) {
				continue
			}
			od := ovDeploy{Name: d.Name, Stack: sr.In.Name, Revision: d.Revision, Health: d.Health, HealthTone: healthTone(d.Health), Sync: d.Sync, BlueGreen: d.BlueGreen, BlueGreenTone: blueGreenTone(d.BlueGreen), URL: d.URL}
			deploys = append(deploys, od)
			if od.HealthTone == "bad" {
				v.Attention = append(v.Attention, attentionRow{Tone: "bad", Text: d.Name + " is " + strings.ToLower(d.Health) + " on " + sr.In.Name + "."})
			} else if d.BlueGreen == "switch failed" {
				v.Attention = append(v.Attention, attentionRow{Tone: "bad", Text: "The blue/green switch of " + d.Name + " failed on " + sr.In.Name + "."})
			}
		}
		if v.Repo == "" {
			for _, a := range sn.Apps {
				oa := ovApp{Name: a.Name, Recipe: a.Recipe, Version: a.Version, Stack: sr.In.Name, State: appWords(a.State), Tone: appTone(a.State), URL: a.URL}
				if sr.Own {
					oa.Link = "/installs/" + sr.In.ID + "/apps"
				}
				apps = append(apps, oa)
				switch a.State {
				case "needs-setup":
					v.Attention = append(v.Attention, attentionRow{Tone: "warn", Text: a.Name + " on " + sr.In.Name + " is waiting for its setup.", Link: oa.Link, LinkText: "Finish setup"})
				case "failed":
					v.Attention = append(v.Attention, attentionRow{Tone: "bad", Text: a.Name + " did not install on " + sr.In.Name + ".", Link: oa.Link, LinkText: "Open apps"})
				}
			}
			for _, c := range sn.Calls {
				act := ovActivity{at: c.At, When: day(c.At), Stack: sr.In.Name, Who: "AI key " + c.Key, AI: true, What: c.Tool, Result: callWords(c.Status), Tone: tone(c.Status)}
				if !v.ReadOnly {
					act.Detail = c.Args
				}
				activity = append(activity, act)
			}
		}
	}
	if v.Repo == "" {
		activity = append(activity, s.peopleActivity(st.member.TeamID, byRowID, byGatewayID, v.Stack)...)
		v.Attention = append(v.Attention, s.teamAttention(r, ins, v.Stack)...)
	}
	sort.SliceStable(repos, func(i, j int) bool { return repos[i].When > repos[j].When })
	sort.SliceStable(activity, func(i, j int) bool { return activity[i].at.After(activity[j].at) })
	sort.SliceStable(v.Attention, func(i, j int) bool { return v.Attention[i].Tone == "bad" && v.Attention[j].Tone != "bad" })

	v.Stats.Stacks, v.Stats.Repos, v.Stats.Attention = len(v.Stacks), len(repos), len(v.Attention)
	for _, b := range builds {
		if b.Tone == "bad" {
			v.Stats.Builds++
		}
	}
	for _, a := range apps {
		if a.Tone == "ok" {
			v.Stats.Apps++
		}
	}
	base := url.Values{}
	if v.Stack != "" {
		base.Set("stack", v.Stack)
	}
	if v.Repo != "" {
		base.Set("repo", v.Repo)
	}
	var lo, hi int
	lo, hi, v.ReposP = paginate(len(repos), q.Get("rp"), "rp", base)
	v.Repos = repos[lo:hi]
	lo, hi, v.BuildsP = paginate(len(builds), q.Get("bp"), "bp", base)
	v.Builds = builds[lo:hi]
	lo, hi, v.DeploysP = paginate(len(deploys), q.Get("dp"), "dp", base)
	v.Deploys = deploys[lo:hi]
	lo, hi, v.AppsP = paginate(len(apps), q.Get("pp"), "pp", base)
	v.Apps = apps[lo:hi]
	lo, hi, v.ActivityP = paginate(len(activity), q.Get("ap"), "ap", base)
	v.Activity = activity[lo:hi]
	return v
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

// paginate picks the rows of page raw (1-based) and the links around it.
func paginate(total int, raw, param string, base url.Values) (int, int, pager) {
	pages := max(1, (total+overviewPage-1)/overviewPage)
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		n = 1
	}
	n = min(n, pages)
	lo, hi := (n-1)*overviewPage, min(n*overviewPage, total)
	p := pager{From: lo + 1, To: hi, Total: total}
	link := func(to int) string {
		q := url.Values{}
		for k, vs := range base {
			q[k] = vs
		}
		if to > 1 {
			q.Set(param, strconv.Itoa(to))
		}
		if len(q) == 0 {
			return "/"
		}
		return "/?" + q.Encode()
	}
	if n > 1 {
		p.Prev = link(n - 1)
	}
	if n < pages {
		p.Next = link(n + 1)
	}
	return lo, hi, p
}

// argoName is the ArgoCD application the build job makes for a repository.
func argoName(repo string) string {
	return strings.NewReplacer("/", "-", ".", "-", "_", "-").Replace(strings.ToLower(repo))
}

func when(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return day(t)
}

func buildWords(state string) string {
	switch state {
	case "passed":
		return "Passed"
	case "blocked":
		return "Blocked"
	case "running":
		return "Running"
	case "failed":
		return "Failed"
	case "stopped":
		return "Stopped"
	}
	return "Not known"
}

func buildTone(state string) string {
	switch state {
	case "passed":
		return "ok"
	case "blocked", "failed":
		return "bad"
	case "running":
		return "warn"
	}
	return "neutral"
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

func blueGreenTone(b string) string {
	switch b {
	case "new version live":
		return "ok"
	case "switch failed":
		return "bad"
	case "waiting to switch", "switching":
		return "warn"
	}
	return "neutral"
}

func appWords(state string) string {
	switch state {
	case "needs-setup":
		return "Waiting for setup"
	case "new":
		return "Not installed yet"
	}
	if state == "" {
		return "Not known"
	}
	return strings.ToUpper(state[:1]) + state[1:]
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
		return "Failed"
	case "upstream_timeout":
		return "Timed out"
	case "not_found":
		return "No such tool"
	}
	return strings.ReplaceAll(status, "_", " ")
}

// peopleActions are the console audit rows the overview shows, in words.
var peopleActions = map[string]string{
	"install_added":                "connected a stack",
	"install_removed":              "removed a stack from the console",
	"install_renamed":              "renamed a stack",
	"install_request_queued":       "asked a stack to add or remove a tool",
	"install_base_domain":          "set a stack's base domain",
	"install_base_domain_verified": "checked a stack's base domain",
	"app_created":                  "installed an app",
	"app_request_queued":           "asked a stack to change an app",
	"app_setup_opened":             "opened an app's setup page",
	"app_credentials_changed":      "changed an app's credentials",
	"app_forgotten":                "cleared a removed app",
	"key_created":                  "made a key for an AI",
	"key_revoked":                  "revoked an AI key",
	"order_created":                "ordered a server",
	"order_deleted":                "deleted a server",
	"team_invite_created":          "invited someone to the team",
	"member_role_changed":          "changed someone's role",
	"member_removed":               "removed someone from the team",
}

// peopleActivity is what the team's members did in the console, newest
// first. A row names a stack only by its name; ids in the log stay there.
func (s *Server) peopleActivity(teamID int64, byRowID, byGatewayID map[string]string, stack string) []ovActivity {
	members, err := s.store.TeamMembers(teamID)
	if err != nil {
		panic(err)
	}
	emails := map[int64]string{}
	var ids []int64
	for _, m := range members {
		emails[m.AccountID] = m.Email
		ids = append(ids, m.AccountID)
	}
	actions := make([]string, 0, len(peopleActions))
	for a := range peopleActions {
		actions = append(actions, a)
	}
	sort.Strings(actions)
	rows, err := s.store.AuditOf(ids, actions, 200)
	if err != nil {
		panic(err)
	}
	var out []ovActivity
	for _, a := range rows {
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
		out = append(out, ovActivity{at: a.At, When: day(a.At), Stack: name, Who: emails[a.AccountID], What: peopleActions[a.Action], Result: "Done", Tone: "ok"})
	}
	return out
}

// teamAttention is the team's own to-dos: contributors whose access ends
// soon (for admins) and base domains not checked yet (for admins and
// developers).
func (s *Server) teamAttention(r *http.Request, ins []Install, stack string) []attentionRow {
	st := stateOf(r)
	var out []attentionRow
	if st.member.Role == RoleAdmin && stack == "" {
		members, err := s.store.TeamMembers(st.member.TeamID)
		if err != nil {
			panic(err)
		}
		soon := s.now().Add(14 * 24 * time.Hour)
		for _, m := range members {
			if m.Role == RoleContributor && !m.Expires.IsZero() && m.Expires.After(s.now()) && m.Expires.Before(soon) {
				out = append(out, attentionRow{Tone: "warn", Text: m.Email + "'s access ends " + day(m.Expires) + ".", Link: "/team", LinkText: "Open team"})
			}
		}
	}
	if st.member.Role == RoleAdmin || st.member.Role == RoleDeveloper {
		for _, in := range ins {
			if in.BaseDomain == "" || in.BaseVerified || (stack != "" && in.Name != stack) {
				continue
			}
			row := attentionRow{Tone: "warn", Text: "The base domain " + in.BaseDomain + " on " + in.Name + " is not checked yet, so no app gets a name under it."}
			if in.AccountID == st.account.ID {
				row.Link, row.LinkText = "/installs/"+in.ID+"/edit", "Check DNS"
			}
			out = append(out, row)
		}
	}
	return out
}
