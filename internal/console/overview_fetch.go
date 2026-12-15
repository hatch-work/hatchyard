package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// The overview reads every stack of the team. It never uses an operator key
// to read: each install gets its own read-only key (the observer grant,
// which opens only the audit log, scans, apps, bundles and install id, plus
// the read scopes of Gitea, Jenkins, ArgoCD and the gateway's build
// queue, where installed), made once with the
// operator key and kept sealed.
const (
	// overviewFresh is how long a stack's read is used before it is read
	// again.
	overviewFresh = 60 * time.Second
	// overviewStackTimeout bounds everything the overview asks one stack
	// for on one page view.
	overviewStackTimeout = 6 * time.Second
	// overviewDetail is how many repositories (and deploys) per stack get a
	// second call for their newest commit (or version).
	overviewDetail = 10
	// overviewKeyPrefix names the overview's keys on each gateway.
	overviewKeyPrefix = "console-overview"
	// aiCommitter is the Gitea account the gateway's Gitea tools act as: a
	// commit by it was made by an AI through the gateway.
	aiCommitter = templates.GiteaAdmin
	// overviewCalls is how many of a stack's newest AI calls are kept.
	overviewCalls = 60
	// overviewRepos is how many repositories one listing asks for: one
	// page of the organisation's, and one of the newest the search finds.
	overviewRepos = 50
)

// overviewTools are the platform tools the overview reads through MCP, with
// the scope its key gets on each.
var overviewTools = []string{"gitea", "jenkins", "argocd"}

// overviewReads are the bundles the overview key may read: the platform
// tools, and the gateway's own build queue.
var overviewReads = append(slices.Clone(overviewTools), "builds")

// stackSnap is one stack's read, as cached. It holds nothing secret: names,
// states, short commit ids and plain messages. Addresses that carry the
// server's IP are dropped before it is stored.
type stackSnap struct {
	Repos   []snapRepo   `json:"repos"`
	Builds  []snapBuild  `json:"builds"`
	Deploys []snapDeploy `json:"deploys"`
	Apps    []snapApp    `json:"apps"`
	Calls   []snapCall   `json:"calls"`
	// Bundles are the names of the platform tools installed on the stack,
	// for the links on the Stacks card. Empty when they could not be read.
	Bundles []string `json:"bundles,omitempty"`
	// Missing names the parts that could not be read this time, in words.
	Missing []string `json:"missing,omitempty"`
	// Daily counts the finished builds of each repository on each of the
	// last buildDays days, for the overview's build chart.
	Daily []snapDay `json:"daily,omitempty"`
	// Scans are the newest scan of each repository, for the overview's
	// Latest scan card. Reads stored before it existed have none.
	Scans []snapScan `json:"scans,omitempty"`
	// AppsAt and BundlesAt are when Apps and Bundles were read (Unix
	// nanoseconds; 0 in reads stored before they existed). Pages and the
	// sweep write them on their own (PutOverviewApps): the newest win,
	// whichever wrote them.
	AppsAt    int64 `json:"apps_at,omitempty"`
	BundlesAt int64 `json:"bundles_at,omitempty"`
}

// snapScan is one repository's newest scan: its counts, never its list.
type snapScan struct {
	Repo    string              `json:"repo"`
	Commit  string              `json:"commit,omitempty"`
	Verdict string              `json:"verdict,omitempty"`
	Sum     gateway.ScanSummary `json:"sum"`
	Vulns   vulnTally           `json:"vulns"`
	At      time.Time           `json:"at,omitzero"`
}

// snapDay is how many builds of one repository passed, and how many
// failed or were blocked by a scan, on one day (UTC, as 2006-01-02).
type snapDay struct {
	Day    string `json:"day"`
	Repo   string `json:"repo"`
	Passed int    `json:"passed,omitempty"`
	Failed int    `json:"failed,omitempty"`
}

// buildDays is how many days the build chart covers, today included.
const buildDays = 14

// buildRun is one finished build: a Jenkins run, or a scan with no run
// read for its commit.
type buildRun struct {
	Repo, Commit string
	At           time.Time
	Failed       bool
}

type snapRepo struct {
	Name    string    `json:"name"` // org/name
	Commit  string    `json:"commit,omitempty"`
	Message string    `json:"message,omitempty"`
	Author  string    `json:"author,omitempty"`
	AI      bool      `json:"ai,omitempty"`
	At      time.Time `json:"at,omitzero"`
}

type snapBuild struct {
	Repo     string              `json:"repo"`
	Commit   string              `json:"commit,omitempty"`
	State    string              `json:"state"` // passed, blocked, running, failed, stopped
	Scanned  bool                `json:"scanned,omitempty"`
	Verdict  string              `json:"verdict,omitempty"`
	Sum      gateway.ScanSummary `json:"sum"`
	By       string              `json:"by,omitempty"`
	At       time.Time           `json:"at,omitzero"`
	Blocking bool                `json:"blocking,omitempty"`
}

type snapDeploy struct {
	Name      string `json:"name"`
	Revision  string `json:"revision,omitempty"`
	Health    string `json:"health,omitempty"`
	Sync      string `json:"sync,omitempty"`
	BlueGreen string `json:"blue_green,omitempty"`
	// WaitsForRoom: the new version of a blue/green release is held
	// because the app's limit has no room for it until the previous
	// version stops. Only this flag is kept, never the message itself.
	WaitsForRoom bool   `json:"waits_for_room,omitempty"`
	URL          string `json:"url,omitempty"`
}

type snapApp struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Recipe  string `json:"recipe"`
	Version string `json:"version,omitempty"`
	State   string `json:"state"`
	URL     string `json:"url,omitempty"`
	// Open: public, but only at an address made from the server's IP, so
	// the overview links to it through the console.
	Open bool      `json:"open,omitempty"`
	At   time.Time `json:"at,omitzero"`
	// Health is whether its address answers, when the gateway says
	// (shownStateWith). Reads stored before it have none.
	Health *gateway.AppHealth `json:"health,omitempty"`
	// SetupStopped: a template install whose setup stopped
	// (gateway.App.SetupStopped) needs the customer's input.
	SetupStopped bool `json:"setup_stopped,omitempty"`
}

// shown is the app's state as a customer sees it, health included.
func (a snapApp) shown() string {
	if a.SetupStopped {
		return shownNeedsInput
	}
	return shownStateWith(a.State, a.Health)
}

type snapCall struct {
	At     time.Time `json:"at"`
	Key    string    `json:"key"`
	Tool   string    `json:"tool"`
	Status string    `json:"status"`
	// Target is the repository or app the call touched, from known
	// fields only; never the call's other arguments.
	Target string `json:"target,omitempty"`
}

// overviewProblem is why a stack could not be read, in words for the page.
type overviewProblem struct{ msg string }

func (p *overviewProblem) Error() string { return p.msg }

var (
	problemOldGateway = &overviewProblem{"its gateway is older than this console and has no read-only key for the overview yet. Ask a site admin to update Hatchyard for it."}
	problemNoKey      = &overviewProblem{"its stored operator key could not be opened."}
	problemNoAnswer   = &overviewProblem{"it did not answer in time."}
	problemRefused    = &overviewProblem{"its gateway no longer accepts the console's key."}
	problemOdd        = &overviewProblem{"it answered in a way this console does not understand."}
)

func overviewProblemOf(err error) *overviewProblem {
	var p *overviewProblem
	if errors.As(err, &p) {
		return p
	}
	switch client.StatusCode(err) {
	case 0:
		return problemNoAnswer
	case http.StatusUnauthorized, http.StatusForbidden:
		return problemRefused
	}
	return problemOdd
}

// overviewGrants are the grants the overview key needs on a gateway with
// these bundles: observer, and the read scope of each tool it reads.
func overviewGrants(bundles []gateway.Bundle) []string {
	out := []string{gateway.ObserverGrant}
	for _, name := range overviewReads {
		for _, b := range bundles {
			if b.Name == name {
				if _, ok := b.Scopes["read"]; ok {
					out = append(out, name+":read")
				}
			}
		}
	}
	return out
}

// readStack reads one stack with its overview key.
func (s *Server) readStack(ctx context.Context, in *Install) (*stackSnap, error) {
	lock := s.stackLock(in.ID)
	lock.Lock()
	defer lock.Unlock()
	// Stamped once the lock is held, before anything is read: apps and
	// blocks a page or the sweep wrote later than this stay
	// (PutOverviewRead).
	begun := s.now().UnixNano()
	plain, k, rc, err := s.freshReader(ctx, in)
	if err != nil {
		return nil, err
	}
	snap := &stackSnap{AppsAt: begun, BundlesAt: begun}
	if bs, err := rc.ListBundles(ctx); err == nil {
		for _, b := range bs {
			snap.Bundles = append(snap.Bundles, b.Name)
		}
	} else {
		snap.Missing = append(snap.Missing, "platform tool links")
		snap.BundlesAt = 0 // not read: blocks stored before stay
	}
	scans, err := rc.LatestScans(ctx)
	if err != nil {
		return nil, err
	}
	apps, err := rc.ListApps(ctx)
	if err != nil {
		return nil, err
	}
	// The template rows follow what the gateway has, from this same read.
	s.syncTemplateRows(ctx, in, apps)
	calls, err := rc.Calls(ctx, gateway.CallFilter{Limit: 4 * overviewCalls})
	if err != nil {
		return nil, err
	}
	snap.Apps = s.snapAppsOf(apps)
	for _, c := range calls {
		if !aiCall(c) {
			continue
		}
		snap.Calls = append(snap.Calls, snapCall{At: c.At, Key: shorten(c.KeyName), Tool: shorten(c.Tool), Status: shorten(string(c.Status)), Target: callTarget(c.ArgsSummary)})
		if len(snap.Calls) == overviewCalls {
			break
		}
	}
	builds := map[string]*snapBuild{}
	var runs []buildRun
	for _, sc := range scans[:min(len(scans), 100)] {
		b := &snapBuild{Repo: shorten(sc.Repo), Commit: shortCommit(sc.Commit), Scanned: true, Verdict: shorten(sc.Verdict), Sum: sc.Summary,
			By: shorten(sc.KeyName), At: sc.ReceivedAt, Blocking: sc.Blocking}
		builds[sc.Repo] = b
		snap.Scans = append(snap.Scans, snapScan{Repo: b.Repo, Commit: b.Commit, Verdict: b.Verdict, Sum: sc.Summary, Vulns: vulnCounts(sc), At: sc.ReceivedAt})
	}
	// The tools, through MCP with the same key.
	has := func(b string) bool { return slices.Contains(k.Grants, b+":read") }
	if has("gitea") || has("jenkins") || has("argocd") || has("builds") {
		sess, err := s.overviewSession(ctx, in, plain)
		if err != nil {
			snap.Missing = append(snap.Missing, "repositories, builds and deploys")
		} else {
			defer sess.Close()
			if has("gitea") {
				if err := readRepos(ctx, sess, snap); err != nil {
					snap.Missing = append(snap.Missing, "repositories")
				}
			}
			if err := readAnyBuilds(ctx, sess, has, builds, &runs); err != nil {
				snap.Missing = append(snap.Missing, "running builds")
			}
			if has("argocd") {
				if err := readDeploys(ctx, sess, snap); err != nil {
					snap.Missing = append(snap.Missing, "deploys")
				}
			}
		}
	}
	for _, b := range builds {
		b.State = buildState(b)
		snap.Builds = append(snap.Builds, *b)
	}
	sort.Slice(snap.Builds, func(i, j int) bool { return snap.Builds[i].At.After(snap.Builds[j].At) })
	snap.Daily = dailyBuilds(runs, scans, s.now())
	// With no Git hosting to ask, the repositories are the ones with builds.
	if !has("gitea") {
		for _, b := range snap.Builds {
			snap.Repos = append(snap.Repos, snapRepo{Name: b.Repo, Commit: b.Commit, At: b.At})
		}
	}
	return snap, nil
}

// snapAppsOf is what the stored read keeps of the shown apps.
func (s *Server) snapAppsOf(apps []gateway.App) []snapApp {
	var out []snapApp
	for _, a := range shownApps(apps) {
		app := snapApp{Name: shorten(a.Name), Recipe: shorten(s.recipeTitle(a.Recipe)), Version: shorten(a.RecipeVersion), State: shorten(a.State), At: a.UpdatedAt, Health: snapHealth(a.Health), SetupStopped: a.SetupStopped != ""}
		if isInstallID(a.ID) {
			app.ID = a.ID
		}
		if a.State != "needs-setup" {
			app.URL = shownURL(appURLs(a))
			app.Open = app.URL == "" && appOpenable(a)
		}
		out = append(out, app)
	}
	return out
}

// snapHealth is what the stored read keeps of an app's health: its state,
// cause, status and when it was checked; nothing else.
func snapHealth(h *gateway.AppHealth) *gateway.AppHealth {
	if h == nil {
		return nil
	}
	return &gateway.AppHealth{State: shorten(h.State), Cause: shorten(h.Cause), Status: h.Status, CheckedAt: h.CheckedAt}
}

// freshReader is the install's read-only key, made again when the gateway
// no longer takes it or when a tool installed since needs a grant it lacks,
// and a client that reads with it. The caller holds the install's
// stackLock.
func (s *Server) freshReader(ctx context.Context, in *Install) (string, overviewKey, *client.Client, error) {
	plain, k, err := s.overviewReader(ctx, in)
	if err != nil {
		return "", overviewKey{}, nil, err
	}
	rc := s.installGateway(in, plain)
	bundles, err := rc.ListBundles(ctx)
	if code := client.StatusCode(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
		// The key was revoked on the box or on Connect your AI: make another.
		if plain, k, err = s.mintOverviewKey(ctx, in); err != nil {
			return "", overviewKey{}, nil, err
		}
		rc = s.installGateway(in, plain)
		bundles, err = rc.ListBundles(ctx)
	}
	if err != nil {
		return "", overviewKey{}, nil, err
	}
	// A tool installed since the key was made needs a key that can read it.
	for _, g := range overviewGrants(bundles) {
		if !slices.Contains(k.Grants, g) {
			if plain, k, err = s.mintOverviewKey(ctx, in); err != nil {
				return "", overviewKey{}, nil, err
			}
			rc = s.installGateway(in, plain)
			break
		}
	}
	return plain, k, rc, nil
}

// aiCall reports whether an audited call was made by an AI key: not the
// operator, the box's agent or the overview itself.
func aiCall(c gateway.Call) bool {
	switch {
	case c.KeyName == "" || c.KeyName == gateway.OperatorGrant || c.KeyName == gateway.AgentKeyName:
		return false
	case strings.HasPrefix(c.KeyName, overviewKeyPrefix):
		return false
	case c.Status == gateway.StatusStarted:
		return false
	}
	return true
}

// buildState sums up a repository's newest build and scan in one word.
func buildState(b *snapBuild) string {
	switch {
	case b.State == "running":
		return "running"
	case b.Blocking:
		return "blocked"
	case b.State == "failed":
		return "failed"
	case b.State == "stopped":
		return "stopped"
	}
	return "passed"
}

func shortCommit(c string) string {
	if len(c) > 8 {
		c = c[:8]
	}
	return shorten(c)
}

// shownURL is the first address that does not carry the server's IP.
// Only https addresses with a plain host name are kept, and only as
// https://<host>: no other scheme, no user, port, path or query.
func shownURL(urls []string) string {
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
			continue
		}
		host := strings.ToLower(u.Hostname())
		if len(host) > 253 || !hostShownRe.MatchString(host) || ipBasedHost(host) {
			continue
		}
		return "https://" + host
	}
	return ""
}

// targetFields are the only arguments of an AI call the overview shows,
// and only as a short plain name.
var targetFields = []string{"owner", "repo", "name", "app", "job"}

var targetValue = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// callTarget is the repository or app an AI call touched, from its
// argument summary's known fields, or "" when there is none to show.
func callTarget(args string) string {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		return ""
	}
	val := func(k string) string {
		v, _ := m[k].(string)
		if !targetValue.MatchString(v) || ipLike.MatchString(v) {
			return ""
		}
		return v
	}
	var t string
	switch owner, repo := val("owner"), val("repo"); {
	case owner != "" && repo != "":
		t = owner + "/" + repo
	case repo != "":
		t = repo
	default:
		for _, k := range targetFields[2:] {
			if t = val(k); t != "" {
				break
			}
		}
	}
	if len(t) > 64 {
		return ""
	}
	return t
}

// overviewSession opens an MCP session to the stack's gateway with the
// overview key, through the same checked (and, for an ordered server,
// pinned) connection as every other gateway call.
func (s *Server) overviewSession(ctx context.Context, in *Install, key string) (*mcp.ClientSession, error) {
	base := s.gatewayHTTP
	if ip, err := netip.ParseAddr(in.PinIP); err == nil {
		base = s.pinnedHTTP(ip)
	}
	hc := *base
	hc.Transport = bearerTransport{key: key, base: withRequestIDHeader(base.Transport)}
	mc := mcp.NewClient(&mcp.Implementation{Name: "hatchyard-console", Version: "0"}, nil)
	return mc.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: mcpURL(in.URL), HTTPClient: &hc, MaxRetries: -1, DisableStandaloneSSE: true}, nil)
}

// callTool calls one tool and decodes its JSON answer into out. A tool
// error is an error; what the tool said is never shown.
func callTool(ctx context.Context, sess *mcp.ClientSession, name string, args map[string]any, out any) error {
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err
	}
	if res.IsError || len(res.Content) == 0 {
		return fmt.Errorf("the tool %s refused", name)
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return fmt.Errorf("the tool %s answered without text", name)
	}
	return json.Unmarshal([]byte(httpBody(text.Text)), out)
}

// httpBody is the API's answer inside a tool's answer. A tool of upstream
// kind http (the ArgoCD and Jenkins reads) answers {"status": <code>,
// "body": <the answer>}; any other answer is returned as it is.
func httpBody(text string) string {
	t := strings.TrimSpace(text)
	var keys map[string]json.RawMessage
	if json.Unmarshal([]byte(t), &keys) == nil && len(keys) == 2 && keys["body"] != nil {
		var status int
		if json.Unmarshal(keys["status"], &status) == nil && status >= 200 && status < 300 {
			return strings.TrimSpace(string(keys["body"]))
		}
	}
	return t
}

// giteaRepo is a repository as Gitea lists it.
type giteaRepo struct {
	Name      string    `json:"name"`
	FullName  string    `json:"full_name"`
	UpdatedAt time.Time `json:"updated_at"`
	Owner     struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// readRepos lists the repositories the platform made, newest first, and
// the newest commit of the first few: those of the templates'
// organisation, and those an AI made under the Git hosting's own account
// (aiCommitter, through gitea.create_current_user_repo): the owners in
// templates.GiteaToolOwners, as the gateway's Gitea tools allow. That account is
// Gitea's site admin, so its search also finds members' own repositories,
// private ones too: only its own are kept, never anyone else's. A Gitea
// that cannot search keeps the organisation's.
func readRepos(ctx context.Context, sess *mcp.ClientSession, snap *stackSnap) error {
	var repos []giteaRepo
	if err := callTool(ctx, sess, "gitea.org_list_repos", map[string]any{"org": templates.DefaultOrg, "limit": overviewRepos}, &repos); err != nil {
		return err
	}
	var found struct {
		Data []giteaRepo `json:"data"`
	}
	if callTool(ctx, sess, "gitea.repo_search", map[string]any{"sort": "updated", "order": "desc", "limit": overviewRepos}, &found) == nil {
		for _, r := range found.Data {
			if !templates.IsGiteaToolOwner(r.Owner.Login) {
				continue
			}
			if !slices.ContainsFunc(repos, func(o giteaRepo) bool { return o.FullName == r.FullName }) {
				repos = append(repos, r)
			}
		}
	}
	sort.SliceStable(repos, func(i, j int) bool { return repos[i].UpdatedAt.After(repos[j].UpdatedAt) })
	for i, r := range repos {
		row := snapRepo{Name: shorten(r.FullName), At: r.UpdatedAt}
		if i < overviewDetail {
			var commits []struct {
				SHA    string `json:"sha"`
				Commit struct {
					Message string `json:"message"`
					Author  struct {
						Name string    `json:"name"`
						Date time.Time `json:"date"`
					} `json:"author"`
				} `json:"commit"`
				Author *struct {
					Login string `json:"login"`
				} `json:"author"`
			}
			args := map[string]any{"owner": r.Owner.Login, "repo": r.Name, "limit": 1, "stat": false, "verification": false, "files": false}
			if callTool(ctx, sess, "gitea.repo_get_all_commits", args, &commits) == nil && len(commits) > 0 {
				c := commits[0]
				row.Commit = shortCommit(c.SHA)
				row.Message = shorten(firstLine(c.Commit.Message))
				row.Author = shorten(c.Commit.Author.Name)
				if c.Author != nil && c.Author.Login != "" {
					row.Author = shorten(c.Author.Login)
				}
				row.AI = row.Author == aiCommitter || c.Commit.Author.Name == aiCommitter
				if !c.Commit.Author.Date.IsZero() {
					row.At = c.Commit.Author.Date
				}
			}
		}
		snap.Repos = append(snap.Repos, row)
	}
	return nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(s)
}

// dailyBuilds counts the finished builds of the last buildDays days by day
// and repository. A run whose commit a scan blocked (or could not check)
// counts as failed; a scan with no run read for its commit counts on its
// own, so a stack without Jenkins reads still has a chart.
func dailyBuilds(runs []buildRun, scans []gateway.Scan, now time.Time) []snapDay {
	for _, sc := range scans {
		// A scan that did not finish stopped nothing: only a scan that
		// stopped the deploy counts against the build.
		bad := sc.Blocking
		repo, commit, matched := shorten(sc.Repo), shortCommit(sc.Commit), false
		for i := range runs {
			if runs[i].Repo == repo && strings.EqualFold(runs[i].Commit, commit) {
				matched = true
				runs[i].Failed = runs[i].Failed || bad
			}
		}
		// A scan with no run counts as a build only when it finished.
		if !matched && (bad || sc.Verdict != "error") {
			runs = append(runs, buildRun{Repo: repo, Commit: commit, At: sc.ReceivedAt, Failed: bad})
		}
	}
	y, m, d := now.UTC().Date()
	from := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(buildDays - 1))
	counts := map[[2]string]*snapDay{}
	var out []snapDay
	for _, r := range runs {
		if r.At.Before(from) || r.At.After(now) {
			continue
		}
		k := [2]string{r.At.UTC().Format("2006-01-02"), r.Repo}
		c := counts[k]
		if c == nil {
			c = &snapDay{Day: k[0], Repo: k[1]}
			counts[k] = c
		}
		if r.Failed {
			c.Failed++
		} else {
			c.Passed++
		}
	}
	for _, c := range counts {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Day != out[j].Day {
			return out[i].Day < out[j].Day
		}
		return out[i].Repo < out[j].Repo
	})
	return out
}

// readAnyBuilds reads the recent builds from the gateway's build queue
// (builds.list). Jenkins is read instead only where it is installed and
// the queue cannot be read or has no builds: a gateway without the queue,
// or a server whose repositories still build in Jenkins. With neither,
// nothing is read and that is no error.
func readAnyBuilds(ctx context.Context, sess *mcp.ClientSession, has func(string) bool, builds map[string]*snapBuild, runs *[]buildRun) error {
	if has("builds") {
		n, err := readQueueBuilds(ctx, sess, builds, runs)
		if !has("jenkins") || (err == nil && n > 0) {
			return err
		}
	}
	if has("jenkins") {
		return readBuilds(ctx, sess, builds, runs)
	}
	return nil
}

// queueRepoRe is a repository name the build queue reports: org/name.
var queueRepoRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// readQueueBuilds reads the build queue's recent builds, newest first, and
// says how many it read. The newest build of a repository says whether it
// is running, passed or failed; every finished build is added to runs for
// the build chart, a cancelled one counting as neither.
func readQueueBuilds(ctx context.Context, sess *mcp.ClientSession, builds map[string]*snapBuild, runs *[]buildRun) (int, error) {
	var list struct {
		Builds []struct {
			Repo       string    `json:"repo"`
			Commit     string    `json:"commit"`
			State      string    `json:"state"`
			CreatedAt  time.Time `json:"created_at"`
			FinishedAt time.Time `json:"finished_at"`
		} `json:"builds"`
	}
	if err := callTool(ctx, sess, "builds.list", map[string]any{"limit": 100}, &list); err != nil {
		return 0, err
	}
	seen := map[string]bool{}
	for _, run := range list.Builds { // newest first
		if !queueRepoRe.MatchString(run.Repo) {
			continue
		}
		at := run.FinishedAt
		if at.IsZero() {
			at = run.CreatedAt
		}
		at = at.UTC()
		commit := shortCommit(run.Commit)
		state := "running"
		switch run.State {
		case "succeeded":
			state = "passed"
		case "failed":
			state = "failed"
		case "cancelled":
			state = "stopped"
		}
		if state == "passed" || state == "failed" {
			*runs = append(*runs, buildRun{Repo: shorten(run.Repo), Commit: commit, At: at, Failed: state == "failed"})
		}
		if seen[run.Repo] {
			continue
		}
		seen[run.Repo] = true
		b := builds[run.Repo]
		switch {
		case b == nil:
			builds[run.Repo] = &snapBuild{Repo: shorten(run.Repo), Commit: commit, At: at, State: state}
		case strings.EqualFold(b.Commit, commit):
			// The build of the scanned commit.
			b.State = state
		case at.After(b.At):
			// A newer commit than the last scan: its build is the latest,
			// and the old scan's counts are not about it.
			*b = snapBuild{Repo: b.Repo, Commit: commit, At: at, State: state}
		}
	}
	return len(list.Builds), nil
}

// readBuilds reads the build job's recent runs. Each run's name is
// "#<n> <org/repo> <commit>"; the newest run of a repository says whether
// it is running, passed or failed. Every finished run is added to runs,
// for the build chart; a stopped run counts as neither.
func readBuilds(ctx context.Context, sess *mcp.ClientSession, builds map[string]*snapBuild, runs *[]buildRun) error {
	var job struct {
		Builds []struct {
			Number      int     `json:"number"`
			Result      *string `json:"result"`
			Timestamp   int64   `json:"timestamp"`
			DisplayName string  `json:"displayName"`
		} `json:"builds"`
	}
	if err := callTool(ctx, sess, "jenkins.builds_list", map[string]any{"job": "build"}, &job); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, run := range job.Builds { // newest first
		f := strings.Fields(run.DisplayName)
		if len(f) < 3 || !strings.Contains(f[1], "/") {
			continue
		}
		if r := run.Result; r != nil && *r != "ABORTED" && *r != "NOT_BUILT" {
			*runs = append(*runs, buildRun{Repo: shorten(f[1]), Commit: shortCommit(f[2]), At: time.UnixMilli(run.Timestamp).UTC(), Failed: *r != "SUCCESS"})
		}
		if seen[f[1]] {
			continue
		}
		seen[f[1]] = true
		state := "running"
		if run.Result != nil {
			switch *run.Result {
			case "SUCCESS":
				state = "passed"
			case "ABORTED", "NOT_BUILT":
				state = "stopped"
			default:
				state = "failed"
			}
		}
		at := time.UnixMilli(run.Timestamp).UTC()
		commit := shortCommit(f[2])
		b := builds[f[1]]
		switch {
		case b == nil:
			builds[f[1]] = &snapBuild{Repo: shorten(f[1]), Commit: commit, At: at, State: state}
		case strings.EqualFold(b.Commit, commit):
			// The run of the scanned commit.
			b.State = state
		case at.After(b.At):
			// A newer commit than the last scan: its run is the latest
			// build, and the old scan's counts are not about it.
			*b = snapBuild{Repo: b.Repo, Commit: commit, At: at, State: state}
		}
	}
	return nil
}

// readDeploys lists ArgoCD's applications, and for the first few their
// version, address and blue/green Rollout.
func readDeploys(ctx context.Context, sess *mcp.ClientSession, snap *stackSnap) error {
	type appStatus struct {
		Sync struct {
			Status   string `json:"status"`
			Revision string `json:"revision"`
		} `json:"sync"`
		Health struct {
			Status string `json:"status"`
		} `json:"health"`
		Summary struct {
			ExternalURLs []string `json:"externalURLs"`
		} `json:"summary"`
		Resources []struct {
			Kind   string `json:"kind"`
			Health *struct {
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"health"`
		} `json:"resources"`
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status appStatus `json:"status"`
		} `json:"items"`
	}
	if err := callTool(ctx, sess, "argocd.app_list", map[string]any{}, &list); err != nil {
		return err
	}
	for i, it := range list.Items {
		d := snapDeploy{Name: shorten(it.Metadata.Name), Health: shorten(it.Status.Health.Status), Sync: shorten(it.Status.Sync.Status)}
		if i < overviewDetail {
			var one struct {
				Status appStatus `json:"status"`
			}
			if callTool(ctx, sess, "argocd.app_get", map[string]any{"name": it.Metadata.Name}, &one) == nil {
				st := one.Status
				d.Revision = shortCommit(st.Sync.Revision)
				if st.Health.Status != "" {
					d.Health = shorten(st.Health.Status)
				}
				if st.Sync.Status != "" {
					d.Sync = shorten(st.Sync.Status)
				}
				d.URL = shownURL(st.Summary.ExternalURLs)
				for _, r := range st.Resources {
					if r.Kind == "Rollout" && r.Health != nil {
						d.BlueGreen = blueGreen(r.Health.Status)
						d.WaitsForRoom = d.BlueGreen != "new version live" && waitsForRoom(r.Health.Message)
					}
				}
			}
		}
		snap.Deploys = append(snap.Deploys, d)
	}
	return nil
}

// blueGreen says where a blue/green Rollout stands, from its health.
func blueGreen(health string) string {
	switch health {
	case "Healthy":
		return "new version live"
	case "Suspended", "Paused":
		return "waiting to switch"
	case "Progressing":
		return "switching"
	case "Degraded":
		return "switch failed"
	}
	return "unknown"
}

// waitsForRoom says a Rollout's health message tells of a new version
// refused for want of room in the app's limit ("exceeded quota").
func waitsForRoom(message string) bool {
	return strings.Contains(strings.ToLower(message), "exceeded quota")
}
