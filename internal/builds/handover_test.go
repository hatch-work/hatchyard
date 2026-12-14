package builds

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// unreachable is ArgoCD's refusal of a change while its repo server cannot
// reach the application's repository (here: it does not trust the
// certificate yet). The cause is at the very end.
const unreachable = `application spec for yard-site is invalid: InvalidSpecError: repository not accessible: repositories not accessible: ` +
	`&Repository{Repo: "https://gitea.example.com/yard/site.git", Type: "", Name: "", Project: ""}: repo client error while testing repository: ` +
	`rpc error: code = Unknown desc = error testing repository connectivity: Get "https://gitea.example.com/yard/site.git/info/refs?service=git-upload-pack": ` +
	`tls: failed to verify certificate: x509: certificate signed by unknown authority`

// release puts the test commit's image live on yard-site as change 7.
func (h *harness) release() error {
	h.t.Helper()
	return h.svc.ReleaseImage(context.Background(), model.ReleaseImage{App: "yard-site", Repo: "yard/site", Commit: testCommit,
		Image: "registry.registry.svc.cluster.local:5000/yard/site", Digest: testDigest, Change: 7})
}

// ArgoCD refuses the image while it cannot reach the repository; the
// release tries again and succeeds once it can.
func TestReleaseWaitsForRepository(t *testing.T) {
	h := newHarness(t)
	h.api.refuse, h.api.refusal = 2, unreachable
	err := h.release()
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	if err != nil || h.api.patchTries != 3 || len(h.api.patches) != 1 || h.api.syncs != 1 {
		t.Fatalf("tries %d patches %d syncs %d: %v", h.api.patchTries, len(h.api.patches), h.api.syncs, err)
	}
}

// When ArgoCD still cannot reach the repository after HandoverWait, the
// release fails, saying what to check, with ArgoCD's cause.
func TestReleaseGivesUp(t *testing.T) {
	h := newHarness(t)
	h.api.refuse, h.api.refusal = 1<<20, unreachable
	err := h.release()
	if err == nil || !strings.Contains(err.Error(), "ArgoCD could not reach the repository of application yard-site") ||
		!strings.Contains(err.Error(), "x509: certificate signed by unknown authority") {
		t.Fatalf("%v", err)
	}
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	if h.api.patchTries < 2 || h.api.syncs != 0 {
		t.Fatalf("%d tries, %d syncs", h.api.patchTries, h.api.syncs)
	}
}

// Any other refusal ends the release at once.
func TestReleaseOtherRefusal(t *testing.T) {
	h := newHarness(t)
	h.api.refuse, h.api.refusal = 1, "permission denied: applications, update, site/yard-site"
	err := h.release()
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	if err == nil || h.api.patchTries != 1 || !strings.Contains(err.Error(), "ArgoCD did not accept the change of application yard-site") {
		t.Fatalf("%d tries: %v", h.api.patchTries, err)
	}
}

// The first start's pin moves only targetRevision (to the commit already
// applied) and marks the change: no image, so the pod template stays as
// it is and nothing restarts.
func TestPinRevisionTouchesNoImage(t *testing.T) {
	h := newHarness(t)
	h.api.mu.Lock()
	h.api.app = siteApp(testCommit)
	h.api.app["status"] = map[string]any{"history": []map[string]any{{"revision": testCommit}}}
	h.api.mu.Unlock()
	if err := h.svc.PinRevision(context.Background(), "yard-site", "yard/site", testCommit, 3); err != nil {
		t.Fatal(err)
	}
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	if len(h.api.patches) != 1 || h.api.syncs != 0 {
		t.Fatalf("patches %v syncs %d", h.api.patches, h.api.syncs)
	}
	p, _ := json.Marshal(h.api.patches[0])
	want := `{"metadata":{"annotations":{"hatchyard.dev/change":"3"}},"spec":{"source":{"targetRevision":"` + testCommit + `"}}}`
	if string(p) != want {
		t.Fatalf("patch %s, want %s", p, want)
	}
	if err := h.svc.PinRevision(context.Background(), "yard-site", "yard/site", "main", 3); err == nil {
		t.Fatal("pinned to a branch")
	}
}

// A pin is made only while the app still runs the commit read: one that
// deployed another commit meanwhile is left as it is (ErrPinMoved).
func TestPinRevisionRereadsTheApp(t *testing.T) {
	h := newHarness(t)
	other := strings.Repeat("9", 40)
	h.api.mu.Lock()
	h.api.app = siteApp(other)
	h.api.app["status"] = map[string]any{"history": []map[string]any{{"revision": other}}}
	h.api.mu.Unlock()
	err := h.svc.PinRevision(context.Background(), "yard-site", "yard/site", testCommit, 3)
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	if !errors.Is(err, gateway.ErrPinMoved) || len(h.api.patches) != 0 {
		t.Fatalf("err %v, patches %v", err, h.api.patches)
	}
}

// What an application runs is its newest deploy, not where its spec
// points: out of sync after a push, or rolled back by ArgoCD.
func TestDeployedIsWhatRuns(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	read := func(js string) (string, []string) {
		var app application
		if err := json.Unmarshal([]byte(js), &app); err != nil {
			t.Fatal(err)
		}
		return app.deployed()
	}
	// OutOfSync: the branch moved to b; a still runs.
	if rev, _ := read(`{"status":{"sync":{"status":"OutOfSync","revision":"` + b + `"},"history":[{"revision":"` + a + `"}]}}`); rev != a {
		t.Fatalf("out of sync: %s", rev)
	}
	// Rolled back to a after b: the newest history entry is a, with its images.
	rev, images := read(`{"status":{"sync":{"status":"OutOfSync","revision":"` + b + `"},"history":[{"revision":"` + a + `"},{"revision":"` + b + `"},` +
		`{"revision":"` + a + `","source":{"kustomize":{"images":["x=x@sha256:1"]}}}]}}`)
	if rev != a || len(images) != 1 || images[0] != "x=x@sha256:1" {
		t.Fatalf("rolled back: %s %v", rev, images)
	}
	// No history yet: the running sync's result.
	if rev, _ := read(`{"status":{"operationState":{"syncResult":{"revision":"` + b + `"}}}}`); rev != b {
		t.Fatalf("sync result: %s", rev)
	}
	if rev, _ := read(`{"status":{}}`); rev != "" {
		t.Fatalf("never deployed: %s", rev)
	}
}

func TestClip(t *testing.T) {
	if got := clip("short enough", 20); got != "short enough" {
		t.Fatalf("%q", got)
	}
	words := strings.Fields(strings.Repeat("alpha beta gamma delta ", 50))
	text := "START " + strings.Join(words, " ") + " the cause is here"
	for _, max := range []int{40, 100, 250, 1000} {
		got := clip(text, max)
		if n := utf8.RuneCountInString(got); n > max {
			t.Fatalf("max %d: %d characters: %q", max, n, got)
		}
		if !strings.HasPrefix(got, "START ") || !strings.HasSuffix(got, "is here") || !strings.Contains(got, clipMark) {
			t.Fatalf("max %d: %q", max, got)
		}
		// No word is cut in two.
		for _, w := range strings.Fields(strings.Replace(got, strings.TrimSpace(clipMark), "", 1)) {
			switch w {
			case "START", "alpha", "beta", "gamma", "delta", "the", "cause", "is", "here":
			default:
				t.Fatalf("max %d: cut word %q in %q", max, w, got)
			}
		}
	}
	// Characters, not bytes.
	if got := clip(strings.Repeat("é", 100), 30); utf8.RuneCountInString(got) > 30 || !utf8.ValidString(got) {
		t.Fatalf("%q", got)
	}
}

func TestAnswerText(t *testing.T) {
	for in, want := range map[string]string{
		"{\"error\":\"a \\u0026 b\",\"code\":3,\"message\":\"a \\u0026 b\"}": "a & b",
		`{"message":"not found","url":"https://gitea.example.com"}`:          "not found",
		`{"error":"only error"}`: "only error",
		"  plain text answer\n":  "plain text answer",
		`{"other":1}`:            `{"other":1}`,
	} {
		if got := answerText([]byte(in)); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}
