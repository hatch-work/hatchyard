//go:build live

package livetest

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// Every tool of every installed bundle, called through the gateway over MCP
// with one client key that holds every group (docs/specs/2026-12-08-
// hatchyard-catalog.md, section 8.4: a tool that isn't tested isn't
// shipped). Read tools run on the demo site's real data; write tools on
// throwaway resources made here; admin tools only on those. The coverage
// check (coverage_test.go, no build tag) fails when a shipped tool is not
// called in this package's source.

const (
	// toolsName is the client key's name and the name of the throwaway
	// things: the Gitea repository yard/live-tools, the branch live-tools
	// of yard/site and the ArgoCD application live-tools.
	toolsName = "live-tools"
	// toolsPath is the folder on the branch the application deploys. It
	// is on a branch of yard/site because the demo's ArgoCD project allows
	// that repository only.
	toolsPath = "live-tools"
)

// toolsGrants is every group of every bundle that has tools.
var toolsGrants = []string{"gitea:read,propose,merge,write,admin", "argocd:read,deploy,admin", "jenkins:read,build", "builds:read,build"}

// sweep calls tools and remembers which answered, for the audit check.
type sweep struct {
	t     *testing.T
	ai    *aiClient
	ok    map[string]bool
	start time.Time
}

// mustCall is aiClient.mustCall, logged with its time. Its signature
// matches, so the coverage check reads its tool names too.
func (s *sweep) mustCall(ctx context.Context, tool string, args map[string]any) map[string]any {
	s.t.Helper()
	start := time.Now()
	_, out, err := s.ai.call(ctx, tool, args)
	if err != nil {
		s.t.Fatalf("%v (arguments %s)", err, redact(fmt.Sprint(args)))
	}
	s.ok[tool] = true
	s.t.Logf("%s answered in %s", tool, time.Since(start).Round(time.Millisecond))
	return out
}

// call is aiClient.call, remembered when it succeeds.
func (s *sweep) call(ctx context.Context, tool string, args map[string]any) (map[string]any, error) {
	_, out, err := s.ai.call(ctx, tool, args)
	if err == nil {
		s.ok[tool] = true
	}
	return out, err
}

// callEveryTool is the live test's tools step. sha is the demo site's
// deployed commit on main.
func callEveryTool(ctx context.Context, t *testing.T, l *live, ai *aiClient, sha string) *sweep {
	t.Helper()
	s := &sweep{t: t, ai: ai, ok: map[string]bool{}, start: time.Now()}
	l.onFailure(func() { logApp(t, ai, toolsName) })

	image := s.argoReads(ctx)
	queueID := s.jenkinsStart(ctx, sha)
	s.gitea(ctx)
	s.argoThrowaway(ctx, image)
	s.jenkinsFinish(ctx, queueID)
	s.queueTools(ctx, sha)
	t.Logf("Called %d tools, each with success.", len(s.ok))
	return s
}

// --- the gateway's build queue ---

// queueTools reads the demo's build, then starts a build of the same
// commit by hand and cancels it: builds.cancel must end it as cancelled
// and its Job must go.
func (s *sweep) queueTools(ctx context.Context, sha string) {
	t := s.t
	id := buildOf(ctx, s.ai, sha)
	if id == 0 {
		t.Fatalf("builds.list has no build of the demo's commit %.12s", sha)
	}
	s.ok["builds.list"] = true
	got := s.mustCall(ctx, "builds.get", map[string]any{"id": id})
	if b, _ := got["build"].(map[string]any); b["state"] != "succeeded" {
		t.Fatalf("builds.get of the demo's build %d: %v", id, got)
	}
	s.mustCall(ctx, "builds.log", map[string]any{"id": id})
	started := s.mustCall(ctx, "builds.start", map[string]any{"repo": siteOrg + "/" + siteRepo, "commit": sha})
	n, _ := started["id"].(float64)
	if n == 0 {
		t.Fatalf("builds.start returned no id: %v", started)
	}
	s.mustCall(ctx, "builds.cancel", map[string]any{"id": int64(n)})
	deadline := time.Now().Add(3 * time.Minute)
	for {
		out := s.mustCall(ctx, "builds.wait", map[string]any{"id": int64(n), "timeout_seconds": 60})
		if out["state"] == "finished" {
			if out["result"] != "cancelled" {
				t.Fatalf("build %d, cancelled at once, ended %v: %v", int64(n), out["result"], out["message"])
			}
			return
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("build %d had not stopped 3 minutes after builds.cancel: %v", int64(n), out)
		}
	}
}

// --- ArgoCD, read ---

// argoReads reads the demo application and returns the image it runs, for
// the throwaway application.
func (s *sweep) argoReads(ctx context.Context) string {
	t := s.t
	list := s.mustCall(ctx, "argocd.app_list", map[string]any{})
	if !slices.Contains(itemNames(list), siteApp) {
		t.Fatalf("argocd.app_list does not list %s: %v", siteApp, itemNames(list))
	}
	app := s.mustCall(ctx, "argocd.app_get", map[string]any{"name": siteApp})
	image, err := siteImage(app)
	if err != nil {
		t.Fatalf("argocd.app_get does not say which image %s runs: %v", siteApp, err)
	}
	hist := s.mustCall(ctx, "argocd.app_history", map[string]any{"name": siteApp})
	if h, _ := hist["history"].([]any); len(h) == 0 {
		t.Fatalf("argocd.app_history lists no deployment of %s: %v", siteApp, hist)
	}
	return image
}

// siteImage is the demo site's image, from the application argocd.app_get
// returned. ArgoCD lists the images it saw in status.summary.images, but
// only from the pods in its resource tree, and that list is empty for an
// application whose pods a Rollout runs (the nightly run of 2026-12-08).
// So the image is also read where the Jenkins build put it: the kustomize
// override "<registry>/yard/<repo>=<ref by digest>" on the application's
// source (bundles/jenkins/image/build/build.sh, deploy). That override is
// what runs only once ArgoCD has synced it, so the application must say
// Synced and Healthy. Either way the image is pinned by digest, so the
// throwaway application runs exactly what the site runs.
func siteImage(app map[string]any) (string, error) {
	want := "/yard/" + siteRepo
	status, _ := app["status"].(map[string]any)
	summary, _ := status["summary"].(map[string]any)
	images, _ := summary["images"].([]any)
	for _, im := range images {
		// Only an image pinned by digest: the pods ArgoCD saw may include
		// one still trying to pull yard/site:latest, from the sync before
		// the first build set the override, and that image does not exist.
		if s, _ := im.(string); strings.Contains(s, want) && strings.Contains(s, "@sha256:") {
			return s, nil
		}
	}
	spec, _ := app["spec"].(map[string]any)
	source, _ := spec["source"].(map[string]any)
	kz, _ := source["kustomize"].(map[string]any)
	overrides, _ := kz["images"].([]any)
	ref := ""
	for _, o := range overrides {
		s, _ := o.(string)
		name, r, ok := strings.Cut(s, "=")
		if ok && strings.HasSuffix(name, want) && strings.Contains(r, "@sha256:") {
			ref = r
		}
	}
	if ref == "" {
		return "", fmt.Errorf("status.summary.images is %v and spec.source.kustomize.images has no %s image by digest: %v", images, want, overrides)
	}
	sync, _ := status["sync"].(map[string]any)
	health, _ := status["health"].(map[string]any)
	if sync["status"] != "Synced" || health["status"] != "Healthy" {
		return "", fmt.Errorf("the build set %s, but the application is %v and %v, so that may not be what runs", ref, sync["status"], health["status"])
	}
	return ref, nil
}

// siteImage reads the image from the pods ArgoCD saw, and otherwise from
// the build's kustomize override, but only once that is synced and healthy.
func TestSiteImage(t *testing.T) {
	ref := "registry.example.test/yard/site:abc@sha256:" + strings.Repeat("a", 64)
	app := func(images []any, overrides []any, sync, health string) map[string]any {
		return map[string]any{
			"spec":   map[string]any{"source": map[string]any{"kustomize": map[string]any{"images": overrides}}},
			"status": map[string]any{"summary": map[string]any{"images": images}, "sync": map[string]any{"status": sync}, "health": map[string]any{"status": health}},
		}
	}
	override := []any{"registry.example.test/yard/site=" + ref}
	for _, c := range []struct {
		name string
		app  map[string]any
		want string
	}{
		{"from the pods", app([]any{"docker.io/library/busybox:1", ref}, nil, "OutOfSync", "Progressing"), ref},
		{"from the override", app([]any{}, override, "Synced", "Healthy"), ref},
		{"pods by digest only", app([]any{"registry.example.test/yard/site:latest", ref}, nil, "OutOfSync", "Progressing"), ref},
		{"a pod by tag, then the override", app([]any{"registry.example.test/yard/site:latest"}, override, "Synced", "Healthy"), ref},
		{"override not synced", app([]any{}, override, "OutOfSync", "Healthy"), ""},
		{"override not healthy", app([]any{}, override, "Synced", "Degraded"), ""},
		{"override by tag only", app([]any{}, []any{"registry.example.test/yard/site=registry.example.test/yard/site:abc"}, "Synced", "Healthy"), ""},
		{"another image", app([]any{}, []any{"registry.example.test/yard/other=" + ref}, "Synced", "Healthy"), ""},
		{"nothing", map[string]any{}, ""},
	} {
		got, err := siteImage(c.app)
		if got != c.want || (c.want == "") != (err != nil) {
			t.Errorf("%s: siteImage = %q, %v; want %q", c.name, got, err, c.want)
		}
	}
}

// itemNames are the metadata.name of an ArgoCD list's items.
func itemNames(list map[string]any) []string {
	var names []string
	items, _ := list["items"].([]any)
	for _, it := range items {
		m, _ := it.(map[string]any)
		meta, _ := m["metadata"].(map[string]any)
		if n, _ := meta["name"].(string); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// --- Jenkins ---

// jenkinsStart lists the jobs and starts a build of the demo site's commit
// by hand, as an AI does after a fix. It runs while the other tools are
// called, and jenkinsFinish follows it.
func (s *sweep) jenkinsStart(ctx context.Context, sha string) int {
	t := s.t
	jobs := s.mustCall(ctx, "jenkins.jobs_list", map[string]any{})
	var names []string
	list, _ := jobs["jobs"].([]any)
	for _, j := range list {
		m, _ := j.(map[string]any)
		if n, _ := m["name"].(string); n != "" {
			names = append(names, n)
		}
	}
	if !slices.Contains(names, "audit") || !slices.Contains(names, "build") {
		t.Fatalf("jenkins.jobs_list does not list the audit and build jobs: %v", names)
	}
	out := s.mustCall(ctx, "jenkins.build_start", map[string]any{"REPO_FULL_NAME": siteOrg + "/" + siteRepo, "SHA": sha, "REF": "refs/heads/main"})
	id, _ := out["queue_id"].(float64)
	if id <= 0 {
		t.Fatalf("jenkins.build_start did not return a queue_id: %v", out)
	}
	t.Logf("Started a build of %s at %.12s by hand (queue item %d).", siteOrg+"/"+siteRepo, sha, int(id))
	return int(id)
}

// jenkinsFinish waits for the build jenkinsStart started, then reads it
// back with build_status and build_log.
func (s *sweep) jenkinsFinish(ctx context.Context, queueID int) {
	t := s.t
	deadline := time.Now().Add(15 * time.Minute)
	var number int
	for {
		out := s.mustCall(ctx, "jenkins.build_wait", map[string]any{"queue_id": queueID, "timeout_seconds": 120})
		if out["state"] == "finished" {
			n, _ := out["number"].(float64)
			number = int(n)
			if out["result"] != "SUCCESS" {
				tail, _ := out["log_tail"].(string)
				t.Fatalf("The build started with jenkins.build_start finished %v. The end of its log:\n%s", out["result"], redact(tail))
			}
			break
		}
		t.Logf("jenkins.build_wait: %v (%v)", out["state"], out["waiting_for"])
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("The build started with jenkins.build_start had not finished 15 minutes later: %v", out)
		}
	}
	list := s.mustCall(ctx, "jenkins.builds_list", map[string]any{"job": "build"})
	if runs, _ := list["builds"].([]any); len(runs) == 0 {
		t.Fatalf("jenkins.builds_list lists no run of the build job, though build #%d finished: %v", number, list)
	}
	st := s.mustCall(ctx, "jenkins.build_status", map[string]any{"job": "build", "number": number})
	if st["result"] != "SUCCESS" {
		t.Fatalf("jenkins.build_status of build #%d says %v, but build_wait said SUCCESS", number, st["result"])
	}
	text, _, err := s.ai.call(ctx, "jenkins.build_log", map[string]any{"job": "build", "number": number})
	if err != nil {
		t.Fatal(err)
	}
	s.ok["jenkins.build_log"] = true
	if !strings.Contains(text, "Finished: SUCCESS") {
		t.Fatalf("jenkins.build_log of build #%d does not end with Finished: SUCCESS; its last lines:\n%s", number, redact(lastLines(text, 20)))
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// --- Gitea ---

// gitea calls every Gitea tool. Reads run on yard/site; changes on the
// throwaway repository yard/live-tools, a repository and a fork of the
// gateway's own account, a new organisation and a new user. The test
// deletes the repositories it made; Gitea has no tool to delete an
// organisation or a user, so those stay on the throwaway cluster.
func (s *sweep) gitea(ctx context.Context) {
	t := s.t
	site := map[string]any{"owner": siteOrg, "repo": siteRepo}
	with := func(base map[string]any, kv ...any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}

	// Read, on the demo site.
	repos := s.mustCall(ctx, "gitea.org_list_repos", map[string]any{"org": siteOrg})
	if !slices.Contains(fullNames(repos), siteOrg+"/"+siteRepo) {
		t.Fatalf("gitea.org_list_repos does not list %s/%s: %v", siteOrg, siteRepo, fullNames(repos))
	}
	s.mustCall(ctx, "gitea.repo_list_branches", site)
	branch := s.mustCall(ctx, "gitea.repo_get_branch", with(site, "branch", "main"))
	commit, _ := branch["commit"].(map[string]any)
	head, _ := commit["id"].(string)
	if len(head) != 40 {
		t.Fatalf("gitea.repo_get_branch does not give main's commit: %v", branch)
	}
	s.mustCall(ctx, "gitea.repo_get_all_commits", with(site, "limit", 5))
	s.mustCall(ctx, "gitea.repo_get_single_commit", with(site, "sha", head))
	s.mustCall(ctx, "gitea.get_tree", with(site, "sha", head))
	s.mustCall(ctx, "gitea.repo_get_contents_list", site)
	file := s.mustCall(ctx, "gitea.repo_get_contents", with(site, "filepath", "index.html"))
	if file["sha"] == nil {
		t.Fatalf("gitea.repo_get_contents gives no sha for index.html: %v", file)
	}
	raw, _, err := s.ai.call(ctx, "gitea.repo_get_raw_file", with(site, "filepath", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	s.ok["gitea.repo_get_raw_file"] = true
	if !strings.Contains(raw, "Hatchyard live run") {
		t.Fatalf("gitea.repo_get_raw_file of index.html does not hold the page the test pushed (%d bytes)", len(raw))
	}

	// Write: the throwaway repository and what goes in it.
	tools := map[string]any{"owner": siteOrg, "repo": toolsName}
	s.mustCall(ctx, "gitea.create_org_repo", map[string]any{"org": siteOrg,
		"body": map[string]any{"name": toolsName, "private": true, "auto_init": true, "default_branch": "main", "description": "Made and deleted by Hatchyard's live test"}})
	s.mustCall(ctx, "gitea.repo_create_branch", with(tools, "body", map[string]any{"new_branch_name": "change", "old_branch_name": "main"}))
	s.mustCall(ctx, "gitea.repo_create_branch", with(tools, "body", map[string]any{"new_branch_name": "gone", "old_branch_name": "main"}))
	s.mustCall(ctx, "gitea.repo_delete_branch", with(tools, "branch", "gone"))
	if _, _, err := s.ai.call(ctx, "gitea.repo_get_branch", with(tools, "branch", "gone")); err == nil {
		t.Fatalf("gitea.repo_get_branch still finds the branch gone after gitea.repo_delete_branch")
	}
	created := s.mustCall(ctx, "gitea.repo_create_file", with(tools, "filepath", "notes.md",
		"body", map[string]any{"content": b64("first notes\n"), "message": "Add notes", "branch": "change"}))
	notesSHA := contentSHA(t, "gitea.repo_create_file", created)
	s.mustCall(ctx, "gitea.repo_update_file", with(tools, "filepath", "notes.md",
		"body", map[string]any{"content": b64("better notes\n"), "sha": notesSHA, "message": "Improve notes", "branch": "change"}))
	pr := s.mustCall(ctx, "gitea.repo_create_pull_request", with(tools, "body", map[string]any{"head": "change", "base": "main", "title": "Add notes", "body": "From the live test."}))
	index, _ := pr["number"].(float64)
	if index <= 0 {
		t.Fatalf("gitea.repo_create_pull_request gave no number: %v", pr)
	}
	prArgs := with(tools, "index", int(index))
	s.mustCall(ctx, "gitea.repo_edit_pull_request", with(prArgs, "body", map[string]any{"title": "Add notes (edited)"}))
	s.mustCall(ctx, "gitea.repo_create_pull_review", with(prArgs, "body", map[string]any{"event": "COMMENT", "body": "Looks fine."}))
	if got := s.mustCall(ctx, "gitea.repo_get_pull_request", prArgs); got["title"] != "Add notes (edited)" {
		t.Fatalf("gitea.repo_get_pull_request does not show the edited title: %v", got["title"])
	}
	s.mustCall(ctx, "gitea.repo_list_pull_requests", with(tools, "state", "open"))
	s.mustCall(ctx, "gitea.repo_get_pull_request_files", prArgs)
	if got := s.mustCall(ctx, "gitea.repo_list_pull_reviews", prArgs); len(asList(got)) == 0 {
		t.Fatalf("gitea.repo_list_pull_reviews lists no review after one was made: %v", got)
	}
	// Gitea checks whether a new pull request can merge in the background,
	// and refuses to merge until it has.
	waitFor(ctx, t, 2*time.Minute, "gitea.repo_merge_pull_request to merge the pull request", func() error {
		_, err := s.call(ctx, "gitea.repo_merge_pull_request", with(prArgs, "body", map[string]any{"Do": "merge", "delete_branch_after_merge": true}))
		return err
	})
	merged := s.mustCall(ctx, "gitea.repo_get_contents", with(tools, "filepath", "notes.md", "ref", "main"))
	s.mustCall(ctx, "gitea.repo_delete_file", with(tools, "filepath", "notes.md",
		"body", map[string]any{"sha": merged["sha"], "message": "Remove notes", "branch": "main"}))

	issue := s.mustCall(ctx, "gitea.issue_create_issue", with(tools, "body", map[string]any{"title": "A question from the live test", "body": "Is this on?"}))
	issueIndex, _ := issue["number"].(float64)
	if issueIndex <= 0 {
		t.Fatalf("gitea.issue_create_issue gave no number: %v", issue)
	}
	s.mustCall(ctx, "gitea.issue_create_comment", with(tools, "index", int(issueIndex), "body", map[string]any{"body": "Yes."}))
	if got := s.mustCall(ctx, "gitea.issue_get_issue", with(tools, "index", int(issueIndex))); got["comments"] != 1.0 {
		t.Fatalf("gitea.issue_get_issue does not count the comment: %v", got["comments"])
	}
	s.mustCall(ctx, "gitea.issue_list_issues", with(tools, "state", "open"))

	// The gateway account's own repository and a fork.
	own := s.mustCall(ctx, "gitea.create_current_user_repo", map[string]any{"body": map[string]any{"name": toolsName + "-own", "private": true}})
	owner := ownerLogin(t, "gitea.create_current_user_repo", own)
	fork := s.mustCall(ctx, "gitea.create_fork", with(tools, "body", map[string]any{"name": toolsName + "-fork"}))
	forkOwner := ownerLogin(t, "gitea.create_fork", fork)
	waitFor(ctx, t, time.Minute, "gitea.list_forks to list the fork", func() error {
		out, err := s.call(ctx, "gitea.list_forks", tools)
		if err != nil {
			return err
		}
		if !slices.Contains(fullNames(out), forkOwner+"/"+toolsName+"-fork") {
			return fmt.Errorf("it lists %v", fullNames(out))
		}
		return nil
	})
	found := s.mustCall(ctx, "gitea.repo_search", map[string]any{"q": toolsName})
	if data, _ := found["data"].([]any); len(data) == 0 {
		t.Fatalf("gitea.repo_search for %s finds nothing: %v", toolsName, found)
	}

	// Admin, on throwaway things only.
	stamp := time.Now().UTC().Format("0102150405")
	s.mustCall(ctx, "gitea.org_create", map[string]any{"body": map[string]any{"username": toolsName + "-org-" + stamp, "visibility": "private"}})
	s.mustCall(ctx, "gitea.admin_create_user", map[string]any{"body": map[string]any{"username": toolsName + "-user-" + stamp,
		"email": toolsName + "-user-" + stamp + "@example.com", "password": randomHex(t, 16), "must_change_password": true, "send_notify": false}})
	// A migration from a small public repository on the internet: the
	// gateway lets only https addresses that resolve to public addresses
	// through.
	s.mustCall(ctx, "gitea.repo_migrate", map[string]any{"body": map[string]any{"clone_addr": "https://github.com/octocat/Hello-World.git",
		"repo_owner": siteOrg, "repo_name": toolsName + "-migrated", "private": true, "service": "git"}})
	for _, r := range [][2]string{{forkOwner, toolsName + "-fork"}, {owner, toolsName + "-own"}, {siteOrg, toolsName + "-migrated"}, {siteOrg, toolsName}} {
		s.mustCall(ctx, "gitea.repo_delete", map[string]any{"owner": r[0], "repo": r[1]})
	}
	if _, _, err := s.ai.call(ctx, "gitea.repo_get", tools); err == nil {
		t.Fatalf("gitea.repo_get still finds %s/%s after gitea.repo_delete", siteOrg, toolsName)
	}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func randomHex(t *testing.T, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// asList is a list answer's items (toolAnswer puts a JSON list in "items").
func asList(m map[string]any) []any {
	l, _ := m["items"].([]any)
	return l
}

func fullNames(m map[string]any) []string {
	var names []string
	for _, x := range asList(m) {
		r, _ := x.(map[string]any)
		if n, _ := r["full_name"].(string); n != "" {
			names = append(names, n)
		}
	}
	return names
}

func contentSHA(t *testing.T, tool string, out map[string]any) string {
	t.Helper()
	c, _ := out["content"].(map[string]any)
	sha, _ := c["sha"].(string)
	if sha == "" {
		t.Fatalf("%s does not give the file's sha: %v", tool, out)
	}
	return sha
}

func commitSHA(t *testing.T, tool string, out map[string]any) string {
	t.Helper()
	c, _ := out["commit"].(map[string]any)
	sha, _ := c["sha"].(string)
	if len(sha) != 40 {
		t.Fatalf("%s does not say which commit it made: %v", tool, out)
	}
	return sha
}

func ownerLogin(t *testing.T, tool string, repo map[string]any) string {
	t.Helper()
	o, _ := repo["owner"].(map[string]any)
	login, _ := o["login"].(string)
	if login == "" {
		t.Fatalf("%s does not say who owns the new repository: %v", tool, repo)
	}
	return login
}

// --- ArgoCD, on a throwaway application ---

// toolsManifest is the throwaway application: a blue/green Rollout of the
// demo site's own image (already on the node, and fit for the namespace's
// pod rules) that waits for argocd.app_promote, and its two Services. The
// version annotation changes the pod template, which starts a new rollout.
func toolsManifest(image, version string) string {
	return fmt.Sprintf(`# Made by Hatchyard's live test, to exercise the ArgoCD tools.
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
spec:
  selector: { app: %[1]s }
  ports: [{ port: 80, targetPort: 8080 }]
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s-preview
spec:
  selector: { app: %[1]s }
  ports: [{ port: 80, targetPort: 8080 }]
---
apiVersion: argoproj.io/v1alpha1
kind: Rollout
metadata:
  name: %[1]s
spec:
  replicas: 1
  revisionHistoryLimit: 3
  selector:
    matchLabels: { app: %[1]s }
  strategy:
    blueGreen:
      activeService: %[1]s
      previewService: %[1]s-preview
      autoPromotionEnabled: false
      scaleDownDelaySeconds: 30
  template:
    metadata:
      labels: { app: %[1]s }
      annotations: { hatchyard.dev/live-version: "%[3]s" }
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        seccompProfile: { type: RuntimeDefault }
      containers:
        - name: site
          image: %[2]s
          ports: [{ containerPort: 8080 }]
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: { drop: ["ALL"] }
          readinessProbe:
            httpGet: { path: /, port: 8080 }
          resources:
            requests: { cpu: 10m, memory: 16Mi }
            limits: { cpu: 100m, memory: 64Mi }
          volumeMounts:
            - { name: tmp, mountPath: /var/lib/nginx/tmp }
            - { name: logs, mountPath: /var/log/nginx }
            - { name: run, mountPath: /run }
      volumes:
        - { name: tmp, emptyDir: {} }
        - { name: logs, emptyDir: {} }
        - { name: run, emptyDir: {} }
`, toolsName, image, version)
}

// appState is what argocd.app_get says about an application.
type appState struct {
	health, sync, syncRevision, opPhase, opRevision string
}

func (a appState) String() string {
	return fmt.Sprintf("health %s, sync %s at %.12s, last operation %s at %.12s", orNone(a.health), orNone(a.sync), a.syncRevision, orNone(a.opPhase), a.opRevision)
}

func (s *sweep) appState(ctx context.Context, name string) (appState, error) {
	out, err := s.call(ctx, "argocd.app_get", map[string]any{"name": name})
	if err != nil {
		return appState{}, err
	}
	str := func(m map[string]any, path ...string) string {
		for i, p := range path {
			if i == len(path)-1 {
				v, _ := m[p].(string)
				return v
			}
			m, _ = m[p].(map[string]any)
		}
		return ""
	}
	return appState{
		health:       str(out, "status", "health", "status"),
		sync:         str(out, "status", "sync", "status"),
		syncRevision: str(out, "status", "sync", "revision"),
		opPhase:      str(out, "status", "operationState", "phase"),
		opRevision:   str(out, "status", "operationState", "syncResult", "revision"),
	}, nil
}

// pushVersion writes the throwaway manifest at version on the branch and
// returns the commit. The first version creates the file.
func (s *sweep) pushVersion(ctx context.Context, image, version string) string {
	site := map[string]any{"owner": siteOrg, "repo": siteRepo, "filepath": toolsPath + "/app.yaml"}
	body := map[string]any{"content": b64(toolsManifest(image, version)), "message": "live-tools " + version, "branch": toolsName}
	if version == "v1" {
		site["body"] = body
		return commitSHA(s.t, "gitea.repo_create_file", s.mustCall(ctx, "gitea.repo_create_file", site))
	}
	cur := s.mustCall(ctx, "gitea.repo_get_contents", map[string]any{"owner": siteOrg, "repo": siteRepo, "filepath": toolsPath + "/app.yaml", "ref": toolsName})
	body["sha"] = cur["sha"]
	site["body"] = body
	return commitSHA(s.t, "gitea.repo_update_file", s.mustCall(ctx, "gitea.repo_update_file", site))
}

// syncUntilSuspended syncs the application to commit and waits until its
// new version is up beside the old one and waits for a promotion (ArgoCD
// health Suspended). ArgoCD may not see a fresh push at once, so the sync
// is repeated while it still names an older commit.
func (s *sweep) syncUntilSuspended(ctx context.Context, commit string) {
	t := s.t
	s.mustCall(ctx, "argocd.app_sync", map[string]any{"name": toolsName})
	lastSync := time.Now()
	deadline := time.Now().Add(5 * time.Minute)
	last := ""
	for {
		st, err := s.appState(ctx, toolsName)
		if err != nil {
			t.Logf("could not read %s yet: %v", toolsName, err)
		} else {
			if now := st.String(); now != last {
				t.Logf("%s: %s", toolsName, now)
				last = now
			}
			if st.health == "Suspended" && st.syncRevision == commit {
				return
			}
			if st.health == "Degraded" && st.syncRevision == commit {
				t.Fatalf("The new version of %s went Degraded instead of waiting for a promotion: %s.", toolsName, st)
			}
			if st.syncRevision != commit && st.opPhase != "Running" && time.Since(lastSync) > 20*time.Second {
				if _, err := s.call(ctx, "argocd.app_sync", map[string]any{"name": toolsName}); err != nil {
					t.Logf("argocd.app_sync again: %v", err)
				}
				lastSync = time.Now()
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("5 minutes after argocd.app_sync, %s's new version (%.12s) was not waiting for a promotion: %s.", toolsName, commit, last)
		}
		sleep(ctx, 3*time.Second)
	}
}

// deployHealthy runs argocd.deploy_and_wait until the application is
// Healthy and Synced.
func (s *sweep) deployHealthy(ctx context.Context) {
	t := s.t
	deadline := time.Now().Add(5 * time.Minute)
	for {
		out := s.mustCall(ctx, "argocd.deploy_and_wait", map[string]any{"name": toolsName, "timeout_seconds": 90})
		if out["state"] == "healthy" {
			return
		}
		t.Logf("argocd.deploy_and_wait: %v, health %v, sync %v", out["state"], out["health"], out["sync"])
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("argocd.deploy_and_wait did not report %s Healthy and Synced within 5 minutes.", toolsName)
		}
	}
}

// argoThrowaway calls every ArgoCD change tool on the application
// live-tools: create, auto-sync off, deploy, a new version promoted, a
// newer one aborted, a rollback to the promoted one, and the delete.
func (s *sweep) argoThrowaway(ctx context.Context, image string) {
	t := s.t
	s.mustCall(ctx, "gitea.repo_create_branch", map[string]any{"owner": siteOrg, "repo": siteRepo,
		"body": map[string]any{"new_branch_name": toolsName, "old_branch_name": "main"}})
	s.pushVersion(ctx, image, "v1")
	s.mustCall(ctx, "argocd.app_create", map[string]any{"name": toolsName, "repo_url": cluster.DemoRepoURL(domain), "path": toolsPath,
		"revision": toolsName, "namespace": cluster.DemoNamespace, "project": cluster.DemoProject})
	// The test syncs by hand from here on, so a push does not race it.
	if out := s.mustCall(ctx, "argocd.app_autosync", map[string]any{"name": toolsName, "enabled": false}); out["auto_sync"] != false {
		t.Fatalf("argocd.app_autosync did not turn auto-sync off: %v", out)
	}
	if !slices.Contains(itemNames(s.mustCall(ctx, "argocd.app_list", map[string]any{})), toolsName) {
		t.Fatalf("argocd.app_list does not list %s after argocd.app_create", toolsName)
	}
	s.deployHealthy(ctx)

	// v2: up beside v1, then promoted.
	v2 := s.pushVersion(ctx, image, "v2")
	s.syncUntilSuspended(ctx, v2)
	s.mustCall(ctx, "argocd.app_promote", map[string]any{"name": toolsName})
	s.deployHealthy(ctx)

	// v3: up beside v2, then aborted; traffic stays on v2.
	v3 := s.pushVersion(ctx, image, "v3")
	s.syncUntilSuspended(ctx, v3)
	s.mustCall(ctx, "argocd.app_abort", map[string]any{"name": toolsName})

	// Back to v2's deployment by its id.
	hist := s.mustCall(ctx, "argocd.app_history", map[string]any{"name": toolsName})
	id := 0
	entries, _ := hist["history"].([]any)
	for _, e := range entries {
		m, _ := e.(map[string]any)
		if m["revision"] == v2 && id == 0 {
			n, _ := m["id"].(float64)
			id = int(n)
		}
	}
	if id == 0 {
		t.Fatalf("argocd.app_history of %s has no deployment of v2 (%.12s): %v", toolsName, v2, entries)
	}
	s.mustCall(ctx, "argocd.app_rollback", map[string]any{"name": toolsName, "id": id})
	waitFor(ctx, t, 3*time.Minute, "the rollback of "+toolsName+" to v2 to finish", func() error {
		st, err := s.appState(ctx, toolsName)
		if err != nil {
			return err
		}
		if st.opPhase != "Succeeded" || st.opRevision != v2 {
			return fmt.Errorf("%s", st)
		}
		return nil
	})

	// Admin, on the throwaway application only: delete it and what it ran.
	s.mustCall(ctx, "argocd.app_delete", map[string]any{"name": toolsName, "cascade": true})
	waitFor(ctx, t, 4*time.Minute, "ArgoCD to delete "+toolsName+" and what it ran", func() error {
		_, _, err := s.ai.call(ctx, "argocd.app_get", map[string]any{"name": toolsName})
		if err == nil {
			return fmt.Errorf("it is still there")
		}
		// ArgoCD answers "permission denied" in place of "not found" for
		// an application a scoped account cannot see, gone ones included.
		if !strings.Contains(err.Error(), "not found") && !strings.Contains(err.Error(), "permission denied") {
			return err
		}
		return nil
	})
}

// --- the audit log ---

// checkTracked reads the gateway's activity API with the operator key, as
// the console's dashboard does, and fails unless every tool the sweep
// called has a successful row for the sweep's key, with its bundle, trace
// ID and install, and numbers.
func checkTracked(ctx context.Context, t *testing.T, s *sweep, caFile, cfgDir string) {
	t.Helper()
	keyBytes, err := os.ReadFile(filepath.Join(cfgDir, "operator.key"))
	if err != nil {
		t.Fatalf("could not read the operator key: %v", err)
	}
	c := client.New(gatewayURL, strings.TrimSpace(string(keyBytes)), client.WithHTTPClient(testHTTP(t, caFile, 30*time.Second)))
	since := s.start.Add(-time.Minute)
	seen := map[string]bool{}
	f := gateway.CallFilter{KeyName: toolsName, Result: gateway.ResultOK, Since: since, Limit: 500}
	for pages := 0; ; pages++ {
		page, err := c.CallPage(ctx, f)
		if err != nil {
			t.Fatalf("the gateway's call list (GET /api/calls/page) failed: %v", err)
		}
		for _, call := range page.Calls {
			if call.Bundle == "" || call.TraceID == "" || call.InstallID == "" || !call.Allowed || call.Status != gateway.StatusOK {
				t.Fatalf("an audit row of %s lacks a field: %+v", toolsName, call)
			}
			seen[call.Tool] = true
		}
		if page.Next == "" || pages > 50 {
			break
		}
		f.Before = page.Next
	}
	var missing []string
	for tool := range s.ok {
		if !seen[tool] {
			missing = append(missing, tool)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("the gateway's call list has no successful row by %s for: %s", toolsName, strings.Join(missing, ", "))
	}
	st, err := c.CallStats(ctx, gateway.CallFilter{KeyName: toolsName, Since: since})
	if err != nil {
		t.Fatalf("the gateway's numbers (GET /api/calls/stats) failed: %v", err)
	}
	byTool := map[string]gateway.ToolCounts{}
	for _, tc := range st.Tools {
		byTool[tc.Tool] = tc
	}
	for tool := range s.ok {
		tc := byTool[tool]
		if tc.OK == 0 || tc.P95MS < tc.P50MS || len(st.Days) == 0 {
			t.Fatalf("the gateway's numbers for %s are wrong: %+v (days: %d)", tool, tc, len(st.Days))
		}
	}
	t.Logf("The gateway tracked %d calls by %s (%d tools; error rate %.2f, p50 %d ms, p95 %d ms; kept %d days).",
		st.Totals.Calls, toolsName, len(st.Tools), st.Totals.ErrorRate, st.Totals.P50MS, st.Totals.P95MS, st.RetainDays)
}
