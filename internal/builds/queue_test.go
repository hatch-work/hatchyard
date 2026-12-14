package builds

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/hatch-work/hatchyard/internal/engine/build"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The whole way: a signed push webhook queues a build; the worker plans it,
// runs the hardened build Job (same pod spec as the engine's builds, cloned
// from the in-cluster Gitea), the scan Job, then hands the image to ArgoCD
// and sets the commit status. No token is in the stored log.
func TestWebhookToDeploy(t *testing.T) {
	h := newHarness(t)
	h.start(h.svc)
	rec := h.deliver(h.svc.Handler(), "/hooks/builds/yard/site", h.secretFor("yard/site"), "push", push("refs/heads/main", testCommit))
	if rec.Code != 202 || !strings.Contains(rec.Body.String(), `"build"`) {
		t.Fatalf("webhook %d %s", rec.Code, rec.Body)
	}
	var out struct{ Build int64 }
	json.Unmarshal(rec.Body.Bytes(), &out)
	if state := h.waitFinal(out.Build); state != model.BuildSucceeded {
		b, _ := h.st.GetBuild(out.Build)
		t.Fatalf("state %s: %+v", state, b)
	}
	b, _ := h.st.GetBuild(out.Build)
	if b.Digest != testDigest || b.App != "yard-site" || b.Image != "registry.registry.svc.cluster.local:5000/yard/site:"+testCommit || b.Trigger != model.TriggerPush {
		t.Fatalf("build %+v", b)
	}

	// The build Job: the engine's hardened spec, for this commit only.
	builds := h.kc.jobsOfRole("image-build")
	if len(builds) != 1 {
		t.Fatalf("%d build jobs", len(builds))
	}
	j := builds[0]
	want := build.Job(mustValidate(t), j.Name, true)
	gotSpec, _ := json.Marshal(j.Spec.Template.Spec)
	wantSpec, _ := json.Marshal(want.Spec.Template.Spec)
	if string(gotSpec) != string(wantSpec) {
		t.Fatalf("the build pod is not the engine's spec:\n%s\n%s", gotSpec, wantSpec)
	}
	if j.Spec.Template.Labels[build.LabelGit] != "gitea" || *j.Spec.TTLSecondsAfterFinished <= 0 || *j.Spec.BackoffLimit != 0 {
		t.Fatalf("job %+v", j.ObjectMeta)
	}
	ps := j.Spec.Template.Spec
	if *ps.AutomountServiceAccountToken || ps.InitContainers[0].Image != build.GitImage || ps.Containers[0].Image != build.KanikoImage {
		t.Fatal("pod spec differs")
	}
	scans := h.kc.jobsOfRole("image-scan")
	if len(scans) != 1 || !strings.HasSuffix(scans[0].Spec.Template.Spec.Containers[0].Command[len(scans[0].Spec.Template.Spec.Containers[0].Command)-1], "/yard/site@"+testDigest) ||
		scans[0].Spec.Template.Spec.Containers[0].Image != build.TrivyImage {
		t.Fatalf("scan jobs %+v", scans)
	}
	// Tokens: push for the build, pull for the scan, both for yard/site only.
	if strings.Join(h.gw.minted, " ") != "yard/site:pull,push yard/site:pull" {
		t.Fatalf("minted %v", h.gw.minted)
	}
	// Every Job is deleted afterwards.
	if left, _ := h.kc.c.BatchV1().Jobs(build.Namespace).List(context.Background(), metav1.ListOptions{}); len(left.Items) != 0 {
		t.Fatalf("%d jobs left", len(left.Items))
	}

	// The build moved nothing: the push opened a change, which has the
	// image by digest and waits for approval (the pusher is not known).
	if len(h.api.patches) != 0 || h.api.syncs != 0 {
		t.Fatalf("the build deployed: patches %v syncs %d", h.api.patches, h.api.syncs)
	}
	ch := h.onlyChange()
	if ch.Kind != model.ChangeKindCode || ch.Commit != testCommit || ch.State != model.ChangeWaitingApproval || len(ch.Candidates) != 1 ||
		ch.Candidates[0].Digest != testDigest || ch.Candidates[0].Image != "registry.registry.svc.cluster.local:5000/yard/site" {
		t.Fatalf("change %+v", ch)
	}
	// Approved, the change puts it live: the image override for this image
	// only, pinned to the commit, marked with the change, and a sync.
	h.goLive(ch.Number)
	if len(h.api.patches) != 1 || h.api.syncs != 1 {
		t.Fatalf("patches %v syncs %d", h.api.patches, h.api.syncs)
	}
	p, _ := json.Marshal(h.api.patches[0])
	for _, s := range []string{`"hatchyard.dev/deployed-sha":"` + testCommit, `"hatchyard.dev/rolled-back-from":null`, `"other=other@sha256:1"`,
		`"targetRevision":"` + testCommit, `"hatchyard.dev/change":"` + itoa(ch.Number) + `"`,
		`"registry.registry.svc.cluster.local:5000/yard/site=registry.registry.svc.cluster.local:5000/yard/site@` + testDigest} {
		if !strings.Contains(string(p), s) {
			t.Fatalf("patch %s lacks %s", p, s)
		}
	}
	if strings.Contains(string(p), "=old") {
		t.Fatalf("the old override stayed: %s", p)
	}
	st := h.statuses()
	if len(st) != 2 || st[0]["state"] != "pending" || st[1]["state"] != "success" || st[1]["context"] != "hatchyard/build" || st[1]["sha"] != testCommit {
		t.Fatalf("statuses %v", st)
	}
	// The tokens the queue used went to their own APIs only.
	for _, a := range h.api.auth {
		if strings.Contains(a, "/applications/") && !strings.HasSuffix(a, "Bearer argo-ci-token-value") ||
			strings.Contains(a, "/statuses/") && !strings.HasSuffix(a, "token gitea-ci-token-value") ||
			strings.Contains(a, "/raw/") && !strings.HasSuffix(a, "token "+gitToken) {
			t.Errorf("request %s", a)
		}
	}
	log, _ := h.st.BuildLog(b.ID)
	if !strings.Contains(log, "== kaniko ==") || !strings.Contains(log, "== trivy ==") || strings.Contains(log, gitToken) || strings.Contains(log, "eyJ") {
		t.Fatalf("log %q", log)
	}
	if len(h.gw.calls) != 1 || h.gw.calls[0].Tool != "builds.webhook" {
		t.Fatalf("audit %+v", h.gw.calls)
	}
}

func mustValidate(t *testing.T) build.Request {
	r, err := build.Validate(build.Request{Repo: build.GiteaCloneBase + "/yard/site.git", Ref: testCommit, ContextDir: ".", Dockerfile: "Dockerfile",
		Image: "registry.registry.svc.cluster.local:5000/yard/site:" + testCommit, Timeout: build.DefaultTimeout,
		GitToken: gitToken, GitTokenHost: "gitea-http.gitea.svc.cluster.local", GitUser: "hatchyard-deploy", Internal: true})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Deliveries that must not build: a wrong signature, another repository's
// secret, a body naming another repository, other branches and events,
// a branch delete, and any push where Jenkins is installed.
func TestWebhookRefuses(t *testing.T) {
	h := newHarness(t)
	good := h.secretFor("yard/site")
	main := push("refs/heads/main", testCommit)
	cases := []struct {
		name, path, secret, event string
		payload                   any
		code                      int
		ignored                   string
	}{
		{"wrong secret", "/hooks/builds/yard/site", "nope", "push", main, 401, ""},
		{"other repo's secret", "/hooks/builds/yard/site", h.secretFor("yard/other"), "push", main, 401, ""},
		{"body names another repo", "/hooks/builds/yard/other", h.secretFor("yard/other"), "push", main, 400, ""},
		{"unwatched org", "/hooks/builds/elsewhere/site", h.secretFor("elsewhere/site"), "push", main, 403, "is a personal repository"},
		{"branch", "/hooks/builds/yard/site", good, "push", push("refs/heads/feature", testCommit), 202, "only pushes to main or master build"},
		{"tag", "/hooks/builds/yard/site", good, "push", push("refs/tags/v1", testCommit), 202, "only pushes to main or master build"},
		{"delete", "/hooks/builds/yard/site", good, "push", push("refs/heads/main", strings.Repeat("0", 40)), 202, "the push deleted the branch"},
		{"other event", "/hooks/builds/yard/site", good, "issues", main, 202, "only push events build"},
	}
	for _, c := range cases {
		rec := h.deliver(h.svc.Handler(), c.path, c.secret, c.event, c.payload)
		if rec.Code != c.code || (c.ignored != "" && !strings.Contains(rec.Body.String(), c.ignored)) {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
	}
	h.gw.bundles["jenkins"] = true
	if rec := h.deliver(h.svc.Handler(), "/hooks/builds/yard/site", good, "push", main); !strings.Contains(rec.Body.String(), "Jenkins builds pushes") {
		t.Errorf("with jenkins: %s", rec.Body)
	}
	if list, _ := h.st.ListBuilds("", 10); len(list) != 0 {
		t.Fatalf("queued %+v", list)
	}
}

// A file that cannot be used turns the commit red with the reason, and
// nothing is built.
func TestBadPipelineFile(t *testing.T) {
	h := newHarness(t)
	h.api.pipeline = "app: someone-else\n"
	h.start(h.svc)
	id, why := h.svc.queuePush(context.Background(), "yard/site", "refs/heads/main", testCommit)
	if why != "" {
		t.Fatal(why)
	}
	if h.waitFinal(id) != model.BuildFailed {
		t.Fatal("built")
	}
	st := h.statuses()
	if len(st) != 1 || st[0]["state"] != "failure" || !strings.Contains(st[0]["description"], "app is not configurable") {
		t.Fatalf("statuses %v", st)
	}
	if len(h.kc.jobsOfRole("image-build")) != 0 {
		t.Fatal("a Job ran")
	}
}

// Components: one build each, each with its own status, and the summary.
func TestComponents(t *testing.T) {
	h := newHarness(t)
	h.api.pipeline = "components:\n  - name: web\n    context: web\n  - name: api\n    context: api\n"
	h.start(h.svc)
	id, _ := h.svc.queuePush(context.Background(), "yard/site", "refs/heads/main", testCommit)
	h.waitFinal(id)
	all, _ := h.st.BuildsForCommit("yard/site", testCommit)
	if len(all) != 2 || all[0].Component != "web" || all[1].Component != "api" || all[1].Image != "registry.registry.svc.cluster.local:5000/yard/site--c-api:"+testCommit {
		t.Fatalf("builds %+v", all)
	}
	h.waitFinal(all[1].ID)
	for _, b := range all {
		b, _ = h.st.GetBuild(b.ID)
		if b.State != model.BuildSucceeded || b.Message != BuiltMessage {
			t.Fatalf("%s: %s %s", b.Component, b.State, b.Message)
		}
	}
	// One change for the commit, with both images, once both ended.
	if ch := h.onlyChange(); len(ch.Candidates) != 2 || ch.State != model.ChangeWaitingApproval {
		t.Fatalf("change %+v", ch)
	}
	contexts := map[string]bool{}
	for _, s := range h.statuses() {
		contexts[s["context"]] = true
	}
	if !contexts["hatchyard/build-web"] || !contexts["hatchyard/build-api"] || !contexts["hatchyard/build"] {
		t.Fatalf("statuses %v", h.statuses())
	}
	if last := h.statuses()[len(h.statuses())-1]; last["context"] != "hatchyard/build" || last["state"] != "success" {
		t.Fatalf("summary %v", last)
	}
}

// A scan the policy blocks (critical, an opt-in) does not deploy and says
// why.
func TestScanBlocks(t *testing.T) {
	h := newHarness(t)
	h.svc.cfg.BlockOn = "critical"
	h.kc.ends["image-scan"] = jobEnd{summary: criticalScan}
	h.start(h.svc)
	id, _ := h.svc.queuePush(context.Background(), "yard/site", "refs/heads/main", testCommit)
	if h.waitFinal(id) != model.BuildFailed {
		t.Fatal("not failed")
	}
	b, _ := h.st.GetBuild(id)
	if !strings.Contains(b.Message, "policy blocks") || len(h.api.patches) != 0 {
		t.Fatalf("%s, %d patches", b.Message, len(h.api.patches))
	}
	if st := h.statuses(); st[len(st)-1]["state"] != "failure" {
		t.Fatalf("statuses %v", st)
	}
}

// A push that changes only the manifests deploys nothing by itself: the
// application stays pinned to the commit it runs until the push's change
// goes live (the build gives the change its image; the change decides).
func TestPushChangesNothingWithoutItsChange(t *testing.T) {
	h := newHarness(t)
	h.api.app = siteApp(newer)
	h.start(h.svc)
	id, _ := h.svc.queuePush(context.Background(), "yard/site", "refs/heads/main", testCommit)
	if h.waitFinal(id) != model.BuildSucceeded {
		t.Fatal("failed")
	}
	if len(h.api.patches) != 0 || h.api.syncs != 0 {
		t.Fatalf("a push moved the application: %v", h.api.patches)
	}
	ch := h.onlyChange()
	if ch.State != model.ChangeWaitingApproval || ch.RequestedBy.Role != model.ChangeRequesterUnknown {
		t.Fatalf("change %+v", ch)
	}
}

// A release refuses an application that is not this repository's.
func TestReleaseRefusesForeignApp(t *testing.T) {
	h := newHarness(t)
	app := siteApp("")
	app["metadata"].(map[string]any)["annotations"] = map[string]string{"hatchyard.dev/source-repo": "yard/other"}
	h.api.app = app
	err := h.svc.ReleaseImage(context.Background(), model.ReleaseImage{App: "yard-site", Repo: "yard/site", Commit: testCommit,
		Image: "registry.registry.svc.cluster.local:5000/yard/site", Digest: testDigest, Change: 1})
	if err == nil || !strings.Contains(err.Error(), "is not yard/site's") || len(h.api.patches) != 0 {
		t.Fatalf("%v %v", err, h.api.patches)
	}
}

// No build starts until the installer has made the namespace's policies.
func TestRefusesUnpreparedNamespace(t *testing.T) {
	h := newHarness(t)
	h.kc.c.NetworkingV1().NetworkPolicies(build.Namespace).Delete(context.Background(), build.GiteaPolicyName, metav1.DeleteOptions{})
	h.start(h.svc)
	id, _ := h.svc.queuePush(context.Background(), "yard/site", "refs/heads/main", testCommit)
	h.waitFinal(id)
	if b, _ := h.st.GetBuild(id); !strings.Contains(b.Message, "hatchyard upgrade") || len(h.kc.jobsOfRole("image-build")) != 0 {
		t.Fatalf("%+v", b)
	}
}

// A gateway restart in the middle of a build: the next start follows the
// same Job to its end, and starts no second one.
func TestRestartResumes(t *testing.T) {
	h := newHarness(t)
	h.kc.ends["image-build"] = jobEnd{hold: true}
	stop := h.start(h.svc)
	id, _ := h.svc.queuePush(context.Background(), "yard/site", "refs/heads/main", testCommit)
	var job string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if b, _ := h.st.GetBuild(id); b.Job != "" && h.kc.job(b.Job) != nil {
			job = b.Job
			break
		}
	}
	if job == "" {
		t.Fatal("the build Job did not start")
	}
	stop()
	if b, _ := h.st.GetBuild(id); b.State != model.BuildRunning {
		t.Fatalf("stopping the gateway ended the build: %+v", b)
	}
	// The Job ends while the gateway is down.
	j, _ := h.kc.c.BatchV1().Jobs(build.Namespace).Get(context.Background(), job, metav1.GetOptions{})
	h.kc.c.CoreV1().Pods(build.Namespace).Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: job + "-pod", Namespace: build.Namespace,
		Labels: map[string]string{"hatchyard.dev/build": job}}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "kaniko",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: testDigest}}}}}}, metav1.CreateOptions{})
	j.Status.Conditions = append(j.Status.Conditions, completeCond())
	h.kc.c.BatchV1().Jobs(build.Namespace).UpdateStatus(context.Background(), j, metav1.UpdateOptions{})

	h.start(h.newService())
	if h.waitFinal(id) != model.BuildSucceeded {
		b, _ := h.st.GetBuild(id)
		t.Fatalf("%+v", b)
	}
	if n := len(h.kc.jobsOfRole("image-build")); n != 1 {
		t.Fatalf("%d build jobs after the restart", n)
	}
}

// A Job that vanished while the gateway was down is started again, as a
// new attempt; after maxAttempts the build fails.
func TestRestartMissingJobRetries(t *testing.T) {
	h := newHarness(t)
	id, _ := h.st.InsertBuild(model.Build{Repo: "yard/site", Commit: testCommit, Ref: "refs/heads/main", Trigger: model.TriggerPush})
	h.st.ClaimBuild()
	h.st.PlanBuild(id, "", "Dockerfile", ".", "registry.registry.svc.cluster.local:5000/yard/site:"+testCommit, "yard-site")
	h.st.SetBuildPhase(id, model.PhaseBuild, "qb-1-build-1", true)
	h.start(h.svc)
	if h.waitFinal(id) != model.BuildSucceeded {
		t.Fatal("not resumed")
	}
	if b, _ := h.st.GetBuild(id); b.Attempts != 3 { // build 2 and scan 1, counted together
		t.Fatalf("attempts %d", b.Attempts)
	}

	h2 := newHarness(t)
	id2, _ := h2.st.InsertBuild(model.Build{Repo: "yard/site", Commit: testCommit, Ref: "refs/heads/main", Trigger: model.TriggerPush})
	h2.st.ClaimBuild()
	h2.st.PlanBuild(id2, "", "Dockerfile", ".", "registry.registry.svc.cluster.local:5000/yard/site:"+testCommit, "yard-site")
	for i := 0; i < maxAttempts; i++ {
		h2.st.SetBuildPhase(id2, model.PhaseBuild, "qb-x", true)
	}
	h2.start(h2.svc)
	h2.waitFinal(id2)
	if b, _ := h2.st.GetBuild(id2); b.State != model.BuildFailed || !strings.Contains(b.Message, "started 3 times") {
		t.Fatalf("%+v", b)
	}
}

// The tools: start, wait (running, then finished), cancel of a running
// build deletes its Job; list, get and log read the store.
func TestTools(t *testing.T) {
	h := newHarness(t)
	h.kc.ends["image-build"] = jobEnd{hold: true}
	h.start(h.svc)
	ctx := gateway.WithKey(context.Background(), gateway.Key{Name: "claude"})
	out, err := h.svc.toolStart(ctx, json.RawMessage(`{"repo":"yard/site"}`))
	if err != nil {
		t.Fatal(err)
	}
	var started struct {
		ID     int64
		Commit string
	}
	json.Unmarshal(out, &started)
	if started.Commit != testCommit {
		t.Fatalf("start %s", out)
	}
	out, _ = h.svc.toolWait(ctx, json.RawMessage(`{"id":`+itoa(started.ID)+`,"timeout_seconds":1}`))
	if !strings.Contains(string(out), `"hint":"call builds.wait again with the same id"`) {
		t.Fatalf("wait %s", out)
	}
	// The build is running, held in its build Job (the fake never ends
	// it), before it is cancelled: wait for the Job, not for time.
	for deadline := time.Now().Add(5 * time.Second); len(h.kc.jobsOfRole("image-build")) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the build Job did not start")
		}
	}
	out, _ = h.svc.toolCancel(ctx, json.RawMessage(`{"id":`+itoa(started.ID)+`}`))
	if !strings.Contains(string(out), "stops within seconds") {
		t.Fatalf("cancel %s", out)
	}
	out, _ = h.svc.toolWait(ctx, json.RawMessage(`{"id":`+itoa(started.ID)+`,"timeout_seconds":10}`))
	if !strings.Contains(string(out), `"result":"cancelled"`) || !strings.Contains(string(out), "by claude") {
		t.Fatalf("wait after cancel %s", out)
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		left, _ := h.kc.c.BatchV1().Jobs(build.Namespace).List(context.Background(), metav1.ListOptions{})
		if len(left.Items) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the cancelled build's Job was not deleted")
		}
	}
	if st := h.statuses(); st[len(st)-1]["state"] != "error" {
		t.Fatalf("statuses %v", st)
	}
	out, _ = h.svc.toolList(ctx, json.RawMessage(`{"repo":"yard/site"}`))
	if !strings.Contains(string(out), `"requested_by":"claude"`) {
		t.Fatalf("list %s", out)
	}
	if _, err := h.svc.toolGet(ctx, json.RawMessage(`{"id":`+itoa(started.ID)+`}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.toolLog(ctx, json.RawMessage(`{"id":999}`)); err == nil {
		t.Fatal("log of no build")
	}
	for _, bad := range []string{`{"repo":"elsewhere/site"}`, `{"repo":"yard/site","commit":"main"}`, `{"repo":"yard/site","dockerfile":"../x"}`, `{"repo":"x"}`} {
		if _, err := h.svc.toolStart(ctx, json.RawMessage(bad)); err == nil {
			t.Errorf("start %s accepted", bad)
		}
	}
	// Grants: read and build, every tool in one.
	b := h.svc.Bundle()
	if len(b.Scopes["read"])+len(b.Scopes["build"]) != len(b.Tools) {
		t.Fatalf("scopes %v", b.Scopes)
	}
}

// The hook keeper gives each repository its webhook once, with its own
// secret, and builds a repository that never built.
func TestHookKeeper(t *testing.T) {
	h := newHarness(t)
	h.svc.hooked = map[string]time.Time{}
	if err := h.svc.syncHooks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.syncHooks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.api.hooks) != 1 {
		t.Fatalf("hooks %v", h.api.hooks)
	}
	cfg := h.api.hooks[0]["config"].(map[string]any)
	if cfg["url"] != "http://hatchyard.hatchyard.svc.cluster.local/hooks/builds/yard/site" || cfg["secret"] != h.secretFor("yard/site") || cfg["secret"] == h.secretFor("yard/other") {
		t.Fatalf("hook %v", cfg)
	}
	list, _ := h.st.ListBuilds("yard/site", 10)
	if len(list) != 1 || list[0].Commit != testCommit {
		t.Fatalf("first build %+v", list)
	}
	// Where Jenkins is installed the keeper still keeps the hooks: every
	// push opens its change, whoever builds it.
	h.gw.bundles["jenkins"] = true
	h.svc.hooked = map[string]time.Time{}
	h.api.hooks = nil
	if err := h.svc.syncHooks(context.Background()); err != nil || len(h.api.hooks) != 1 {
		t.Fatalf("hooks beside Jenkins: %v %v", err, h.api.hooks)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func completeCond() batchv1.JobCondition {
	return batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
}

// A repository listed empty whose first push lands before its webhook is
// made still gets its first build: the keeper looks at it again once the
// webhook is there.
func TestHookKeeperBuildsAPushMadeBeforeItsWebhook(t *testing.T) {
	h := newHarness(t)
	h.svc.hooked = map[string]time.Time{}
	h.api.listEmpty = true // the list was read before the push
	if err := h.svc.syncHooks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.api.hooks) != 1 {
		t.Fatalf("hooks %v", h.api.hooks)
	}
	list, _ := h.st.ListBuilds("yard/site", 10)
	if len(list) != 1 || list[0].Commit != testCommit {
		t.Fatalf("first build %+v", list)
	}
}

// A repository made through gitea.create_org_repo gets its webhook at
// once, not at the keeper's next round (an hour here). Other tools do not
// wake the keeper.
func TestCreateOrgRepoGivesTheWebhookAtOnce(t *testing.T) {
	h := newHarness(t)
	h.svc.hookMu.Lock()
	h.svc.hooked = map[string]time.Time{}
	h.svc.hookMu.Unlock()
	h.api.mu.Lock()
	h.api.listEmpty = true
	h.api.mu.Unlock()
	hooks := func() int {
		h.api.mu.Lock()
		defer h.api.mu.Unlock()
		return len(h.api.hooks)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.svc.keepHooks(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	// The keeper's first round, when it starts.
	waitFor("the keeper's first round made no webhook", func() bool { return hooks() == 1 })
	// The round marks the repository as hooked only after it made the
	// webhook: wait for that too, or forget below can run in between and
	// the round's mark, landing after it, hides the new repository.
	waitFor("the keeper's first round did not finish", func() bool {
		h.svc.hookMu.Lock()
		defer h.svc.hookMu.Unlock()
		return len(h.svc.hooked) == 1
	})

	// The repository is made again, with no webhook: as if new.
	forget := func() {
		h.api.mu.Lock()
		h.api.hooks = nil
		h.api.mu.Unlock()
		h.svc.hookMu.Lock()
		h.svc.hooked = map[string]time.Time{}
		h.svc.hookMu.Unlock()
	}
	forget()
	h.svc.ToolDone("gitea.repo_get")
	time.Sleep(100 * time.Millisecond)
	if hooks() != 0 {
		t.Fatal("a tool that makes no repository woke the keeper")
	}
	h.svc.ToolDone("gitea.create_org_repo")
	waitFor("gitea.create_org_repo did not give the repository its webhook at once", func() bool { return hooks() == 1 })
}
