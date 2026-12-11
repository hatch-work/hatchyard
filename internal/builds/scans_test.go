package builds

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// trivyTable is trivy's table output for an image with two critical
// vulnerabilities (one with a fixed version), one high, and a private key.
const trivyTable = `2026-12-10T10:00:00Z	INFO	[vuln] Vulnerability scanning is enabled
Report Summary

┌────────────────────────────────────┬────────┬─────────────────┬─────────┐
│               Target               │  Type  │ Vulnerabilities │ Secrets │
├────────────────────────────────────┼────────┼─────────────────┼─────────┤
│ yard/site (alpine 3.20.3)          │ alpine │        3        │    -    │
├────────────────────────────────────┼────────┼─────────────────┼─────────┤
│ /app/key.pem                       │  text  │        -        │    1    │
└────────────────────────────────────┴────────┴─────────────────┴─────────┘
Legend:
- '-': Not scanned
- '0': Clean (no security findings detected)


yard/site (alpine 3.20.3)
=========================
Total: 3 (HIGH: 1, CRITICAL: 2)

┌────────────┬────────────────┬──────────┬──────────┬───────────────────┬───────────────┬──────────────┐
│  Library   │ Vulnerability  │ Severity │  Status  │ Installed Version │ Fixed Version │    Title     │
├────────────┼────────────────┼──────────┼──────────┼───────────────────┼───────────────┼──────────────┤
│ libcrypto3 │ CVE-2026-0001  │ CRITICAL │ fixed    │ 3.3.2-r0          │ 3.3.2-r1      │ openssl: x   │
│            ├────────────────┼──────────┼──────────┤                   ├───────────────┼──────────────┤
│            │ CVE-2026-0002  │ CRITICAL │ affected │                   │               │ openssl: y   │
├────────────┼────────────────┼──────────┼──────────┼───────────────────┼───────────────┼──────────────┤
│ busybox    │ CVE-2026-0003  │ HIGH     │ fixed    │ 1.36.1-r29        │ 1.36.1-r30    │ busybox: z   │
└────────────┴────────────────┴──────────┴──────────┴───────────────────┴───────────────┴──────────────┘

/app/key.pem (secrets)
======================
Total: 1 (HIGH: 0, CRITICAL: 1)

CRITICAL: AsymmetricPrivateKey (private-key)
════════════════════════════════════════
Asymmetric Private Key
────────────────────────────────────────
 /app/key.pem:1
`

func TestCountTrivy(t *testing.T) {
	got := countTrivy(trivyTable)
	if want := (trivyCounts{critical: 2, criticalFixed: 1, high: 1, secrets: 1}); got != want {
		t.Fatalf("counts %+v, want %+v", got, want)
	}
	// A clean image, and text that is not trivy's table, count nothing.
	clean := "yard/site (alpine 3.20.3)\n=========================\nTotal: 0 (CRITICAL: 0)\n"
	for _, log := range []string{clean, "", "fake logs", "Total: lots"} {
		if c := countTrivy(log); c != (trivyCounts{}) {
			t.Errorf("%q counts %+v", log, c)
		}
	}
}

func TestScanVerdict(t *testing.T) {
	some := trivyCounts{critical: 1}
	for _, c := range []struct {
		o        scanOutcome
		verdict  string
		blocking bool
	}{
		{scanOutcome{block: true}, "clean", false},
		{scanOutcome{counts: some}, "findings", false}, // block_on none: the scan passes with findings
		{scanOutcome{failed: true, block: true, counts: some}, "blocked", true},
		{scanOutcome{failed: true, block: true}, "error", false}, // failed with no findings: the scanner could not run
		{scanOutcome{failed: true}, "error", false},              // block_on none never fails on findings
		{scanOutcome{failed: true, block: true, cutShort: true, counts: some}, "error", false},
	} {
		v, b := c.o.verdict()
		if v != c.verdict || b != c.blocking {
			t.Errorf("%+v: %s %v, want %s %v", c.o, v, b, c.verdict, c.blocking)
		}
	}
}

// What the queue records passes the gateway's own checks, as a
// pipeline's POST /api/scans must, and reads back as scans.latest gives
// it: counted as the pipeline counts, with findings that say what to do.
func TestScanResultIsStored(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	g, err := gateway.New(st, gateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	image := "registry.registry.svc.cluster.local:5000/yard/site@" + testDigest
	sc := scanResult("yard/site", testCommit, image, scanOutcome{failed: true, block: true, counts: countTrivy(trivyTable)})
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
	if got.Summary != (model.ScanSummary{Secrets: 1, CriticalFixed: 1, High: 2}) {
		t.Fatalf("summary %+v", got.Summary)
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

// Every build's scan is recorded where the console's scans page and
// scans.latest read it: a clean one, and one that stopped the build.
func TestQueueRecordsScans(t *testing.T) {
	for name, c := range map[string]struct {
		end     jobEnd
		state   string
		verdict string
	}{
		"clean":                    {jobEnd{}, model.BuildSucceeded, "clean"},
		"failed without a report":  {jobEnd{fail: true, reason: "BackoffLimitExceeded"}, model.BuildFailed, "error"},
		"evicted":                  {jobEnd{fail: true, reason: "BackoffLimitExceeded", podReason: "Evicted"}, model.BuildFailed, "error"},
		"longer than its deadline": {jobEnd{fail: true, reason: "DeadlineExceeded"}, model.BuildFailed, "error"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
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
			list, _ := h.st.LatestScans(10)
			if len(list) != 1 {
				t.Fatalf("%d repositories with scans, want 1", len(list))
			}
		})
	}
}
