package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// fakeProc writes a /proc of its own: cpu counters, memory, load,
// network counters and mounts.
func fakeProc(t *testing.T, dir string, user, idle, rx, tx int, dataMounted bool) {
	t.Helper()
	mounts := "/dev/vda1 / ext4 rw 0 0\n"
	if dataMounted {
		mounts += "/dev/sda /var/lib/hatchyard/data ext4 rw 0 0\n"
	}
	files := map[string]string{
		"stat":    "cpu  " + itoaInt(user) + " 0 0 " + itoaInt(idle) + " 0 0 0 0 0 0\ncpu0 1 2 3 4\n",
		"meminfo": "MemTotal:        8000000 kB\nMemFree:          100000 kB\nMemAvailable:    6000000 kB\n",
		"loadavg": "0.42 0.30 0.20 1/123 4567\n",
		"net/dev": "Inter-|   Receive\n face |bytes packets errs drop fifo frame compressed multicast|bytes\n" +
			"    lo: 999999 0 0 0 0 0 0 0 999999 0 0 0 0 0 0 0\n" +
			"  eth0: " + itoaInt(rx) + " 0 0 0 0 0 0 0 " + itoaInt(tx) + " 0 0 0 0 0 0 0\n" +
			"vethabc: 5555 0 0 0 0 0 0 0 5555 0 0 0 0 0 0 0\n",
		"mounts": mounts,
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func itoaInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func testMetricsReader(dir string) *metricsReader {
	m := newMetricsReader()
	m.proc = dir
	m.statfs = func(p string) (uint64, uint64, error) {
		if p == "/" {
			return 1000, 250, nil
		}
		return 1000, 900, nil
	}
	return m
}

// The first reading has no CPU or traffic (there is nothing to compare
// with); the next says what happened between them. Loopback and pod
// interfaces are not counted, and the data disk only when it is mounted.
func TestMetricsReading(t *testing.T) {
	dir := t.TempDir()
	fakeProc(t, dir, 100, 900, 1000, 2000, false)
	m := testMetricsReader(dir)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	first, err := m.read(t0)
	if err != nil {
		t.Fatal(err)
	}
	if first.CPUPct != -1 || first.MemPct != 25 || first.Load1 != 0.42 || first.RootDiskPct != 25 || first.DataDiskPct != nil || first.IntervalS != 0 {
		t.Fatalf("first reading %+v", first)
	}
	fakeProc(t, dir, 400, 1600, 4000, 2600, true)
	second, err := m.read(t0.Add(5 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if second.CPUPct != 30 || second.RxBytes != 3000 || second.TxBytes != 600 || second.IntervalS != 300 ||
		second.DataDiskPct == nil || *second.DataDiskPct != 90 {
		t.Fatalf("second reading %+v", second)
	}
	// A /proc that cannot be read gives no reading.
	m.proc = filepath.Join(dir, "missing")
	if _, err := m.read(t0.Add(10 * time.Minute)); err == nil {
		t.Fatal("a reading without /proc")
	}
}

// The check-in carries the reading; a console older than the field
// refuses it with 400, and the agent checks in again without it, and
// leaves it out from then on.
func TestAgentCheckinMetricsFallBack(t *testing.T) {
	f := newCheckinFake(t)
	a, _ := checkinAgent()
	dir := t.TempDir()
	fakeProc(t, dir, 100, 900, 1000, 2000, false)
	a.metrics = testMetricsReader(dir)
	ctx := context.Background()
	a.maybeCheckIn(ctx)
	if len(f.checkins) != 1 || f.checkins[0].Metrics == nil || f.checkins[0].Metrics.MemPct != 25 {
		t.Fatalf("check-ins %+v", f.checkins)
	}
	saved := agentCheckinDeps.post
	refusal := `{"error":"the check-in's time is more than 10 minutes from the console's clock; check the server's clock"}`
	agentCheckinDeps.post = func(ctx context.Context, url string, body []byte, sig string) (int, []byte, error) {
		code, ans, err := saved(ctx, url, body, sig)
		if bytes.Contains(body, []byte(`"metrics"`)) {
			return 400, []byte(refusal), err
		}
		return code, ans, err
	}
	// Another 400 is not about the reading: it stays on.
	f.now = f.now.Add(6 * time.Minute)
	a.maybeCheckIn(ctx)
	if len(f.checkins) != 2 || a.noMetrics {
		t.Fatalf("a 400 about the clock turned the reading off: %d check-ins", len(f.checkins))
	}
	refusal = `{"error":"` + gateway.CheckinNotUnderstood + `"}`
	f.now = f.now.Add(6 * time.Minute)
	a.maybeCheckIn(ctx)
	if len(f.checkins) != 4 || f.checkins[3].Metrics != nil || !a.noMetrics {
		t.Fatalf("after a 400: %d check-ins, last %+v", len(f.checkins), f.checkins[len(f.checkins)-1])
	}
	if !gateway.VerifyCheckin(fakeOperatorKey, f.sent[3].body, f.sent[3].sig) {
		t.Fatal("the check-in sent again is not signed")
	}
	f.now = f.now.Add(6 * time.Minute)
	a.maybeCheckIn(ctx)
	if len(f.checkins) != 5 || f.checkins[4].Metrics != nil {
		t.Fatal("the reading came back after the console refused it")
	}
}
