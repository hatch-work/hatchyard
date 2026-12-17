package gateway

// sites.publish: an AI publishes a change to a site built from its own
// repository (the website template, or any template whose components
// build from one repository) in one call, instead of committing with
// gitea.repo_change_files, then finding the build with builds.list,
// waiting for it with builds.wait and looking at ArgoCD:
//
//  1. the install is found by name, with its repository (the plan the
//     gateway ran, or for an install the console made, the template's
//     repository or the install's own name, whichever ArgoCD deploys into
//     the install's namespace) and its default branch;
//  2. every change is one commit on the default branch, through the same
//     Gitea tools the template runner uses, authored as the caller;
//  3. the build the push's webhook queued for that commit is found, or
//     started through the builds tools when none shows within a few
//     seconds;
//  4. the build, then ArgoCD's application, is waited for, up to about
//     four minutes: the application must run the commit, Healthy and
//     Synced.
//
// The answer says whether it is done; when it is not, it carries the ids
// builds.wait and apps.get follow up with. A failed build answers with the
// end of its log, scrubbed as builds.log's is.
//
// The tool is in its own bundle, sites, under the scope publish. It also
// needs the grants it stands for: gitea:write and builds:build, so a key
// that may not change code or start builds by hand cannot do either
// through it. A contributor never gets it (console/mcp_scope.go). Files
// under deploy/ are checked as ArgoCD's project checks them: an Ingress,
// or any kind the install may not deploy, is refused before anything is
// committed. Hatchyard owns the public addresses. A pod in them must meet
// pod security restricted, which the install's namespace enforces.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// SitesPublishTool publishes a change to a site.
const SitesPublishTool = "sites.publish"

// The limits of one publish. The MCP request body is at most
// MaxRequestBody (1 MiB); a binary file comes base64-encoded, a third
// larger, so the files together are kept well under it.
const (
	maxSiteChanges = 100
	maxSiteBytes   = 512 << 10
	maxSitePath    = 200
	maxSiteMessage = 1000
	// siteLogTail caps the log a failed build answers with, in characters.
	siteLogTail = 8000
)

// siteGrants are the grants sites.publish stands for, which its caller
// must hold as well as sites:publish.
var siteGrants = []string{"gitea:write", "builds:build"}

// siteTiming is how sites.publish waits; zero fields are the defaults.
type siteTiming struct {
	// find is how long the webhook's build has to show before one is
	// started by hand.
	find time.Duration
	// poll is how often builds and ArgoCD are read again.
	poll time.Duration
	// wait is the longest one publish waits, from the commit.
	wait time.Duration
}

func (g *Gateway) siteTimes() siteTiming {
	t := g.sitesTiming
	if t.find <= 0 {
		t.find = 5 * time.Second
	}
	if t.poll <= 0 {
		t.poll = 2 * time.Second
	}
	if t.wait <= 0 {
		t.wait = 240 * time.Second
	}
	return t
}

// SitesBundle is the built-in bundle with sites.publish and sites.upload
// (scope publish).
func SitesBundle(g *Gateway) Bundle {
	return Bundle{
		Name:   "sites",
		Tools:  append([]Tool{sitesPublishTool(g), sitesUploadTool(g)}, uploadSessionTools(g)...),
		Scopes: map[string][]string{"publish": append([]string{SitesPublishTool, SitesUploadTool}, UploadSessionTools...)},
	}
}

func sitesPublishTool(g *Gateway) Tool {
	return Tool{
		Name: SitesPublishTool,
		Description: "Publish a change to a website (an install of the website template, or another template built from one repository) in one call: " +
			"the files are committed to its repository's main branch as one commit, built and scanned; it goes live through its change, and the answer says where that change stands (change, state, goes_live_at) and, once live, when the new version runs. " + model.ChangeWaitsNote + " " +
			"It waits up to about four minutes; if it is not done by then, the answer has done false and the build's id: follow it with builds.wait and apps.get. " +
			"A failed build answers with the end of its log, and the site keeps running the previous version. " +
			"name is the install's name: find it with apps.list or hatchyard.where, do not guess it. " +
			"files maps a path in the repository (such as index.html) to its new content: text as a string, or {\"base64\": \"...\"} for an image or other binary file. " +
			"delete lists paths to remove. Paths are relative, with no .. and nothing under .git. " +
			"Hatchyard owns the site's public addresses: an Ingress in deploy/ is refused; add a domain on the Domains page of the console. A pod in deploy/ must meet Kubernetes' restricted pod security (non-root, no privilege escalation, every capability dropped, seccomp RuntimeDefault), or it is refused with the setting it lacks. " +
			"At most 100 files and 512 KiB in one call. It needs gitea:write and builds:build as well.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"name":{"type":"string","description":"The install's name, from apps.list or hatchyard.where, such as acme"},` +
			`"files":{"type":"object","description":"Path to new content: a string for text, or {\"base64\": \"...\"} for a binary file","additionalProperties":{"oneOf":[{"type":"string"},{"type":"object","properties":{"base64":{"type":"string"}},"required":["base64"],"additionalProperties":false}]}},` +
			`"delete":{"type":"array","items":{"type":"string"},"description":"Paths to remove from the repository"},` +
			`"message":{"type":"string","description":"The commit message; a plain one is written when left out"}` +
			`},"required":["name"],"additionalProperties":false}`),
		MaxWait: 300 * time.Second,
		Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
			var in struct {
				Name    string                     `json:"name"`
				Files   map[string]json.RawMessage `json:"files"`
				Delete  []string                   `json:"delete"`
				Message string                     `json:"message"`
			}
			if err := strictJSON(args, &in); err != nil {
				return nil, errors.New("the arguments must be name, files (path to text, or to {\"base64\": ...}), delete (a list of paths) and message")
			}
			changes, err := siteChanges(in.Files, in.Delete)
			if err != nil {
				return nil, err
			}
			msg, err := siteMessage(in.Message, changes)
			if err != nil {
				return nil, err
			}
			return g.sitesPublish(ctxOf(ctx), in.Name, changes, msg)
		},
	}
}

// siteChange is one file to write, or to delete.
type siteChange struct {
	path   string
	data   []byte
	delete bool
}

// siteChanges checks the files and deletes and returns them by path.
func siteChanges(files map[string]json.RawMessage, del []string) ([]siteChange, error) {
	if len(files)+len(del) == 0 {
		return nil, errors.New("give at least one file in files, or a path in delete")
	}
	if len(files)+len(del) > maxSiteChanges {
		return nil, fmt.Errorf("at most %d files in one call; publish the rest in another", maxSiteChanges)
	}
	var out []siteChange
	total := 0
	for p, raw := range files {
		if err := checkSitePath(p); err != nil {
			return nil, err
		}
		data, err := siteContent(p, raw)
		if err != nil {
			return nil, err
		}
		if total += len(data); total > maxSiteBytes {
			return nil, fmt.Errorf("the files come to more than %d KiB, more than one call takes; publish them in smaller groups", maxSiteBytes>>10)
		}
		if err := checkDeployFile(p, data); err != nil {
			return nil, err
		}
		out = append(out, siteChange{path: p, data: data})
	}
	seen := map[string]bool{}
	for _, p := range del {
		if err := checkSitePath(p); err != nil {
			return nil, err
		}
		if _, ok := files[p]; ok {
			return nil, fmt.Errorf("%s is both in files and in delete; give it once", p)
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, siteChange{path: p, delete: true})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, nil
}

// siteContent is one file's content: a JSON string is its text, an object
// {"base64": ...} its bytes.
func siteContent(p string, raw json.RawMessage) ([]byte, error) {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) > 0 && raw[0] == '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("the content of %s is not a valid string", p)
		}
		return []byte(s), nil
	case len(raw) > 0 && raw[0] == '{':
		var b struct {
			Base64 *string `json:"base64"`
		}
		if err := strictJSON(raw, &b); err != nil || b.Base64 == nil {
			return nil, fmt.Errorf("the content of %s must be text, or {\"base64\": \"...\"} and nothing else", p)
		}
		data, err := base64.StdEncoding.DecodeString(*b.Base64)
		if err != nil {
			return nil, fmt.Errorf("the base64 content of %s is not valid base64", p)
		}
		return data, nil
	}
	return nil, fmt.Errorf("the content of %s must be text, or {\"base64\": \"...\"}", p)
}

// checkSitePath refuses a path that is not a clean relative path in the
// repository, or is under .git.
func checkSitePath(p string) error {
	switch {
	case p == "":
		return errors.New("a file path is empty")
	case len(p) > maxSitePath:
		return fmt.Errorf("the path %.40q… is longer than %d characters", p, maxSitePath)
	case !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' }):
		return fmt.Errorf("the path %q holds characters a path may not (a control character or \\); use / between folders", p)
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("the path %q must be relative to the repository, without a leading /", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return fmt.Errorf("the path %q may not hold ..", p)
		}
		if strings.EqualFold(seg, ".git") {
			return fmt.Errorf("the path %q is under .git, which is Git's own and cannot be changed", p)
		}
	}
	if path.Clean(p) != p || p == "." {
		return fmt.Errorf("the path %q is not a clean path: no empty parts, no . parts and no / at the end", p)
	}
	return nil
}

// siteMessage is the commit message: the caller's, or one naming the
// files.
func siteMessage(msg string, changes []siteChange) (string, error) {
	msg = strings.TrimSpace(msg)
	if msg != "" {
		if utf8.RuneCountInString(msg) > maxSiteMessage || strings.ContainsRune(msg, 0) {
			return "", fmt.Errorf("the message is at most %d characters of text", maxSiteMessage)
		}
		return msg, nil
	}
	var names []string
	for _, c := range changes {
		if len(names) == 3 {
			names = append(names, fmt.Sprintf("and %d more", len(changes)-3))
			break
		}
		names = append(names, c.path)
	}
	return "Update the site: " + strings.Join(names, ", "), nil
}

// siteTarget is where an install's code lives and what deploys it.
type siteTarget struct {
	org, repo string
	// apps are the install's ArgoCD applications.
	apps []string
}

func (t siteTarget) full() string { return t.org + "/" + t.repo }

// siteBuild is one build of the commit, as the answer shows it.
type siteBuild struct {
	ID        int64  `json:"id"`
	State     string `json:"state"`
	Component string `json:"component,omitempty"`
	Message   string `json:"message,omitempty"`
	LogTail   string `json:"log_tail,omitempty"`
}

func (b siteBuild) final() bool {
	return b.State == "succeeded" || b.State == "failed" || b.State == "cancelled"
}

// siteDeploy is how far ArgoCD has got with the commit.
type siteDeploy struct {
	// State is waiting (the build has not finished), deploying, running,
	// unhealthy (ArgoCD reports it not healthy yet) or unknown (ArgoCD
	// could not be read).
	State        string   `json:"state"`
	Applications []string `json:"applications,omitempty"`
	// LiveCommit is the commit an application runs instead, when it is
	// not the published one.
	LiveCommit string `json:"live_commit,omitempty"`
}

// siteAnswer is sites.publish's answer.
type siteAnswer struct {
	App     string      `json:"app"`
	Repo    string      `json:"repo"`
	Branch  string      `json:"branch"`
	Commit  string      `json:"commit"`
	Build   *siteBuild  `json:"build"`
	Builds  []siteBuild `json:"builds,omitempty"`
	Deploy  siteDeploy  `json:"deploy"`
	URLs    []string    `json:"urls"`
	Done    bool        `json:"done"`
	Message string      `json:"message"`
	// Change is the change that puts the commit live, State where it
	// stands and GoesLiveAt when it goes live, once approved.
	Change     int64             `json:"change,omitempty"`
	State      model.ChangeState `json:"state,omitempty"`
	StateWords string            `json:"state_words,omitempty"`
	GoesLiveAt time.Time         `json:"goes_live_at,omitzero"`
	// Warnings are what the change may break but was not refused for,
	// such as a deploy file that no longer loads the site's settings
	// (env_wire.go).
	Warnings []string `json:"warnings,omitempty"`
}

// holdsGrants reports whether key holds every one of grants.
func holdsGrants(key Key, grants ...string) bool {
	for _, gr := range grants {
		if !slices.Contains(key.Grants, gr) {
			return false
		}
	}
	return true
}

// sitesPublish commits the changes to the site called name and follows
// the build and the deploy.
func (g *Gateway) sitesPublish(ctx context.Context, name string, changes []siteChange, msg string) (json.RawMessage, error) {
	key, _ := keyFrom(ctx)
	if !holdsGrants(key, siteGrants...) {
		return nil, refuse(http.StatusForbidden, "sites.publish changes code and starts builds, so this key needs %s as well as sites:publish. A team admin gives them, or use a developer's key", strings.Join(siteGrants, " and "))
	}
	a, err := g.siteApp(ctx, name)
	if err != nil {
		return nil, err
	}
	keyName := key.Name
	s, err := g.siteOf(ctx, keyName, a, publishTools)
	if err != nil {
		return nil, err
	}
	tg, branch := s.target, s.branch
	unlock, err := g.repoLock(ctx, tg.org, tg.repo)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ops, err := g.siteOps(ctx, keyName, tg, branch, changes)
	if err != nil {
		return nil, err
	}
	who := commitAuthor(key.Name)
	out, err := g.runTool(ctx, keyName, "gitea.repo_change_files", map[string]any{"owner": tg.org, "repo": tg.repo,
		"body": map[string]any{"files": ops, "branch": branch, "message": msg, "author": who, "committer": who}})
	if err != nil {
		return nil, fmt.Errorf("Gitea did not take the change, so nothing was published: %s Read the files again and call sites.publish again", sentenceOf(err))
	}
	sha := commitOf(out, "sha")
	if sha == "" {
		return nil, errors.New("Gitea took the change but did not say which commit it made; look at the repository's branch with gitea.repo_get_branch")
	}
	start := time.Now()
	g.audit(ctx, keyName, SitesPublishTool, fmt.Sprintf(`{"app":%q,"name":%q,"repo":%q,"commit":%q,"files":%d}`, a.ID, a.Name, tg.full(), sha, len(changes)), StatusOK, "")
	ans := siteAnswer{App: a.Name, Repo: tg.full(), Branch: branch, Commit: sha, URLs: a.URLs(),
		Deploy: siteDeploy{State: "waiting", Applications: tg.apps}, Warnings: g.envDeployWarnings(a, s.tmpl, changes)}
	if ans.URLs == nil {
		ans.URLs = []string{}
	}
	// The commit goes live through its change, opened as the caller (or
	// taken over from the push that opened it first).
	ch, err := g.OpenCodeChange(ctx, CodePush{Repo: tg.full(), Commit: sha, Ref: "refs/heads/" + branch})
	if err != nil {
		ans.Message = fmt.Sprintf("Committed %s, but its change could not be opened: %s Ask for it with changes.request (kind code, commit %s).", sha[:8], sentenceOf(err), sha)
		return json.Marshal(ans)
	}
	ans.setChange(ch)
	g.followPublish(ctx, keyName, tg, branch, start, &ans)
	for _, w := range ans.Warnings {
		ans.Message += " " + w
	}
	return json.Marshal(ans)
}

// siteApp is the app called name, or the app whose id name is, as a site
// is found by.
func (g *Gateway) siteApp(ctx context.Context, name string) (App, error) {
	if appIDRe.MatchString(name) {
		a, err := g.GetApp(ctx, name)
		if isNotFound(err) {
			return App{}, refuse(http.StatusNotFound, "there is no app with the id %s", name)
		}
		return a, appReadError(err)
	}
	if err := CheckAppName(name); err != nil {
		return App{}, refuse(http.StatusBadRequest, "there is no site called %q: find the name with apps.list or hatchyard.where", name)
	}
	a, err := g.AppByName(ctx, name)
	if isNotFound(err) {
		return App{}, refuse(http.StatusNotFound, "there is no app called %s: find the name with apps.list or hatchyard.where", name)
	}
	return a, appReadError(err)
}

// appReadError is the refusal of a failed read of the apps, or nil.
func appReadError(err error) error {
	if err == nil {
		return nil
	}
	return asServerError("the apps could not be read", err)
}

// site is where a site's code lives: its template, its repository and
// ArgoCD applications, and the branch it is built from.
type site struct {
	tmpl   *templates.Template
	target siteTarget
	branch string
}

// siteOf finds the site app is, refusing one the server cannot change
// with the tools need: a server on hold, a tool missing, a ready-made
// app, a removed one.
func (g *Gateway) siteOf(ctx context.Context, keyName string, a App, need []string) (site, error) {
	if err := g.refuseHeld(); err != nil {
		return site{}, err
	}
	for _, tool := range need {
		if _, ok := g.Tool(tool); !ok {
			bundle, _, _ := strings.Cut(tool, ".")
			return site{}, refuse(http.StatusConflict, "this server cannot change a site: its %s tools are not here (%s is missing)", bundle, tool)
		}
	}
	if a.Template == "" {
		return site{}, refuse(http.StatusConflict, "%s is a ready-made app, not a site built from its own code, so there is nothing to change. Sites are installs of templates such as website", a.Name)
	}
	if a.State == "removed" || a.State == "removing" {
		return site{}, refuse(http.StatusConflict, "%s is removed", a.Name)
	}
	// A commit while the install still makes the repository, or before
	// its first build, would race the install's own steps.
	run, err := g.loadRun(a.ID)
	if err != nil {
		return site{}, asServerError("the setup of "+a.Name+" could not be read", err)
	}
	if run != nil && run.Action == runInstall && run.State == runFailed {
		why := strings.TrimSuffix(cmp.Or(run.Detail, "no reason was recorded"), ".")
		if run.Next != "" {
			return site{}, refuse(http.StatusConflict, "the site's setup stopped: %s. %s", why, run.Next)
		}
		return site{}, refuse(http.StatusConflict, "the site's setup stopped: %s; retry it with templates.install using the same name, or remove it with apps.remove", why)
	}
	if run != nil && run.Action == runInstall && run.State != runDone {
		return site{}, refuse(http.StatusConflict, "the site is still being set up; try again when apps.get shows it running")
	}
	t, err := g.template(a.Template)
	if err != nil {
		return site{}, err
	}
	tg, err := g.siteTarget(ctx, keyName, a, t)
	if err != nil {
		return site{}, err
	}
	// Every publish, upload and setting change of a site goes through
	// here: only the organisation's repositories are built and put online.
	if err := templates.CheckBuildRepo(tg.full()); err != nil {
		return site{}, refuse(http.StatusForbidden, "%s", err.Error())
	}
	repo, err := g.runTool(ctx, keyName, "gitea.repo_get", map[string]any{"owner": tg.org, "repo": tg.repo})
	if err != nil {
		return site{}, refuse(http.StatusBadGateway, "the repository %s could not be read from Gitea: %s", tg.full(), strings.TrimSuffix(sentenceOf(err), "."))
	}
	branch, _ := repo["default_branch"].(string)
	if branch == "" {
		branch = templates.SiteBranch
	}
	return site{tmpl: t, target: tg, branch: branch}, nil
}

// commitAuthor is a commit's author called name: the caller's key, the
// member a signed-in AI acts for, or a console member. The address is
// never a real one.
func commitAuthor(name string) map[string]any {
	local := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(name))
	if len(local) > maxCommitAuthor {
		local = local[:maxCommitAuthor]
	}
	if local == "" {
		local = commitAuthorDefault
	}
	return map[string]any{"name": name, "email": local + commitAuthorDomain}
}

// siteOps are the Gitea file operations of the changes: an update or a
// delete carries the file's current sha, read from branch; a file that is
// not there is created.
func (g *Gateway) siteOps(ctx context.Context, keyName string, tg siteTarget, branch string, changes []siteChange) ([]map[string]any, error) {
	var ops []map[string]any
	for _, c := range changes {
		cur, err := g.runTool(ctx, keyName, "gitea.repo_get_contents", map[string]any{"owner": tg.org, "repo": tg.repo, "filepath": c.path, "ref": branch})
		switch {
		case isNotThere(err) && c.delete:
			return nil, refuse(http.StatusNotFound, "%s is not in %s, so it cannot be deleted; nothing was committed", c.path, tg.full())
		case isNotThere(err):
			ops = append(ops, map[string]any{"operation": "create", "path": c.path, "content": base64.StdEncoding.EncodeToString(c.data)})
			continue
		case err != nil:
			return nil, fmt.Errorf("%s could not be read from %s, so nothing was committed: %s", c.path, tg.full(), sentenceOf(err))
		}
		if typ, _ := cur["type"].(string); typ != "" && typ != "file" {
			return nil, refuse(http.StatusConflict, "%s is a %s in %s, not a file; nothing was committed", c.path, typ, tg.full())
		}
		sha, _ := cur["sha"].(string)
		if sha == "" {
			return nil, fmt.Errorf("Gitea gave no version of %s, so it cannot be changed safely; nothing was committed", c.path)
		}
		op := map[string]any{"operation": "update", "path": c.path, "sha": sha, "content": base64.StdEncoding.EncodeToString(c.data)}
		if c.delete {
			op = map[string]any{"operation": "delete", "path": c.path, "sha": sha}
		}
		ops = append(ops, op)
	}
	return ops, nil
}

// siteTarget finds the install's repository and ArgoCD applications: from
// the plan the gateway ran it with, or, for an install the console made,
// the repository its template names or else the install's own name (the
// plan's fallback, templates.Plan), whichever has an ArgoCD application
// that deploys into the install's namespace.
func (g *Gateway) siteTarget(ctx context.Context, keyName string, a App, t *templates.Template) (siteTarget, error) {
	if run, err := g.loadRun(a.ID); err == nil && run != nil && run.Plan != nil {
		var tg siteTarget
		for _, st := range run.Plan.Steps {
			switch {
			case st.Kind == templates.StepRepo && st.Repo != nil:
				tg.org, tg.repo = st.Repo.Org, st.Repo.Name
			case st.Kind == templates.StepDeploy && st.Deploy != nil:
				tg.apps = append(tg.apps, st.Deploy.App)
			}
		}
		if tg.repo != "" {
			return tg, nil
		}
	}
	var built []templates.Component
	for _, c := range t.Components {
		if c.Built() {
			built = append(built, c)
		}
	}
	if t.Source == nil || len(built) == 0 {
		return siteTarget{}, refuse(http.StatusConflict, "%s is built from no repository of its own, so there is nothing to publish to", a.Name)
	}
	if _, ok := g.Tool("argocd.app_get"); !ok {
		return siteTarget{}, refuse(http.StatusConflict, "ArgoCD is not on this server, so where %s is built from cannot be found", a.Name)
	}
	var names []string
	if t.Source.RepoName != "" {
		names = append(names, t.Source.RepoName)
	}
	if !slices.Contains(names, a.Name) {
		names = append(names, a.Name)
	}
	for _, repo := range names {
		tg := siteTarget{org: templates.DefaultOrg, repo: repo}
		for _, c := range built {
			comp := ""
			if len(built) > 1 {
				comp = c.Name
			}
			app, err := templates.PipelineApp(tg.org, repo, comp)
			if err != nil {
				return siteTarget{}, err
			}
			tg.apps = append(tg.apps, app)
		}
		cur, err := g.runTool(ctx, keyName, "argocd.app_get", map[string]any{"name": tg.apps[0]})
		if isNotThere(err) {
			continue
		}
		if err != nil {
			return siteTarget{}, fmt.Errorf("ArgoCD could not be read, so where %s is built from cannot be found: %s", a.Name, sentenceOf(err))
		}
		meta, _ := cur["metadata"].(map[string]any)
		notes, _ := meta["annotations"].(map[string]any)
		spec, _ := cur["spec"].(map[string]any)
		dest, _ := spec["destination"].(map[string]any)
		ns, _ := dest["namespace"].(string)
		src, _ := notes[templates.SourceRepoAnnotation].(string)
		if a.Namespace != "" && ns == a.Namespace && strings.EqualFold(src, tg.full()) {
			return tg, nil
		}
	}
	return siteTarget{}, refuse(http.StatusConflict, "the repository %s is built from could not be found: none of %s/%s is deployed into it by ArgoCD. Look with argocd.app_list and use the Gitea and builds tools", a.Name, templates.DefaultOrg, strings.Join(names, " or "))
}

// siteSleep waits d, or until ctx ends; it reports whether ctx is still live.
func siteSleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func numOf(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

// buildsOfCommit are the builds of sha in builds.list's answer: the build
// queue's and Jenkins'.
func buildsOfCommit(out map[string]any, sha string) []siteBuild {
	var found []siteBuild
	for _, field := range []string{"builds", "jenkins_builds"} {
		list, _ := out[field].([]any)
		for _, x := range list {
			m, _ := x.(map[string]any)
			if c, _ := m["commit"].(string); c != sha {
				continue
			}
			b := siteBuild{ID: numOf(m["id"]), State: strOf(m, "state"), Component: strOf(m, "component"), Message: strOf(m, "message")}
			if b.ID != 0 && !slices.ContainsFunc(found, func(f siteBuild) bool { return f.ID == b.ID }) {
				found = append(found, b)
			}
		}
	}
	return found
}

func strOf(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// followPublish finds the commit's build (starting one when the webhook
// queued none), waits for it, then for ArgoCD, until the publish's
// deadline, and fills in ans.
func (g *Gateway) followPublish(ctx context.Context, keyName string, tg siteTarget, branch string, start time.Time, ans *siteAnswer) {
	tm := g.siteTimes()
	deadline := start.Add(tm.wait)
	sha := ans.Commit
	short := sha[:8]
	jenkins := g.HasBundle("jenkins")
	minutes := fmt.Sprintf("%d minutes", int(tm.wait.Round(time.Minute).Minutes()))
	if tm.wait < time.Minute {
		minutes = fmt.Sprintf("%d seconds", int(tm.wait.Seconds()))
	}

	// 1. The build of the commit.
	var builds []siteBuild
	started := false
	for len(builds) == 0 {
		if out, err := g.runTool(ctx, keyName, "builds.list", map[string]any{"repo": tg.full(), "limit": 20}); err == nil {
			builds = buildsOfCommit(out, sha)
		}
		if len(builds) > 0 {
			break
		}
		if !jenkins && !started && time.Since(start) >= tm.find {
			started = true
			out, err := g.runTool(ctx, keyName, "builds.start", map[string]any{"repo": tg.full(), "commit": sha, "ref": "refs/heads/" + branch})
			if err != nil {
				ans.Message = fmt.Sprintf("Committed %s, but no build of it started and one could not be started by hand: %s Start it with builds.start (repo %s, commit %s).", short, sentenceOf(err), tg.full(), sha)
				return
			}
			if id := numOf(out["id"]); id > 0 {
				builds = []siteBuild{{ID: id, State: "queued"}}
				break
			}
		}
		if time.Now().After(deadline) || !siteSleep(ctx, tm.poll) {
			ans.Message = fmt.Sprintf("Committed %s, but no build of it started within %s. Look for it with builds.list (repo %s), then follow it with builds.wait and apps.get.", short, minutes, tg.full())
			return
		}
	}
	// 2. Wait for every build of the commit.
	for i := 0; i < len(builds); i++ {
		for !builds[i].final() {
			if time.Now().After(deadline) || ctx.Err() != nil {
				ans.Build = &builds[i]
				if len(builds) > 1 {
					ans.Builds = builds
				}
				ans.Message = fmt.Sprintf("Committed %s; its build %d is still %s after %s. Follow it with builds.wait (id %d), then apps.get.", short, builds[i].ID, builds[i].State, minutes, builds[i].ID)
				return
			}
			g.waitSiteBuild(ctx, keyName, &builds, i, deadline)
			if !builds[i].final() {
				siteSleep(ctx, tm.poll)
			}
		}
	}
	first := builds[0]
	ans.Build = &first
	if len(builds) > 1 {
		ans.Builds = builds
	}
	for i := range builds {
		if builds[i].State != "succeeded" {
			b := &builds[i]
			ans.Build = b
			if out, err := g.runTool(ctx, keyName, "builds.get", map[string]any{"id": b.ID}); err == nil {
				if tail := strOf(out, "log_tail"); tail != "" {
					b.LogTail = tail
				}
			}
			b.LogTail = scrubText(b.LogTail, siteLogTail)
			b.Message = scrubText(b.Message, 500)
			why := strings.TrimSuffix(b.Message, ".")
			if why == "" {
				why = "no reason was given"
			}
			ans.Message = fmt.Sprintf("Committed %s, but its build %s (%s). The end of its log is in build.log_tail; read all of it with builds.log (id %d). The site keeps running the version before. Fix the files and call sites.publish again.", short, b.State, why, b.ID)
			return
		}
	}

	// 3. The change: approved and due, it goes live now; else the answer
	// says what it waits for.
	if ans.Change > 0 && !g.followChange(ctx, ans, deadline, short) {
		return
	}
	// 4. ArgoCD runs the commit.
	ans.Deploy.State = "deploying"
	if _, ok := g.Tool("argocd.app_get"); !ok || len(tg.apps) == 0 {
		ans.Deploy.State = "unknown"
		ans.Message = fmt.Sprintf("Committed and built %s. ArgoCD cannot be read here, so whether the new version runs is not known: look with apps.get.", short)
		return
	}
	for {
		state, live := g.siteDeployState(ctx, keyName, tg.apps, sha)
		ans.Deploy.State = state
		ans.Deploy.LiveCommit = live
		if state == "running" {
			ans.Done = true
			where := ""
			if len(ans.URLs) > 0 {
				where = " at " + strings.Join(ans.URLs, ", ")
			}
			ans.Message = fmt.Sprintf("Published: commit %s is built, scanned and running%s.", short, where)
			return
		}
		if time.Now().After(deadline) || !siteSleep(ctx, tm.poll) {
			if live != "" {
				ans.Message = fmt.Sprintf("Committed and built %s, but after %s the site still runs commit %s, not this one. Look with argocd.app_get %s; builds.list shows whether another build deployed over it.", short, minutes, live[:min(8, len(live))], tg.apps[0])
				return
			}
			ans.Message = fmt.Sprintf("Committed and built %s, but ArgoCD did not run it within %s (it is %s). Look with apps.get, or argocd.app_get %s.", short, minutes, state, tg.apps[0])
			return
		}
	}
}

// setChange puts where change ch stands into the answer.
func (ans *siteAnswer) setChange(ch model.Change) {
	a := model.AnswerOf(ch)
	ans.Change, ans.State, ans.StateWords, ans.GoesLiveAt = a.Change, a.State, a.Words, a.GoesLiveAt
}

// followChange waits, until deadline, for the publish's change to leave
// building and, when it is due, to go live. It reports whether the commit
// is live, so ArgoCD is followed next; when not, ans says what the change
// waits for. A change going live has its release running, perhaps on the
// queue's own tick rather than this call: it is waited for until live, so
// the answer gives the state the change ends in. Still going live at the
// deadline, the answer says so and ArgoCD is read all the same.
func (g *Gateway) followChange(ctx context.Context, ans *siteAnswer, deadline time.Time, short string) bool {
	for {
		ch, err := g.store.Change(ans.Change)
		if err != nil {
			ans.Message = fmt.Sprintf("Committed and built %s, but its change #%d could not be read. Look with changes.get.", short, ans.Change)
			return false
		}
		ans.setChange(ch)
		due := ch.State == model.ChangeScheduled && !ch.GoesLiveAt.IsZero() && !ch.GoesLiveAt.After(g.now())
		switch {
		case ch.State == model.ChangeLive:
			return true
		case ch.State == model.ChangeGoingLive:
			// Its release is running: wait for it, up to the deadline.
			if time.Now().After(deadline) {
				return true
			}
		case !ch.State.Open():
			ans.Message = fmt.Sprintf("Committed and built %s, but change #%d won't go live: %s The site keeps running the version before.", short, ch.Number, ch.StateReason)
			return false
		case due:
			// Approved and due: it goes live now, not at the queue's next tick.
			g.goLiveNow(context.WithoutCancel(ctx), ch.Number)
		case ch.State == model.ChangeBuilding:
			// Moving on its own: wait.
		default:
			ans.Deploy.State = "waiting"
			ans.Message = fmt.Sprintf("Committed, built and scanned %s, not live yet. %s The site keeps running the version before until then; follow it with changes.get.", short, model.ChangeHeldNote(ch))
			return false
		}
		if time.Now().After(deadline) || !siteSleep(ctx, changeWaitPoll) {
			ans.Deploy.State = "waiting"
			ans.Message = fmt.Sprintf("Committed %s, not live yet. %s Follow it with changes.get.", short, model.ChangeHeldNote(ch))
			return false
		}
	}
}

// waitSiteBuild waits for builds[i] once: a build of the queue with
// builds.wait, up to the deadline, a Jenkins build (negative id) by
// reading it with builds.get. Other components of the same commit that
// builds.wait names are added to builds.
func (g *Gateway) waitSiteBuild(ctx context.Context, keyName string, builds *[]siteBuild, i int, deadline time.Time) {
	b := &(*builds)[i]
	if b.ID < 0 {
		out, err := g.runTool(ctx, keyName, "builds.get", map[string]any{"id": b.ID})
		if err != nil {
			return
		}
		jb, _ := out["jenkins_build"].(map[string]any)
		if s := strOf(jb, "state"); s != "" {
			b.State = s
		}
		if tail := strOf(out, "log_tail"); tail != "" {
			b.LogTail = tail
		}
		return
	}
	secs := max(1, int(time.Until(deadline).Seconds()))
	out, err := g.runTool(ctx, keyName, "builds.wait", map[string]any{"id": b.ID, "timeout_seconds": secs})
	if err != nil {
		return
	}
	if strOf(out, "state") == "finished" {
		b.State = strOf(out, "result")
		b.Message = strOf(out, "message")
		b.LogTail = strOf(out, "log_tail")
		if c := strOf(out, "component"); c != "" {
			b.Component = c
		}
	} else if s := strOf(out, "state"); s != "" {
		b.State = s
	}
	others, _ := out["other_components"].([]any)
	for _, o := range others {
		id := numOf(o)
		if id > 0 && !slices.ContainsFunc(*builds, func(f siteBuild) bool { return f.ID == id }) {
			*builds = append(*builds, siteBuild{ID: id, State: "queued"})
		}
	}
}

// siteDeployState reads the install's ArgoCD applications: running when
// every one runs sha, Healthy and Synced; unhealthy when one is Degraded;
// unknown when one cannot be read; else deploying. live is the commit an
// application runs instead of sha, when it says one.
func (g *Gateway) siteDeployState(ctx context.Context, keyName string, apps []string, sha string) (state, live string) {
	state = "running"
	for _, name := range apps {
		out, err := g.runTool(ctx, keyName, "argocd.app_get", map[string]any{"name": name})
		if err != nil {
			return "unknown", live
		}
		meta, _ := out["metadata"].(map[string]any)
		notes, _ := meta["annotations"].(map[string]any)
		status, _ := out["status"].(map[string]any)
		health, _ := status["health"].(map[string]any)
		syncSt, _ := status["sync"].(map[string]any)
		h, _ := health["status"].(string)
		sy, _ := syncSt["status"].(string)
		deployed, _ := notes[deployedSHAAnnotation].(string)
		if deployed != sha && live == "" && commitPattern.MatchString(deployed) {
			live = deployed
		}
		switch {
		case deployed == sha && h == "Healthy" && sy == "Synced":
		case h == "Degraded":
			state = "unhealthy"
		default:
			if state == "running" {
				state = "deploying"
			}
		}
	}
	return state, live
}
