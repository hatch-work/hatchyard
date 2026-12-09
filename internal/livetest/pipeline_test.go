//go:build live

package livetest

import (
	"context"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

// The demo site of docs/demo.md: the repository yard/site, deployed by the
// ArgoCD application yard-site (the pipeline's name for it) into the
// namespace site, in the project hatchyard demo made.
const (
	siteOrg  = "yard"
	siteRepo = "site"
	siteApp  = "yard-site"
)

// createSite is docs/demo.md's prompts 1 and 2: the repository, then the
// ArgoCD application, which must exist before the first build.
func createSite(ctx context.Context, t *testing.T, ai *aiClient) {
	t.Helper()
	ai.mustCall(ctx, "gitea.create_org_repo", map[string]any{"org": siteOrg,
		"body": map[string]any{"name": siteRepo, "private": true, "auto_init": true, "default_branch": "main",
			"description": "The demo site, made by Hatchyard's live test"}})
	ai.mustCall(ctx, "argocd.app_create", map[string]any{"name": siteApp, "repo_url": cluster.DemoRepoURL(domain), "path": "deploy",
		"namespace": cluster.DemoNamespace, "project": cluster.DemoProject, "source_repo": siteOrg + "/" + siteRepo})
	out := ai.mustCall(ctx, "gitea.repo_get", map[string]any{"owner": siteOrg, "repo": siteRepo})
	if out["full_name"] != siteOrg+"/"+siteRepo {
		t.Fatalf("gitea.repo_get does not find %s/%s after it was created: %v", siteOrg, siteRepo, out)
	}
}

// pushSite pushes demo/site of this checkout (without its README, Gitea
// made one) in one commit, with marker in the page, and returns the
// commit.
func pushSite(ctx context.Context, t *testing.T, ai *aiClient, root, marker string) string {
	t.Helper()
	dir := filepath.Join(root, "demo", "site")
	var changes []map[string]any
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "README.md" {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if rel == "index.html" {
			page := string(b)
			if !strings.Contains(page, "</body>") {
				return fmt.Errorf("demo/site/index.html has no </body> to put the run's marker before")
			}
			b = []byte(strings.Replace(page, "</body>", "<p>"+marker+"</p>\n</body>", 1))
		}
		changes = append(changes, map[string]any{"operation": "create", "path": rel, "content": base64.StdEncoding.EncodeToString(b)})
		return nil
	})
	if err != nil {
		t.Fatalf("could not read the demo site: %v", err)
	}
	out := ai.mustCall(ctx, "gitea.repo_change_files", map[string]any{"owner": siteOrg, "repo": siteRepo,
		"body": map[string]any{"files": changes, "branch": "main", "message": "The demo site (" + marker + ")"}})
	c, _ := out["commit"].(map[string]any)
	sha, _ := c["sha"].(string)
	if len(sha) != 40 {
		t.Fatalf("gitea.repo_change_files did not say which commit it made: %v", out)
	}
	t.Logf("Pushed %d files to %s/%s as commit %s.", len(changes), siteOrg, siteRepo, sha)
	return sha
}

// statusOf is one commit status's state and description, from
// gitea.repo_get_combined_status_by_ref.
func statusOf(out map[string]any, context string) (string, string) {
	list, _ := out["statuses"].([]any)
	for _, x := range list {
		st, _ := x.(map[string]any)
		if c, _ := st["context"].(string); c == context {
			state, _ := st["status"].(string)
			if state == "" {
				state, _ = st["state"].(string)
			}
			desc, _ := st["description"].(string)
			return state, desc
		}
	}
	return "", ""
}

func orNone(s string) string {
	if s == "" {
		return "none yet"
	}
	return s
}

// waitPipeline follows the push the way docs/demo.md's prompt 4 does: the
// push reaches the gateway's build queue through the repository's webhook,
// builds.list shows the build of the pushed commit, and builds.wait
// follows it until it ends. The commit's status hatchyard/build must then
// be success.
func waitPipeline(ctx context.Context, t *testing.T, ai *aiClient, sha string) int64 {
	t.Helper()
	// 1. The queue takes the push.
	var id int64
	deadline := time.Now().Add(10 * time.Minute)
	for id == 0 {
		id = buildOf(ctx, ai, sha)
		if id != 0 {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("10 minutes after the push, the build queue had no build of commit %.12s: the gateway did not give yard/site its webhook, or Gitea's delivery did not reach the gateway.", sha)
		}
		sleep(ctx, 10*time.Second)
	}
	t.Logf("commit %.12s: build %d queued", sha, id)

	// 2. The build, with builds.wait.
	deadline = time.Now().Add(30 * time.Minute)
	for {
		_, out, err := ai.call(ctx, "builds.wait", map[string]any{"id": id, "timeout_seconds": 120})
		switch {
		case err != nil:
			t.Logf("builds.wait: %v", err)
		case out["state"] == "finished":
			t.Logf("build %d finished: %v: %v", id, out["result"], out["message"])
			if out["result"] != "succeeded" {
				tailText, _ := out["log_tail"].(string)
				t.Fatalf("The build of the pushed commit ended %v: %v. The end of its log:\n%s", out["result"], out["message"], redact(tailText))
			}
			_, st, err := ai.call(ctx, "gitea.repo_get_combined_status_by_ref", map[string]any{"owner": siteOrg, "repo": siteRepo, "ref": sha})
			if err != nil {
				t.Fatalf("could not read the commit's statuses: %v", err)
			}
			if s, why := statusOf(st, "hatchyard/build"); s != "success" {
				t.Fatalf("The build succeeded, but the commit's hatchyard/build status is %s (%s).", orNone(s), why)
			}
			return id
		default:
			t.Logf("build %d: %v, %v", id, out["phase"], out["message"])
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("30 minutes after it was queued, build %d had not finished. Its log is below.", id)
		}
	}
}

// buildOf is the newest build of a commit of the demo site, from
// builds.list, or 0.
func buildOf(ctx context.Context, ai *aiClient, sha string) int64 {
	_, out, err := ai.call(ctx, "builds.list", map[string]any{"repo": siteOrg + "/" + siteRepo})
	if err != nil {
		return 0
	}
	builds, _ := out["builds"].([]any)
	for _, b := range builds {
		m, _ := b.(map[string]any)
		if m["commit"] == sha {
			n, _ := m["id"].(float64)
			return int64(n)
		}
	}
	return 0
}

// logBuild logs the end of the newest build of the demo site, through the
// gateway as an AI reads it (builds.log). It never fails the test.
func logBuild(t *testing.T, ai *aiClient) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, out, err := ai.call(ctx, "builds.list", map[string]any{"repo": siteOrg + "/" + siteRepo, "limit": 1})
	builds, _ := out["builds"].([]any)
	if err != nil || len(builds) == 0 {
		t.Logf("---- the build queue has no build of %s/%s (%v).", siteOrg, siteRepo, err)
		return
	}
	b, _ := builds[0].(map[string]any)
	_, out, err = ai.call(ctx, "builds.log", map[string]any{"id": b["id"]})
	if err != nil {
		t.Logf("---- could not read the log of build %v: %v", b["id"], err)
		return
	}
	text, _ := out["log"].(string)
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > 80 {
		lines = lines[len(lines)-80:]
	}
	t.Logf("---- build %v (%v: %v), the last %d lines of its log:\n%s", b["id"], b["state"], b["message"], len(lines), redact(strings.Join(lines, "\n")))
}

// logScan logs the scan part of the build's log, as the demo's prompt 5
// asks. The build passed, so the policy let it through.
func logScan(ctx context.Context, t *testing.T, ai *aiClient, id int64) {
	t.Helper()
	out := ai.mustCall(ctx, "builds.log", map[string]any{"id": id})
	text, _ := out["log"].(string)
	_, scan, ok := strings.Cut(text, "== trivy ==")
	if !ok {
		t.Fatalf("build %d's log has no scan (no == trivy == part)", id)
	}
	if len(scan) > 400 {
		scan = scan[:400] + "…"
	}
	t.Logf("the scan of build %d: %s", id, redact(scan))
}

// waitDeploy is the demo's prompt 6: argocd.deploy_and_wait until the
// application is Healthy and Synced, running the pushed commit.
func waitDeploy(ctx context.Context, t *testing.T, ai *aiClient, sha string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Minute)
	for {
		out := ai.mustCall(ctx, "argocd.deploy_and_wait", map[string]any{"name": siteApp, "timeout_seconds": 120})
		if out["state"] == "healthy" {
			t.Logf("argocd.deploy_and_wait: %v", out["message"])
			break
		}
		t.Logf("argocd.deploy_and_wait: %v, health %v, sync %v", out["state"], out["health"], out["sync"])
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("ArgoCD did not report %s Healthy and Synced within 10 minutes of the build.", siteApp)
		}
	}
	waitFor(ctx, t, 3*time.Minute, "ArgoCD to run the pushed commit", func() error {
		_, out, err := ai.call(ctx, "argocd.app_get", map[string]any{"name": siteApp})
		if err != nil {
			return err
		}
		meta, _ := out["metadata"].(map[string]any)
		notes, _ := meta["annotations"].(map[string]any)
		if got, _ := notes["hatchyard.dev/deployed-sha"].(string); got != sha {
			return fmt.Errorf("the application runs commit %q, not the pushed %s", got, sha)
		}
		return nil
	})
}

// logApp logs why an ArgoCD application is not well: its conditions, the
// last operation and each resource that is not Healthy. It never fails the
// test.
func logApp(t *testing.T, ai *aiClient, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, out, err := ai.call(ctx, "argocd.app_get", map[string]any{"name": name})
	if err != nil {
		t.Logf("---- could not read the application %s: %v", name, err)
		return
	}
	status, _ := out["status"].(map[string]any)
	health, _ := status["health"].(map[string]any)
	syncSt, _ := status["sync"].(map[string]any)
	t.Logf("---- application %s: health %v, sync %v at %.12v", name, health["status"], syncSt["status"], syncSt["revision"])
	spec, _ := out["spec"].(map[string]any)
	if src, _ := spec["source"].(map[string]any); src != nil {
		kz, _ := src["kustomize"].(map[string]any)
		t.Logf("source: %v, path %v, revision %v, image overrides %v", redact(fmt.Sprint(src["repoURL"])), src["path"], src["targetRevision"], kz["images"])
	}
	if sum, _ := status["summary"].(map[string]any); sum != nil {
		t.Logf("images ArgoCD saw: %v", sum["images"])
	}
	if conds, _ := status["conditions"].([]any); len(conds) > 0 {
		for _, c := range conds {
			m, _ := c.(map[string]any)
			t.Logf("condition %v: %v", m["type"], redact(fmt.Sprint(m["message"])))
		}
	}
	if op, _ := status["operationState"].(map[string]any); op != nil {
		by := "by hand"
		if o, _ := op["operation"].(map[string]any); o != nil {
			if in, _ := o["initiatedBy"].(map[string]any); in != nil && in["automated"] == true {
				by = "by automatic sync"
			}
		}
		res, _ := op["syncResult"].(map[string]any)
		t.Logf("last operation: %v (%s, started %v, revision %.12v): %v", op["phase"], by, op["startedAt"], res["revision"], redact(fmt.Sprint(op["message"])))
	}
	res, _ := status["resources"].([]any)
	for _, r := range res {
		m, _ := r.(map[string]any)
		h, _ := m["health"].(map[string]any)
		if (h != nil && h["status"] != "Healthy") || (m["status"] != nil && m["status"] != "Synced") {
			t.Logf("resource %v/%v: sync %v, health %v %v", m["kind"], m["name"], m["status"], h["status"], redact(fmt.Sprint(h["message"])))
		}
	}
}

// checkSite is the demo's step 7: the site answers over HTTPS with the
// page that was pushed.
func checkSite(ctx context.Context, t *testing.T, caFile, marker string) {
	t.Helper()
	hc := testHTTP(t, caFile, 20*time.Second)
	url := "https://" + cluster.DemoHost(domain) + "/"
	waitFor(ctx, t, 3*time.Minute, url+" to show the pushed page", func() error {
		code, body, err := httpsGet(ctx, hc, url)
		if err != nil {
			return err
		}
		if code != http.StatusOK {
			return fmt.Errorf("it answers %d", code)
		}
		if !strings.Contains(body, marker) {
			return fmt.Errorf("it answers, but without %q (an older version?)", marker)
		}
		return nil
	})
	t.Logf("%s answers with the pushed page.", url)
}
