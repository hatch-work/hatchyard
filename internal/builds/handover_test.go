package builds

import (
	"context"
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

func (h *harness) pushBuild() model.Build {
	h.t.Helper()
	id, why := h.svc.queuePush(context.Background(), "yard/site", "refs/heads/main", testCommit)
	if id == 0 {
		h.t.Fatalf("not queued: %s", why)
	}
	h.waitFinal(id)
	b, _ := h.st.GetBuild(id)
	return b
}

// ArgoCD refuses the image while it cannot reach the repository; the
// hand-over tries again and succeeds once it can.
func TestHandOverWaitsForRepository(t *testing.T) {
	h := newHarness(t)
	h.api.refuse, h.api.refusal = 2, unreachable
	h.start(h.svc)
	b := h.pushBuild()
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	if b.State != model.BuildSucceeded || h.api.patchTries != 3 || len(h.api.patches) != 1 || h.api.syncs != 1 {
		t.Fatalf("tries %d patches %d syncs %d: %+v", h.api.patchTries, len(h.api.patches), h.api.syncs, b)
	}
}

// When ArgoCD still cannot reach the repository after HandoverWait, the
// build fails, saying what to check, and its message keeps ArgoCD's cause
// (the end of its answer), readable and bounded.
func TestHandOverGivesUp(t *testing.T) {
	h := newHarness(t)
	h.api.refuse, h.api.refusal = 1<<20, unreachable+strings.Repeat(" padding", 300)+" x509: certificate signed by unknown authority"
	h.start(h.svc)
	b := h.pushBuild()
	if b.State != model.BuildFailed {
		t.Fatalf("%+v", b)
	}
	for _, s := range []string{"built and scanned, but not deployed: ArgoCD could not reach the repository of application yard-site",
		"builds.start", clipMark, "x509: certificate signed by unknown authority"} {
		if !strings.Contains(b.Message, s) {
			t.Errorf("the message lacks %q: %s", s, b.Message)
		}
	}
	if n := utf8.RuneCountInString(b.Message); n > maxMessage || strings.Contains(b.Message, "\\u00") || strings.Contains(b.Message, `{"error"`) {
		t.Errorf("message of %d characters, or with JSON left in it: %s", n, b.Message)
	}
	h.api.mu.Lock()
	tries := h.api.patchTries
	h.api.mu.Unlock()
	if tries < 2 || h.api.syncs != 0 {
		t.Fatalf("%d tries, %d syncs", tries, h.api.syncs)
	}
	// The commit status holds the start and the cause too, within Gitea's 250.
	st := h.statuses()
	last := st[len(st)-1]
	if last["state"] != "failure" || utf8.RuneCountInString(last["description"]) > 250 ||
		!strings.HasPrefix(last["description"], "built and scanned") || !strings.HasSuffix(last["description"], "unknown authority") {
		t.Fatalf("status %v", last)
	}
}

// Any other refusal ends the build at once.
func TestHandOverOtherRefusal(t *testing.T) {
	h := newHarness(t)
	h.api.refuse, h.api.refusal = 1, "permission denied: applications, update, site/yard-site"
	h.start(h.svc)
	b := h.pushBuild()
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	if b.State != model.BuildFailed || h.api.patchTries != 1 ||
		b.Message != "built and scanned, but ArgoCD did not accept the image for application yard-site: ArgoCD answered 400: permission denied: applications, update, site/yard-site" {
		t.Fatalf("%d tries: %+v", h.api.patchTries, b)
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
