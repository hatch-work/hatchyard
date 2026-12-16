package gateway

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// envWritten saves settings versions up to saved of the app's component
// web and records written as the version the agent wrote to its Secret.
func (h *sleepHarness) envWritten(t *testing.T, saved, written int) {
	t.Helper()
	for {
		st, err := h.g.store.GetEnvState(h.id, "web")
		if err != nil {
			t.Fatal(err)
		}
		if st.SavedVersion >= saved {
			break
		}
		v := &store.EnvVersion{App: h.id, Component: "web", CreatedAt: h.clock.Now(), CreatedBy: "ana", Sealed: []byte{1}, NamesJSON: "{}", MAC: "m"}
		if err := h.g.store.AppendEnvVersion(v, st.SavedVersion, 50); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.g.store.SetEnvWritten(h.id, "web", written, "m", h.clock.Now(), nil); err != nil {
		t.Fatal(err)
	}
}

// envRestarted is the settings version the app's last restart used.
func (h *sleepHarness) envRestarted(t *testing.T) int {
	t.Helper()
	st, err := h.g.store.GetEnvState(h.id, "web")
	if err != nil {
		t.Fatal(err)
	}
	return st.RestartedVersion
}

// A restart records the settings version written when it was asked for:
// one the agent writes while the pods are being replaced is not the one
// they loaded.
func TestRestartRecordsTheVersionWrittenBeforeIt(t *testing.T) {
	h := newSleepHarness(t)
	h.envWritten(t, 2, 1)
	h.cluster.onRestart = func() { h.envWritten(t, 2, 2) }
	if code, _, raw := h.control(t, h.operator, h.id, "restart"); code != http.StatusNoContent {
		t.Fatalf("restart: %d %s", code, raw)
	}
	if got := h.envRestarted(t); got != 1 {
		t.Fatalf("restarted version %d, want 1 (the one written before the restart)", got)
	}
}

// A start after a stop, and a wake after a sleep, bring up new pods that
// load the settings written then: recorded as a restart's are.
func TestStartAndWakeRecordTheSettingsVersion(t *testing.T) {
	h := newSleepHarness(t)
	h.envWritten(t, 1, 1)
	if code, _, raw := h.control(t, h.operator, h.id, "stop"); code != http.StatusNoContent {
		t.Fatalf("stop: %d %s", code, raw)
	}
	h.envWritten(t, 2, 2)
	h.cluster.autoReady = true
	if code, _, raw := h.control(t, h.operator, h.id, "start"); code != http.StatusNoContent {
		t.Fatalf("start: %d %s", code, raw)
	}
	h.waitState(t, "running")
	if got := h.envRestarted(t); got != 2 {
		t.Fatalf("after the start: restarted version %d, want 2", got)
	}

	h.g.SleepTick(context.Background())
	h.idle(31 * time.Minute)
	if a := h.app(t); a.State != "sleeping" {
		t.Fatalf("did not sleep: %s", a.State)
	}
	h.envWritten(t, 3, 3)
	if err := h.g.startWake(context.Background(), h.id, "a visit"); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, "running")
	if got := h.envRestarted(t); got != 3 {
		t.Fatalf("after the wake: restarted version %d, want 3", got)
	}
}
