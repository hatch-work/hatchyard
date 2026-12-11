package gateway

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func (h *healthHarness) sendDisk(t *testing.T, rep DataDiskReport) {
	t.Helper()
	if code, _, raw := h.do(t, h.agent, "POST", "/api/health/data-disk", rep); code != http.StatusNoContent {
		t.Fatalf("report: %d %s", code, raw)
	}
}

func diskProblems(ps []Problem) []Problem {
	var out []Problem
	for _, p := range openOnly(ps) {
		if p.Kind == model.ProblemDataDiskMissing || p.Kind == model.ProblemDataDiskFull {
			out = append(out, p)
		}
	}
	return out
}

const gib = uint64(1 << 30)

func TestHealthDataDiskMissing(t *testing.T) {
	h := newHealthHarness(t)
	// No look yet, or a server without a data disk: nothing.
	if ps := diskProblems(h.tick(0)); len(ps) != 0 {
		t.Fatalf("raised with no report: %+v", ps)
	}
	h.sendDisk(t, DataDiskReport{Expected: false})
	if ps := diskProblems(h.tick(time.Minute)); len(ps) != 0 {
		t.Fatalf("raised without a disk: %+v", ps)
	}
	h.sendDisk(t, DataDiskReport{Expected: true})
	ps := diskProblems(h.tick(time.Minute))
	if len(ps) != 1 || ps[0].Kind != model.ProblemDataDiskMissing || !strings.Contains(ps[0].Detail, "not mounted at /var/lib/hatchyard/data") || ps[0].App != "" {
		t.Fatalf("not raised: %+v", ps)
	}
	h.sendDisk(t, DataDiskReport{Expected: true, Mounted: true, Marker: true, SizeBytes: 50 * gib, UsedBytes: gib})
	if ps := diskProblems(h.tick(time.Minute)); len(ps) != 1 || !strings.Contains(ps[0].Detail, "not bound") {
		t.Fatalf("storage not bound: %+v", ps)
	}
	// A stale look neither starts nor clears.
	h.sendDisk(t, DataDiskReport{Expected: true, Mounted: true, Marker: true, Bound: true, SizeBytes: 50 * gib, UsedBytes: gib})
	h.g.health.mu.Lock()
	h.g.health.disk.at = h.clock.Now().Add(-10 * time.Minute)
	h.g.health.mu.Unlock()
	if ps := diskProblems(h.tick(0)); len(ps) != 1 {
		t.Fatalf("a stale look cleared it: %+v", ps)
	}
	h.sendDisk(t, DataDiskReport{Expected: true, Mounted: true, Marker: true, Bound: true, SizeBytes: 50 * gib, UsedBytes: gib})
	if ps := diskProblems(h.tick(time.Minute)); len(ps) != 0 {
		t.Fatalf("not cleared: %+v", ps)
	}
}

func TestHealthDataDiskFullOver85ClearedUnder80(t *testing.T) {
	h := newHealthHarness(t)
	at := func(pct uint64) DataDiskReport {
		return DataDiskReport{Expected: true, Mounted: true, Marker: true, Bound: true, SizeBytes: 100 * gib, UsedBytes: pct * gib}
	}
	h.sendDisk(t, at(85))
	if ps := diskProblems(h.tick(0)); len(ps) != 0 {
		t.Fatalf("raised at 85%%: %+v", ps)
	}
	h.sendDisk(t, at(90))
	ps := diskProblems(h.tick(time.Minute))
	if len(ps) != 1 || ps[0].Kind != model.ProblemDataDiskFull || !strings.Contains(ps[0].Detail, "90% full (90.0 GiB used of 100.0 GiB)") || !strings.Contains(ps[0].Detail, "hatchyard grow-data") {
		t.Fatalf("not raised over 85%%: %+v", ps)
	}
	h.sendDisk(t, at(82))
	if ps := diskProblems(h.tick(time.Minute)); len(ps) != 1 {
		t.Fatalf("cleared at 82%%: %+v", ps)
	}
	h.sendDisk(t, at(79))
	if ps := diskProblems(h.tick(time.Minute)); len(ps) != 0 {
		t.Fatalf("not cleared under 80%%: %+v", ps)
	}
	if problemMessages[model.ProblemDataDiskFull] == "" || problemMessages[model.ProblemDataDiskMissing] == "" {
		t.Fatal("a kind has no Sentry message")
	}
}

func TestDataDiskRouteIsForTheAgentOnly(t *testing.T) {
	h := newHealthHarness(t)
	ok := DataDiskReport{Expected: true, Mounted: true, Marker: true, Bound: true, SizeBytes: 10, UsedBytes: 5}
	for name, key := range map[string]string{"operator": h.operator, "reader": h.reader} {
		if code, _, raw := h.do(t, key, "POST", "/api/health/data-disk", ok); code != http.StatusForbidden {
			t.Fatalf("%s key: %d %s", name, code, raw)
		}
	}
	for name, bad := range map[string]DataDiskReport{
		"used over size":       {Expected: true, Mounted: true, SizeBytes: 1, UsedBytes: 2},
		"size while unmounted": {Expected: true, SizeBytes: 10},
	} {
		if code, _, raw := h.do(t, h.agent, "POST", "/api/health/data-disk", bad); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
	}
}
