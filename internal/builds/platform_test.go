package builds

import (
	"context"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// waitTold waits for OnEnd to be told about the build.
func (h *harness) waitTold(id int64) bool {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if platform, told := h.ended.of(id); told {
			return platform
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("OnEnd was not told about build %d", id)
	return false
}

// OnEnd tells the platform's failures (a timeout, an eviction) from the
// code's own (a failing build, a scan the policy blocks).
func TestOnEndTellsPlatformFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		role     string
		end      jobEnd
		state    string
		platform bool
	}{
		{"works", "", jobEnd{}, model.BuildSucceeded, false},
		{"the code does not build", "image-build", jobEnd{fail: true, reason: "BackoffLimitExceeded"}, model.BuildFailed, false},
		{"the scan blocks", "image-scan", jobEnd{summary: criticalScan}, model.BuildFailed, false},
		{"the scan fails", "image-scan", jobEnd{fail: true, reason: "BackoffLimitExceeded"}, model.BuildFailed, false},
		{"the build timed out", "image-build", jobEnd{fail: true, reason: "DeadlineExceeded"}, model.BuildFailed, true},
		{"the build was evicted", "image-build", jobEnd{fail: true, reason: "BackoffLimitExceeded", podReason: "Evicted"}, model.BuildFailed, true},
		{"the scan was evicted", "image-scan", jobEnd{fail: true, reason: "BackoffLimitExceeded", podReason: "Evicted"}, model.BuildFailed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.svc.cfg.BlockOn = "critical"
			if tc.role != "" {
				h.kc.ends[tc.role] = tc.end
			}
			h.start(h.svc)
			id, _ := h.svc.queuePush(context.Background(), "yard/site", "refs/heads/main", testCommit)
			if got := h.waitFinal(id); got != tc.state {
				t.Fatalf("state %s, want %s", got, tc.state)
			}
			if got := h.waitTold(id); got != tc.platform {
				b, _ := h.st.GetBuild(id)
				t.Fatalf("platform %v, want %v (%s)", got, tc.platform, b.Message)
			}
		})
	}
}

// The hand-over to ArgoCD that gives up is the platform's.
func TestOnEndHandOverGivesUp(t *testing.T) {
	h := newHarness(t)
	h.api.refuse, h.api.refusal = 1<<20, unreachable
	h.start(h.svc)
	b := h.pushBuild()
	if b.State != model.BuildFailed {
		t.Fatalf("%+v", b)
	}
	if !h.waitTold(b.ID) {
		t.Fatal("a hand-over that gave up is the platform's failure")
	}
}

// Any other refusal by ArgoCD is about the application: not the platform's.
func TestOnEndOtherRefusal(t *testing.T) {
	h := newHarness(t)
	h.api.refuse, h.api.refusal = 1<<20, "permission denied: applications, update"
	h.start(h.svc)
	b := h.pushBuild()
	if b.State != model.BuildFailed || h.waitTold(b.ID) {
		t.Fatalf("%+v", b)
	}
}
