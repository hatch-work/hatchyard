//go:build live

package livetest

import (
	"encoding/base64"
	"fmt"
	"path"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// switchLimit is how long a new version may take to go live once its build
// has passed. A blue/green switch needs a minute or two; a release that
// waits on the namespace quota (an old version kept for minutes, a third
// copy refused "exceeded quota") takes far longer, and fails here.
const switchLimit = 3 * time.Minute

// releaseBackToBack releases the web app's exposed component twice, the
// second push as soon as the first version is live, as a person shipping
// two fixes in a row does. The namespace quota has room for two copies of
// a blue/green component (the live one and the next); each release must
// go live within switchLimit of its build, and no pod in the namespace may
// have been refused by the quota.
func (r *tmplRun) releaseBackToBack(ai *aiClient, p *templates.Plan) {
	t, ctx := r.t, r.ctx
	t.Helper()
	if ai == nil || p == nil {
		t.Fatal("The web app was not installed, so it cannot be released again.")
	}
	var b *templates.BuildStep
	var d *templates.DeployStep
	for _, st := range p.Steps {
		if st.Kind == templates.StepBuild && b == nil {
			b = st.Build
		}
	}
	if b == nil {
		t.Fatal("The plan has no build step.")
	}
	for _, st := range p.Steps {
		if st.Kind == templates.StepDeploy && st.Deploy.Component == b.Component {
			d = st.Deploy
		}
	}
	if d == nil {
		t.Fatalf("The plan has no ArgoCD application for %s.", b.Component)
	}
	owner, repo, _ := strings.Cut(b.Repo, "/")
	file := path.Join(d.Path, "rollout.yaml")
	for i := 1; i <= 2; i++ {
		sha := r.pushRelease(ai, owner, repo, file, i)
		r.waitRelease(ai, owner, repo, b.Component, d.App, sha, i)
	}
	evs, err := r.kube.CoreV1().Events(d.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("could not read the events of %s: %v", d.Namespace, err)
	}
	for _, ev := range evs.Items {
		if strings.Contains(ev.Message, "exceeded quota") {
			t.Fatalf("The namespace quota refused a pod of %s during a release, so the release waited: %s %s: %s. "+
				"The Rollout keeps an old version longer than the quota has room for.", d.Namespace, ev.InvolvedObject.Kind, ev.InvolvedObject.Name, truncate(ev.Message, 400))
		}
	}
}

// pushRelease changes the pod template of the component's Rollout (an
// annotation), so ArgoCD starts a new version whatever image the build
// makes, and returns the commit.
func (r *tmplRun) pushRelease(ai *aiClient, owner, repo, file string, n int) string {
	t, ctx := r.t, r.ctx
	t.Helper()
	_, cur, err := ai.call(ctx, "gitea.repo_get_contents", map[string]any{"owner": owner, "repo": repo, "filepath": file, "ref": "main"})
	if err != nil {
		t.Fatalf("could not read %s from %s/%s: %v", file, owner, repo, err)
	}
	enc, _ := cur["content"].(string)
	fileSHA, _ := cur["sha"].(string)
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(enc, "\n", ""))
	if err != nil || fileSHA == "" {
		t.Fatalf("Gitea did not give %s's content and sha: %v", file, err)
	}
	var ro map[string]any
	if err := yaml.Unmarshal(raw, &ro); err != nil {
		t.Fatalf("%s is not YAML: %v", file, err)
	}
	spec, _ := ro["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	meta, _ := tmpl["metadata"].(map[string]any)
	if meta == nil {
		t.Fatalf("%s has no pod template metadata", file)
	}
	notes, _ := meta["annotations"].(map[string]any)
	if notes == nil {
		notes = map[string]any{}
	}
	notes["hatchyard.dev/live-release"] = fmt.Sprint(n)
	meta["annotations"] = notes
	out, err := yaml.Marshal(ro)
	if err != nil {
		t.Fatal(err)
	}
	_, res, err := ai.call(ctx, "gitea.repo_update_file", map[string]any{"owner": owner, "repo": repo, "filepath": file,
		"body": map[string]any{"content": base64.StdEncoding.EncodeToString(out), "sha": fileSHA, "branch": "main",
			"message": fmt.Sprintf("Release %d (live test)", n)}})
	if err != nil {
		t.Fatalf("Gitea did not take release %d: %v", n, err)
	}
	c, _ := res["commit"].(map[string]any)
	sha, _ := c["sha"].(string)
	if len(sha) != 40 {
		t.Fatalf("Gitea took release %d but did not say which commit it made: %s", n, truncate(fmt.Sprint(res), 300))
	}
	t.Logf("Pushed release %d of %s/%s as %s.", n, owner, repo, sha[:12])
	return sha
}

// waitRelease waits for the commit's build to pass (within buildLimit),
// then for ArgoCD to run it, Healthy and Synced, within switchLimit.
func (r *tmplRun) waitRelease(ai *aiClient, owner, repo, component, app, sha string, n int) {
	t, ctx := r.t, r.ctx
	t.Helper()
	last := ""
	waitFor(ctx, t, buildLimit, fmt.Sprintf("the build of release %d of %s", n, component), func() error {
		sleep(ctx, 7*time.Second)
		_, out, err := ai.call(ctx, "gitea.repo_get_combined_status_by_ref", map[string]any{"owner": owner, "repo": repo, "ref": sha})
		if err != nil {
			return err
		}
		build, why := commitStatus(out, "hatchyard/build-"+component)
		if build == "" {
			build, why = commitStatus(out, "hatchyard/build")
		}
		if build+why != last {
			last = build + why
			t.Logf("  build of release %d: %s %s", n, build, why)
		}
		switch build {
		case "failure", "error":
			t.Fatalf("The build of release %d of %s/%s failed: %s", n, owner, repo, why)
		case "success":
			return nil
		}
		return fmt.Errorf("the build is %q", build)
	})
	built := time.Now()
	state := ""
	deadline := built.Add(switchLimit)
	for {
		_, out, err := ai.call(ctx, "argocd.app_get", map[string]any{"name": app})
		if err == nil {
			meta, _ := out["metadata"].(map[string]any)
			notes, _ := meta["annotations"].(map[string]any)
			status, _ := out["status"].(map[string]any)
			health, _ := status["health"].(map[string]any)
			syncSt, _ := status["sync"].(map[string]any)
			h, _ := health["status"].(string)
			sy, _ := syncSt["status"].(string)
			deployed, _ := notes["hatchyard.dev/deployed-sha"].(string)
			if deployed == sha && h == "Healthy" && sy == "Synced" {
				t.Logf("Release %d of %s went live %s after its build.", n, component, time.Since(built).Round(time.Second))
				return
			}
			state = fmt.Sprintf("ArgoCD runs %.12s, %s and %s", deployed, h, sy)
		} else {
			state = err.Error()
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("Release %d of %s was built but not live %s later (%s). A switch takes a minute or two; "+
				"a release that waits this long is usually refused by the namespace quota while an old version is still kept.", n, component, switchLimit, state)
		}
		sleep(ctx, 5*time.Second)
	}
}
