package gateway

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeBuilds is the build queue's tools as sites.publish calls them.
type fakeBuilds struct {
	mu sync.Mutex
	// gw gets what the build queue tells the change queue: the images
	// of a build that ended, or that it failed.
	gw *Gateway
	f  *fakeForge
	// webhook: a push queues a build of the head at once, as Gitea's
	// webhook does; else builds.start must be called.
	webhook bool
	// result is what builds.wait ends with: succeeded, failed, or
	// running (never ends).
	result string
	// listed is the state builds.list shows the head's build in;
	// running when empty.
	listed string
	// listedMsg is the message builds.list shows the head's build with.
	listedMsg string
	// listedAt is when builds.list says its builds were made; now when
	// zero.
	listedAt time.Time
	// jenkins is what builds.list shows as Jenkins' builds.
	jenkins []any
	started []map[string]any
	waits   int
}

const fakeBuildID = 41

func (b *fakeBuilds) head() string {
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	return b.f.head["yard/site"][0]
}

func (b *fakeBuilds) bundle() Bundle {
	tool := func(name string, do func(args map[string]any) any) Tool {
		return Tool{Name: name, Description: name, InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler: func(_ HandlerContext, raw json.RawMessage) (json.RawMessage, error) {
				var args map[string]any
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, err
				}
				head := b.head()
				b.mu.Lock()
				defer b.mu.Unlock()
				args["_head"] = head
				return json.Marshal(do(args))
			}}
	}
	tools := []Tool{
		tool("builds.list", func(a map[string]any) any {
			var list []any
			at := cmp.Or(b.listedAt, time.Now()).UTC().Format(time.RFC3339Nano)
			if b.webhook || len(b.started) > 0 {
				list = append(list, map[string]any{"id": fakeBuildID, "repo": "yard/site", "commit": a["_head"], "state": cmp.Or(b.listed, "running"), "trigger": "push", "message": b.listedMsg, "created_at": at})
			}
			// A build of another commit is never taken for this one.
			list = append(list, map[string]any{"id": 3, "repo": "yard/site", "commit": strings.Repeat("9", 40), "state": "running", "created_at": at})
			return map[string]any{"builds": list, "jenkins_builds": b.jenkins}
		}),
		tool("builds.start", func(a map[string]any) any {
			b.started = append(b.started, a)
			return map[string]any{"id": fakeBuildID, "state": "queued", "commit": a["commit"]}
		}),
		tool("builds.wait", func(a map[string]any) any {
			b.waits++
			if b.result == "running" {
				return map[string]any{"state": "running", "id": a["id"], "phase": "build"}
			}
			msg := "built and scanned: it goes live when its change does (changes.list)"
			if b.result == "failed" {
				msg = "the build failed (exit 1); read the log with builds.log"
			}
			b.ended(a["_head"].(string))
			return map[string]any{"state": "finished", "id": a["id"], "result": b.result, "message": msg,
				"commit": a["_head"], "log_tail": "step 1\nstep 2"}
		}),
		tool("builds.get", func(a map[string]any) any {
			return map[string]any{"build": map[string]any{"id": a["id"], "state": b.result},
				"log_tail": "COPY index.html\npush with ghp_abcdef0123456789 refused\nerror: index.html: unexpected end"}
		}),
	}
	return Bundle{Name: "builds", Tools: tools, Scopes: map[string][]string{
		"read": {"builds.list", "builds.get"}, "build": {"builds.start", "builds.wait"}}}
}

// ended tells the change queue the build of commit ended, as the real
// build queue does (BuildEnded): its image, or that it failed.
func (b *fakeBuilds) ended(commit string) {
	if b.gw == nil || (b.result != "succeeded" && b.result != "failed") {
		return
	}
	ctx := context.Background()
	if b.result == "failed" {
		_ = b.gw.FailBuild(ctx, "yard/site", commit, "exit 1")
		return
	}
	_ = b.gw.OfferCandidates(ctx, "yard/site", commit, []model.ChangeCandidate{{Image: "registry.example.test/yard/site",
		Digest: "sha256:" + strings.Repeat("d", 64), Scan: model.ChangeScanPassed}})
	go b.gw.goLiveNow(ctx, 0)
}

// fakeImages puts images live in memory, as the build queue's
// ReleaseImage would in ArgoCD.
type fakeImages struct {
	mu       sync.Mutex
	released []model.ReleaseImage
	pinned   []string
	restored []string
	synced   []string
	apps     []BaselineApp
	// moved makes PinRevision answer ErrPinMoved; syncFails makes
	// ReleaseImage set the image but not start the sync.
	moved, syncFails bool
	// reads counts BaselineApps calls.
	reads int
}

func (f *fakeImages) ReleaseImage(_ context.Context, ri model.ReleaseImage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, ri)
	if f.syncFails {
		return ErrSyncPending
	}
	return nil
}

func (f *fakeImages) RestoreRevision(_ context.Context, app, repo, commit, image string, change int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restored = append(f.restored, app+"@"+commit+" -"+image)
	return nil
}

func (f *fakeImages) SyncApp(_ context.Context, app string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.synced = append(f.synced, app)
	return nil
}

func (f *fakeImages) BaselineApps(context.Context) ([]BaselineApp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return append([]BaselineApp(nil), f.apps...), nil
}

func (f *fakeImages) PinRevision(_ context.Context, app, repo, commit string, change int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.moved {
		return ErrPinMoved
	}
	f.pinned = append(f.pinned, app+"@"+commit)
	return nil
}

func (f *fakeImages) releases() []model.ReleaseImage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.ReleaseImage(nil), f.released...)
}

// siteHarness is a website install called acme, made by an AI with
// templates.install, with the sites tools and a fake build queue.
func siteHarness(t *testing.T) (appsHarness, *fakeForge, *fakeBuilds) {
	t.Helper()
	h, f := templateHarness(t)
	ctx := context.Background()
	fb := &fakeBuilds{gw: h.g, f: f, webhook: true, result: "succeeded"}
	for _, b := range []Bundle{fb.bundle(), SitesBundle(h.g)} {
		if err := h.g.RegisterBundle(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	h.g.sitesTiming = siteTiming{find: 30 * time.Millisecond, poll: 5 * time.Millisecond, wait: 3 * time.Second}
	installer := appsSession(t, h, "templates:deploy")
	if text, isErr := callText(t, installer, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, err := h.g.AppByName(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true, "hosts": []string{"www.d.example"}})
	h.ticksUntil(t, a.ID, runDone)
	return h, f, fb
}

func publisher(t *testing.T, h appsHarness) *mcp.ClientSession {
	return appsSession(t, h, "sites:publish", "gitea:write", "builds:build")
}

func publish(t *testing.T, cs *mcp.ClientSession, args map[string]any) (siteAnswer, string, bool) {
	t.Helper()
	text, isErr := callText(t, cs, SitesPublishTool, args)
	var ans siteAnswer
	if !isErr {
		if err := json.Unmarshal([]byte(text), &ans); err != nil {
			t.Fatalf("answer %s: %v", text, err)
		}
	}
	return ans, text, isErr
}

// An AI publishes a change in one call: one commit authored as its key,
// the webhook's build followed, and ArgoCD running the commit.
func TestSitesPublish(t *testing.T) {
	h, f, fb := siteHarness(t)
	ctx := context.Background()
	cs := publisher(t, h)
	png := []byte{0x89, 'P', 'N', 'G', 0, 1, 2}
	ans, text, isErr := publish(t, cs, map[string]any{"name": "acme",
		"files": map[string]any{
			"index.html":      "<h1>Acme Bakery</h1>",
			"img/logo.png":    map[string]any{"base64": base64.StdEncoding.EncodeToString(png)},
			"deploy/web.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\n---\napiVersion: v1\nkind: Service\nmetadata: {name: web}\n",
		},
		"delete": []string{"favicon.svg"}})
	if isErr || !ans.Done {
		t.Fatalf("publish: %s", text)
	}
	f.mu.Lock()
	files, head, body := f.files["yard/site"], f.head["yard/site"], f.lastChange
	f.mu.Unlock()
	if ans.App != "acme" || ans.Repo != "yard/site" || ans.Branch != "main" || ans.Commit != head[0] {
		t.Fatalf("answer: %+v", ans)
	}
	if ans.Build == nil || ans.Build.ID != fakeBuildID || ans.Build.State != "succeeded" || ans.Deploy.State != "running" ||
		strings.Join(ans.Deploy.Applications, ",") != "yard-site" || !strings.Contains(ans.Message, "Published") {
		t.Fatalf("build and deploy: %s", text)
	}
	if len(ans.URLs) == 0 || !strings.HasPrefix(ans.URLs[0], "https://") {
		t.Fatalf("urls: %s", text)
	}
	if string(files["index.html"]) != "<h1>Acme Bakery</h1>" || string(files["img/logo.png"]) != string(png) || files["favicon.svg"] != nil {
		t.Fatalf("repository after the commit: %v", files)
	}
	// One commit, on main, authored as the key, with a plain message.
	ops, _ := body["files"].([]any)
	kinds := map[string]string{}
	for _, x := range ops {
		op := x.(map[string]any)
		kinds[str(op, "path")] = str(op, "operation")
		if str(op, "operation") != "create" && str(op, "sha") == "" {
			t.Errorf("%s without the file's sha", str(op, "path"))
		}
	}
	if kinds["index.html"] != "update" || kinds["img/logo.png"] != "create" || kinds["favicon.svg"] != "delete" || len(kinds) != 4 {
		t.Fatalf("operations: %v", kinds)
	}
	author, _ := body["author"].(map[string]any)
	if str(body, "branch") != "main" || str(author, "name") != "ai-sites-publish-gitea-write-builds-build" ||
		!strings.HasSuffix(str(author, "email"), "@hatchyard.invalid") || !strings.HasPrefix(str(body, "message"), "Update the site: deploy/web.yaml, favicon.svg, img/logo.png") {
		t.Fatalf("commit: %v", body)
	}
	fb.mu.Lock()
	started := len(fb.started)
	fb.mu.Unlock()
	if started != 0 {
		t.Fatal("a build was started by hand although the webhook queued one")
	}
	// Audited as the key's: the publish, and the commit it made.
	for _, tool := range []string{SitesPublishTool, "gitea.repo_change_files"} {
		calls, _ := h.g.Calls(ctx, CallFilter{Tool: tool, Limit: 10})
		found := false
		for _, c := range calls {
			found = found || (c.KeyName == "ai-sites-publish-gitea-write-builds-build" && c.Status == StatusOK)
		}
		if !found {
			t.Fatalf("no audit row of %s: %+v", tool, calls)
		}
	}
}

// When no build shows for the commit, one is started by hand. An install
// the gateway has no plan of (one the console made) is found through
// ArgoCD.
func TestSitesPublishStartsTheBuild(t *testing.T) {
	h, f, fb := siteHarness(t)
	fb.mu.Lock()
	fb.webhook = false
	fb.mu.Unlock()
	a, _ := h.g.AppByName(context.Background(), "acme")
	if err := h.g.store.DeleteTemplateRun(a.ID); err != nil {
		t.Fatal(err)
	}
	ans, text, isErr := publish(t, publisher(t, h), map[string]any{"name": "acme", "files": map[string]any{"about.html": "<p>About</p>"}, "message": "Add the about page"})
	if isErr || !ans.Done || ans.Repo != "yard/site" {
		t.Fatalf("publish: %s", text)
	}
	f.mu.Lock()
	head, msg := f.head["yard/site"][0], f.head["yard/site"][1]
	f.mu.Unlock()
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.started) != 1 || str(fb.started[0], "commit") != head || str(fb.started[0], "ref") != "refs/heads/main" || str(fb.started[0], "repo") != "yard/site" {
		t.Fatalf("builds.start: %v", fb.started)
	}
	if msg != "Add the about page" {
		t.Fatalf("message %q", msg)
	}
}

// A failed build answers with the end of its log, scrubbed.
func TestSitesPublishBuildFails(t *testing.T) {
	h, _, fb := siteHarness(t)
	fb.mu.Lock()
	fb.result = "failed"
	fb.mu.Unlock()
	ans, text, isErr := publish(t, publisher(t, h), map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>"}})
	if isErr || ans.Done || ans.Build == nil || ans.Build.State != "failed" || ans.Build.ID != fakeBuildID {
		t.Fatalf("publish: %s", text)
	}
	if !strings.Contains(ans.Build.LogTail, "unexpected end") || strings.Contains(text, "ghp_abcdef") || !strings.Contains(ans.Build.LogTail, "[redacted]") {
		t.Fatalf("log tail: %q", ans.Build.LogTail)
	}
	if !strings.Contains(ans.Message, "builds.log") || !strings.Contains(ans.Message, "previous") && !strings.Contains(ans.Message, "version before") {
		t.Fatalf("message: %s", ans.Message)
	}
}

// Past the wait, the answer is done false with the build's id to follow.
func TestSitesPublishTimesOut(t *testing.T) {
	h, f, fb := siteHarness(t)
	h.g.sitesTiming.wait = 200 * time.Millisecond
	fb.mu.Lock()
	fb.result = "running"
	fb.mu.Unlock()
	cs := publisher(t, h)
	ans, text, isErr := publish(t, cs, map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>slow</h1>"}})
	if isErr || ans.Done || ans.Build == nil || ans.Build.ID != fakeBuildID || ans.Build.State != "running" || !strings.Contains(ans.Message, "builds.wait") {
		t.Fatalf("build timeout: %s", text)
	}
	if ans.Commit == "" || ans.Deploy.State != "waiting" {
		t.Fatalf("answer: %s", text)
	}
	// Built, but ArgoCD does not run it in time: the site still runs the
	// commit deployed before, and the answer says which one.
	fb.mu.Lock()
	fb.result = "succeeded"
	fb.mu.Unlock()
	f.mu.Lock()
	f.built = false
	f.mu.Unlock()
	ans, text, isErr = publish(t, cs, map[string]any{"name": "acme", "files": map[string]any{"index.html": "<h1>later</h1>"}})
	if isErr || ans.Done || ans.Build.State != "succeeded" || ans.Deploy.State != "deploying" ||
		ans.Deploy.LiveCommit != strings.Repeat("2", 40) || !strings.Contains(ans.Message, "still runs commit 22222222") {
		t.Fatalf("deploy timeout: %s", text)
	}
}

// Paths outside the repository, .git, and an Ingress in deploy/ are
// refused before anything is committed.
func TestSitesPublishRefusesPaths(t *testing.T) {
	bad := map[string]string{
		"/etc/passwd":            "relative",
		"../other/x":             "..",
		"a/../b":                 "..",
		".git/config":            ".git",
		"sub/.GIT/hooks":         ".git",
		"a//b":                   "clean",
		"a/":                     "clean",
		"./a":                    "clean",
		"a\\b":                   "characters",
		"a\x00b":                 "characters",
		"":                       "empty",
		strings.Repeat("x", 201): "longer",
	}
	for p, want := range bad {
		_, err := siteChanges(map[string]json.RawMessage{p: json.RawMessage(`"x"`)}, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", p, err)
		}
		if _, err := siteChanges(nil, []string{p}); err == nil {
			t.Errorf("delete %q was taken", p)
		}
	}
	deploy := map[string]string{
		"deploy/ingress.yaml": "apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata: {name: shop}\n",
		"deploy/web/all.yml":  "apiVersion: v1\nkind: Service\n---\napiVersion: traefik.io/v1alpha1\nkind: IngressRoute\n",
		"deploy/rbac.yaml":    "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\n",
		"deploy/broken.yaml":  "kind: [",
	}
	for p, body := range deploy {
		raw, _ := json.Marshal(body)
		if _, err := siteChanges(map[string]json.RawMessage{p: raw}, nil); err == nil {
			t.Errorf("%s was taken", p)
		} else if strings.Contains(body, "Ingress") && !strings.Contains(err.Error(), "Domains page") {
			t.Errorf("%s: %v", p, err)
		}
	}
	// What deploy/ may hold, and Ingress words elsewhere, are fine.
	for p, body := range map[string]string{
		"deploy/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [rollout.yaml]\n",
		"deploy/rollout.yaml":       "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\n",
		"deploy/README.md":          "kind: Ingress",
		"docs/ingress.yaml":         "apiVersion: networking.k8s.io/v1\nkind: Ingress\n",
	} {
		raw, _ := json.Marshal(body)
		if _, err := siteChanges(map[string]json.RawMessage{p: raw}, nil); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	for name, files := range map[string]map[string]json.RawMessage{
		"not base64":     {"a.png": json.RawMessage(`{"base64":"%%%"}`)},
		"extra field":    {"a.png": json.RawMessage(`{"base64":"AA==","mode":"755"}`)},
		"number":         {"a.txt": json.RawMessage(`42`)},
		"nothing at all": {},
		"in both lists":  {"a.txt": json.RawMessage(`"x"`)},
	} {
		del := []string(nil)
		if name == "in both lists" {
			del = []string{"a.txt"}
		}
		if _, err := siteChanges(files, del); err == nil {
			t.Errorf("%s was taken", name)
		}
	}

	// Through the tool: refused, and nothing committed.
	h, f, _ := siteHarness(t)
	cs := publisher(t, h)
	f.mu.Lock()
	before := f.commits
	f.mu.Unlock()
	for _, args := range []map[string]any{
		{"name": "acme", "files": map[string]any{"../x": "x"}},
		{"name": "acme", "files": map[string]any{"deploy/ingress.yaml": deploy["deploy/ingress.yaml"]}},
		{"name": "acme", "files": map[string]any{"a": "x"}, "branch": "dev"},
		{"name": "acme", "delete": []string{"no-such-file.html"}},
		{"name": "nope", "files": map[string]any{"a": "x"}},
	} {
		if _, text, isErr := publish(t, cs, args); !isErr {
			t.Errorf("%v was taken: %s", args, text)
		}
	}
	f.mu.Lock()
	after := f.commits
	f.mu.Unlock()
	if after != before {
		t.Fatalf("a refused publish committed (%d commits)", after-before)
	}
}

// At most 100 files and 512 KiB in one call.
func TestSitesPublishLimits(t *testing.T) {
	many := map[string]json.RawMessage{}
	for i := range maxSiteChanges + 1 {
		many[fmt.Sprintf("p%d.html", i)] = json.RawMessage(`"x"`)
	}
	if _, err := siteChanges(many, nil); err == nil || !strings.Contains(err.Error(), "at most 100") {
		t.Fatalf("101 files: %v", err)
	}
	delete(many, "p0.html")
	if _, err := siteChanges(many, nil); err != nil {
		t.Fatalf("100 files: %v", err)
	}
	half, _ := json.Marshal(strings.Repeat("a", maxSiteBytes/2))
	if _, err := siteChanges(map[string]json.RawMessage{"a.html": half, "b.html": half}, nil); err != nil {
		t.Fatalf("512 KiB: %v", err)
	}
	if _, err := siteChanges(map[string]json.RawMessage{"a.html": half, "b.html": half, "c.html": json.RawMessage(`"x"`)}, nil); err == nil || !strings.Contains(err.Error(), "512 KiB") {
		t.Fatalf("over 512 KiB: %v", err)
	}
	if _, err := siteMessage(strings.Repeat("m", maxSiteMessage+1), nil); err == nil {
		t.Fatal("a long message was taken")
	}
}

// sites.publish needs gitea:write and builds:build as well as its own
// grant; a contributor's grants (read and propose) see no such tool.
func TestSitesPublishGrants(t *testing.T) {
	h, f, _ := siteHarness(t)
	ctx := context.Background()
	args := map[string]any{"name": "acme", "files": map[string]any{"index.html": "x"}}
	contributor := appsSession(t, h, "gitea:read", "builds:read", "apps:read")
	list, err := contributor.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(toolNames(list), SitesPublishTool) {
		t.Fatalf("a contributor's key sees %s", toolNames(list))
	}
	if text, isErr := callText(t, contributor, SitesPublishTool, args); !isErr || !strings.Contains(text, "no grant") {
		t.Fatalf("contributor: %s", text)
	}
	alone := appsSession(t, h, "sites:publish")
	if text, isErr := callText(t, alone, SitesPublishTool, args); !isErr || !strings.Contains(text, "gitea:write and builds:build") {
		t.Fatalf("sites:publish alone: %s", text)
	}
	noBuild := appsSession(t, h, "sites:publish", "gitea:write")
	if text, isErr := callText(t, noBuild, SitesPublishTool, args); !isErr {
		t.Fatalf("without builds:build: %s", text)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commits != 1 {
		t.Fatalf("a refused key committed: %d commits", f.commits)
	}
}
