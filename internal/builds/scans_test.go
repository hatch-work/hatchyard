package builds

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/build"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

func TestScanVerdict(t *testing.T) {
	crit := build.ScanCounts{Critical: 1}
	medium := build.ScanCounts{Medium: 3, Low: 2}
	for _, c := range []struct {
		o        scanOutcome
		verdict  string
		blocking bool
	}{
		{scanOutcome{read: true}, "clean", false},
		{scanOutcome{read: true, counts: medium, blockOn: "high"}, "clean", false}, // medium and low are listed, not findings
		{scanOutcome{read: true, counts: crit}, "findings", false},                 // the default: nothing blocks
		{scanOutcome{read: true, counts: crit, blockOn: "none"}, "findings", false},
		{scanOutcome{read: true, counts: crit, blockOn: "critical"}, "blocked", true},
		{scanOutcome{read: true, counts: build.ScanCounts{High: 1}, blockOn: "critical"}, "findings", false},
		{scanOutcome{read: true, counts: build.ScanCounts{High: 1}, blockOn: "high"}, "blocked", true},
		{scanOutcome{counts: crit, blockOn: "critical"}, "error", false}, // no counts read
		{scanOutcome{failed: true, read: true}, "error", false},          // the scanner could not run
		{scanOutcome{failed: true, cutShort: true, blockOn: "critical"}, "error", false},
	} {
		v, b := c.o.verdict()
		if v != c.verdict || b != c.blocking {
			t.Errorf("%+v: %s %v, want %s %v", c.o, v, b, c.verdict, c.blocking)
		}
	}
}

func newScanGateway(t *testing.T) *gateway.Gateway {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	g, err := gateway.New(st, gateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// What the queue records passes the gateway's own checks, as a
// pipeline's POST /api/scans must, and reads back as scans.latest gives
// it: counted as the pipeline counts, with findings that say what to do
// and the vulnerability list.
func TestScanResultIsStored(t *testing.T) {
	g := newScanGateway(t)
	image := "registry.registry.svc.cluster.local:5000/yard/site@" + testDigest
	counts := build.ScanCounts{Critical: 2, CriticalFixed: 1, High: 1, Medium: 1, SecretsCritical: 1}
	vulns := []build.ScanVuln{
		{Target: "yard/site (alpine 3.20.3)", ID: "CVE-2026-0003", Package: "busybox", Installed: "1.36.1-r29", Fixed: "1.36.1-r30", Severity: "HIGH", URL: "https://avd.aquasec.com/nvd/cve-2026-0003"},
		{Target: "yard/site (alpine 3.20.3)", ID: "CVE-2026-0001", Package: "libcrypto3", Installed: "3.3.2-r0", Fixed: "3.3.2-r1", Severity: "CRITICAL", URL: "https://avd.aquasec.com/nvd/cve-2026-0001"},
	}
	sc := scanResult("yard/site", testCommit, image, scanOutcome{read: true, blockOn: "critical", counts: counts, vulns: vulns})
	if _, err := g.RecordScan(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	got, err := g.LatestScan(context.Background(), "yard/site")
	if err != nil {
		t.Fatal(err)
	}
	if got.Verdict != "blocked" || !got.Blocking || got.Commit != testCommit || got.Image != image || got.KeyName != scanReporter {
		t.Fatalf("scan %+v", got)
	}
	// Each once, by its own severity: high does not take the critical
	// without a fix.
	want := model.ScanSummary{Secrets: 1, CriticalFixed: 1, High: 1, Critical: 2, Medium: 1, Vulnerabilities: 4}
	if got.Summary != want {
		t.Fatalf("summary %+v", got.Summary)
	}
	if len(got.Vulnerabilities) != 2 || got.Vulnerabilities[0].ID != "CVE-2026-0001" || got.Vulnerabilities[0].Severity != "critical" || got.VulnerabilitiesTruncated {
		t.Fatalf("vulnerabilities %+v", got.Vulnerabilities)
	}
	var titles []string
	for _, f := range got.Findings {
		titles = append(titles, f.Title)
		if f.Fix == "" {
			t.Errorf("finding %q says nothing to do", f.Title)
		}
	}
	if want := "1 secret in the image|2 critical vulnerabilities in the image's packages|1 high vulnerability in the image's packages"; strings.Join(titles, "|") != want {
		t.Fatalf("findings %q", titles)
	}
}

// A clean scan sends an empty list, not none.
func TestCleanScanSendsAnEmptyList(t *testing.T) {
	g := newScanGateway(t)
	sc := scanResult("yard/site", testCommit, "registry.registry.svc.cluster.local:5000/yard/site@"+testDigest, scanOutcome{read: true, vulns: []build.ScanVuln{}})
	if _, err := g.RecordScan(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	got, err := g.LatestCommitScan(context.Background(), "yard/site")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	if !strings.Contains(string(b), `"vulnerabilities":[],"vulnerabilities_truncated":false`) {
		t.Fatalf("scans.latest %s", b)
	}
}

// Every build's scan is recorded where the console's scans page and
// scans.latest read it: a clean one, and one that stopped the build.
func TestQueueRecordsScans(t *testing.T) {
	for name, c := range map[string]struct {
		end     jobEnd
		blockOn string
		state   string
		verdict string
	}{
		"clean":                    {jobEnd{}, "", model.BuildSucceeded, "clean"},
		"failed without a report":  {jobEnd{fail: true, reason: "BackoffLimitExceeded"}, "critical", model.BuildFailed, "error"},
		"evicted":                  {jobEnd{fail: true, reason: "BackoffLimitExceeded", podReason: "Evicted"}, "high", model.BuildFailed, "error"},
		"longer than its deadline": {jobEnd{fail: true, reason: "DeadlineExceeded"}, "critical", model.BuildFailed, "error"},
		"no counts":                {jobEnd{noSummary: true}, "critical", model.BuildFailed, "error"},
		// Never block: under none a scan that could not finish is
		// recorded as an error, and the image deploys.
		"failed, none":    {jobEnd{fail: true, reason: "BackoffLimitExceeded"}, "none", model.BuildSucceeded, "error"},
		"evicted, none":   {jobEnd{fail: true, reason: "BackoffLimitExceeded", podReason: "Evicted"}, "none", model.BuildSucceeded, "error"},
		"deadline, none":  {jobEnd{fail: true, reason: "DeadlineExceeded"}, "none", model.BuildSucceeded, "error"},
		"no counts, none": {jobEnd{noSummary: true}, "", model.BuildSucceeded, "error"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.svc.cfg.BlockOn = c.blockOn
			h.kc.ends["image-scan"] = c.end
			h.start(h.svc)
			id, why := h.svc.queuePush(context.Background(), "yard/site", "refs/heads/main", testCommit)
			if id == 0 {
				t.Fatalf("not queued: %s", why)
			}
			if got := h.waitFinal(id); got != c.state {
				t.Fatalf("build %s, want %s", got, c.state)
			}
			sc, err := h.st.LatestScan("yard/site")
			if err != nil {
				t.Fatalf("no scan recorded: %v", err)
			}
			if sc.Verdict != c.verdict || sc.Blocking || sc.Commit != testCommit || !strings.HasSuffix(sc.Image, "/yard/site@"+testDigest) || sc.KeyName != scanReporter {
				t.Fatalf("scan %+v", sc)
			}
			// A scan that ran sends a list, empty when clean; one that
			// could not run has none.
			if (c.verdict == "clean") != (sc.Vulnerabilities != nil) || len(sc.Vulnerabilities) != 0 {
				t.Fatalf("vulnerabilities %#v", sc.Vulnerabilities)
			}
			list, _ := h.st.LatestScans(10)
			if len(list) != 1 {
				t.Fatalf("%d repositories with scans, want 1", len(list))
			}
		})
	}
}
