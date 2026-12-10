package gateway

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// archiveGateway is a gateway keeping 7 days of rows, with an archive in
// a temporary folder, at 2026-12-20 12:00 UTC.
func archiveGateway(t *testing.T) (*Gateway, *testClock) {
	t.Helper()
	clock := &testClock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	g := rollupGateway(t, 7, clock)
	g.opts.ArchiveDir = t.TempDir()
	g.opts.ArchiveKey = []byte("0123456789abcdef0123456789abcdef")
	return g, clock
}

// readArchive reads one day's archive file, line by line.
func readArchive(t *testing.T, g *Gateway, day string) (lines []string, recs []archiveRecord) {
	t.Helper()
	f, err := os.Open(g.archivePath(day))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(zr)
	for sc.Scan() {
		var r archiveRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("%s: %v", sc.Text(), err)
		}
		lines = append(lines, sc.Text())
		recs = append(recs, r)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return lines, recs
}

func rowCount(t *testing.T, g *Gateway) int {
	t.Helper()
	calls, err := g.store.ListCalls(CallFilter{})
	if err != nil {
		t.Fatal(err)
	}
	return len(calls)
}

// Rows older than the days kept are written to one file per day before
// they are deleted, with usage metadata only.
func TestPruneArchivesUsageMetadataOnly(t *testing.T) {
	g, _ := archiveGateway(t)
	ctx := context.Background()
	if _, _, err := g.CreateKey(ctx, "claude-of-ana", []string{"fake:read"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.CreateKey(ctx, "console-ops", []string{OperatorGrant}); err != nil {
		t.Fatal(err)
	}
	at := func(m time.Month, d, h int) time.Time { return time.Date(2026, m, d, h, 0, 0, 0, time.UTC) }
	rec := func(c Call) {
		t.Helper()
		if err := g.Record(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	rec(Call{At: at(12, 1, 9), KeyName: "claude-of-ana", Tool: "gitea.repo_get", Status: StatusUpstreamError, UpstreamStatus: 502,
		ArgsSummary: `{"repo":"secret-project-name"}`, Error: "the tool answered with status 502: private-error-text", DurationMS: 40,
		TraceID: "trace-to-forget", RequestBytes: 31, ResponseBytes: 12})
	rec(Call{At: at(12, 1, 10), KeyName: "console-ops", Tool: "installs.create", Status: StatusOK, DurationMS: 3})
	rec(Call{At: at(12, 1, 11), Tool: "/mcp", Status: StatusUnauthenticated, Error: "no key from 192.0.2.7"})
	rec(Call{At: at(12, 12, 9), KeyName: "claude-of-ana", Tool: "fake.echo", Status: StatusOK, RequestBytes: 5, ResponseBytes: 9})
	// Older than 7 days, but its day is not wholly past them yet.
	rec(Call{At: at(12, 13, 9), KeyName: "claude-of-ana", Tool: "fake.echo", Status: StatusOK})
	rec(Call{At: at(12, 19, 9), KeyName: "claude-of-ana", Tool: "fake.echo", Status: StatusOK})

	n, err := g.Prune(ctx, 0)
	if err != nil || n != 4 {
		t.Fatalf("pruned %d, %v; want the 4 rows of 12-01 and 12-12", n, err)
	}
	if got := rowCount(t, g); got != 2 {
		t.Fatalf("%d rows left, want 2", got)
	}
	if _, err := os.Stat(filepath.Join(g.opts.ArchiveDir, "calls", "2026", "12", "calls-2026-12-01.jsonl.gz")); err != nil {
		t.Fatalf("the day's file: %v", err)
	}
	if _, err := os.Stat(g.archivePath("2026-12-13")); err == nil {
		t.Fatal("a day not wholly past the days kept was archived")
	}
	lines, recs := readArchive(t, g, "2026-12-01")
	if len(recs) != 3 {
		t.Fatalf("%d records: %v", len(recs), lines)
	}
	whole := strings.Join(lines, "\n")
	for _, never := range []string{"secret-project-name", "private-error-text", "status 502:", "trace-to-forget", "192.0.2.7", "claude-of-ana", "console-ops", `"args`, `"error":`, `"trace`} {
		if strings.Contains(whole, never) {
			t.Errorf("the archive holds %q:\n%s", never, whole)
		}
	}
	m := hmac.New(sha256.New, g.opts.ArchiveKey)
	m.Write([]byte("claude-of-ana"))
	want := archiveRecord{ID: recs[0].ID, At: "2026-12-01T09:00:00Z", Tool: "gitea.repo_get", Bundle: "gitea", KeyKind: model.KeyKindMember,
		KeyHash: hex.EncodeToString(m.Sum(nil)), Outcome: "error", Status: "upstream_error", UpstreamStatus: 502, DurationMS: 40, RequestBytes: 31, ResponseBytes: 12}
	if recs[0] != want {
		t.Fatalf("record\n%+v, want\n%+v", recs[0], want)
	}
	if r := recs[1]; r.KeyKind != model.KeyKindOperator || r.Outcome != "ok" || r.KeyHash == "" || r.KeyHash == recs[0].KeyHash {
		t.Fatalf("operator's record %+v", r)
	}
	if r := recs[2]; r.KeyKind != "none" || r.KeyHash != "" || r.Outcome != "refused" || r.Status != "unauthenticated" {
		t.Fatalf("keyless record %+v", r)
	}
	if _, recs := readArchive(t, g, "2026-12-12"); len(recs) != 1 || recs[0].RequestBytes != 5 || recs[0].ResponseBytes != 9 {
		t.Fatalf("12-12: %+v", recs)
	}
	// The daily counts are kept as they are.
	if rolled, _ := g.store.CallDaysRolled("2026-12-12"); !rolled["2026-12-12"] {
		t.Fatal("12-12 is not in the daily counts")
	}

	// Run again: nothing more is written or deleted.
	if n, err := g.Prune(ctx, 0); err != nil || n != 0 {
		t.Fatalf("second run %d, %v", n, err)
	}
	if again, _ := readArchive(t, g, "2026-12-01"); strings.Join(again, "\n") != whole {
		t.Fatalf("a second run changed the file:\n%s", strings.Join(again, "\n"))
	}
}

// A sweep that stops after the file is written but before the rows are
// deleted loses nothing and writes nothing twice; a temporary file left
// by one that stopped earlier is cleaned up; a row that comes in late for
// an archived day is added to its file.
func TestPruneArchiveCrashSafe(t *testing.T) {
	g, _ := archiveGateway(t)
	ctx := context.Background()
	day := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	for i := range 3 {
		if err := g.Record(ctx, Call{At: day.Add(time.Duration(i) * time.Minute), KeyName: "k", Tool: "fake.echo", Status: StatusOK}); err != nil {
			t.Fatal(err)
		}
	}
	kinds, err := g.KeyKinds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The write alone, as if the gateway stopped before the delete.
	if maxID, note, err := g.writeArchiveDay("2026-12-02", kinds); err != nil || note != nil || maxID == 0 {
		t.Fatalf("%d, %v", maxID, err)
	}
	if got := rowCount(t, g); got != 3 {
		t.Fatalf("the write deleted rows: %d left", got)
	}
	// And a temporary file from an even earlier stop.
	stale := filepath.Join(filepath.Dir(g.archivePath("2026-12-02")), ".calls-2026-12-02-123.tmp")
	if err := os.WriteFile(stale, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := g.Prune(ctx, 0); err != nil || n != 3 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Fatal("the temporary file was left")
	}
	_, recs := readArchive(t, g, "2026-12-02")
	ids := map[int64]int{}
	for _, r := range recs {
		ids[r.ID]++
	}
	if len(recs) != 3 || len(ids) != 3 {
		t.Fatalf("records %+v", recs)
	}
	if got := rowCount(t, g); got != 0 {
		t.Fatalf("%d rows left", got)
	}

	// A late row of the same day: added, the others kept.
	if err := g.Record(ctx, Call{At: day.Add(time.Hour), KeyName: "k", Tool: "fake.upper", Status: StatusOK}); err != nil {
		t.Fatal(err)
	}
	if n, err := g.Prune(ctx, 0); err != nil || n != 1 {
		t.Fatalf("late row: %d, %v", n, err)
	}
	if _, recs := readArchive(t, g, "2026-12-02"); len(recs) != 4 || recs[3].Tool != "fake.upper" {
		t.Fatalf("after the late row %+v", recs)
	}
}

// An archive file that cannot be read is set aside, never deleted: the
// day gets a new file, later days are archived too, and the health check
// says so until the operator moves the file away.
func TestPruneArchiveUnreadableSetAside(t *testing.T) {
	g, _ := archiveGateway(t)
	ctx := context.Background()
	for _, d := range []int{3, 4} {
		if err := g.Record(ctx, Call{At: time.Date(2026, 12, d, 8, 0, 0, 0, time.UTC), KeyName: "k", Tool: "fake.echo", Status: StatusOK}); err != nil {
			t.Fatal(err)
		}
	}
	path := g.archivePath("2026-12-03")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := g.Prune(ctx, 0)
	if n != 2 || err == nil || !strings.Contains(err.Error(), "was not readable") {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if got := rowCount(t, g); got != 0 {
		t.Fatalf("%d rows left", got)
	}
	aside, _ := filepath.Glob(path + ".unreadable-*")
	if len(aside) != 1 {
		t.Fatalf("set aside: %v", aside)
	}
	if b, _ := os.ReadFile(aside[0]); string(b) != "not gzip" {
		t.Fatal("the unreadable file was changed")
	}
	for _, day := range []string{"2026-12-03", "2026-12-04"} {
		if _, recs := readArchive(t, g, day); len(recs) != 1 {
			t.Fatalf("%s: %+v", day, recs)
		}
	}
	found, _ := g.findArchiveProblems(ctx, g.now(), nil)
	if len(found) != 1 || found[0].kind != model.ProblemArchiveFailed || !strings.Contains(found[0].detail, "was not readable") {
		t.Fatalf("problems %+v", found)
	}
	// The next sweep is clean, but the file set aside keeps the problem.
	if n, err := g.Prune(ctx, 0); err != nil || n != 0 {
		t.Fatalf("second sweep %d, %v", n, err)
	}
	found, _ = g.findArchiveProblems(ctx, g.now(), nil)
	if len(found) != 1 || found[0].kind != model.ProblemArchiveFailed || !strings.Contains(found[0].detail, "set aside") {
		t.Fatalf("problems after %+v", found)
	}
	os.Remove(aside[0])
	if found, _ := g.findArchiveProblems(ctx, g.now(), nil); len(found) != 0 {
		t.Fatalf("still %+v", found)
	}
}

// A day that cannot be written keeps its rows in the database, and the
// health check says why.
func TestPruneArchiveWriteFailureKeepsRows(t *testing.T) {
	g, _ := archiveGateway(t)
	ctx := context.Background()
	if err := g.Record(ctx, Call{At: time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC), KeyName: "k", Tool: "fake.echo", Status: StatusOK}); err != nil {
		t.Fatal(err)
	}
	// A plain file where the year's folder should be.
	if err := os.MkdirAll(filepath.Join(g.opts.ArchiveDir, "calls"), 0o750); err != nil {
		t.Fatal(err)
	}
	year := filepath.Join(g.opts.ArchiveDir, "calls", "2026")
	if err := os.WriteFile(year, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := g.Prune(ctx, 0); err == nil || n != 0 || !strings.Contains(err.Error(), "2026-12-03") {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if got := rowCount(t, g); got != 1 {
		t.Fatalf("%d rows left, want 1", got)
	}
	found, _ := g.findArchiveProblems(ctx, g.now(), nil)
	if len(found) != 1 || found[0].kind != model.ProblemArchiveFailed || !strings.Contains(found[0].detail, "data volume") {
		t.Fatalf("problems %+v", found)
	}
	os.Remove(year)
	if n, err := g.Prune(ctx, 0); err != nil || n != 1 {
		t.Fatalf("after the fix %d, %v", n, err)
	}
	if found, _ := g.findArchiveProblems(ctx, g.now(), nil); len(found) != 0 {
		t.Fatalf("still %+v", found)
	}
}

// A row in the first fraction of a second of the cut day is not older
// than the cut: its day is not archived early.
func TestPruneArchiveFirstSecondOfCutDay(t *testing.T) {
	g, _ := archiveGateway(t) // now 2026-12-20 12:00, 7 days kept: the cut is 2026-12-13
	ctx := context.Background()
	for _, at := range []time.Time{
		time.Date(2026, 12, 12, 23, 59, 59, 999000000, time.UTC),
		time.Date(2026, 12, 13, 0, 0, 0, 123000000, time.UTC),
		time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC),
	} {
		if err := g.Record(ctx, Call{At: at, KeyName: "k", Tool: "fake.echo", Status: StatusOK}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := g.Prune(ctx, 0); err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want only the row of 12-12", n, err)
	}
	if _, err := os.Stat(g.archivePath("2026-12-13")); err == nil {
		t.Fatal("2026-12-13 was archived early")
	}
	if got := rowCount(t, g); got != 2 {
		t.Fatalf("%d rows left, want 2", got)
	}
	if days, err := g.store.CallDaysBefore("2026-12-13"); err != nil || len(days) != 0 {
		t.Fatalf("days before the cut %v, %v", days, err)
	}
}

// Without an archive folder (development), rows are deleted as before.
func TestPruneWithoutArchiveDeletes(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	g := rollupGateway(t, 7, clock)
	ctx := context.Background()
	g.Record(ctx, Call{At: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC), KeyName: "k", Tool: "fake.echo", Status: StatusOK})
	if n, err := g.Prune(ctx, 0); err != nil || n != 1 {
		t.Fatalf("%d, %v", n, err)
	}
}

// Over 1 GiB (lowered here), the archive is a problem for the operator;
// the gateway deletes nothing of it.
func TestArchiveSizeProblem(t *testing.T) {
	g, _ := archiveGateway(t)
	ctx := context.Background()
	if found, _ := g.findArchiveProblems(ctx, g.now(), nil); len(found) != 0 {
		t.Fatalf("an empty archive: %+v", found)
	}
	defer func(old int64) { archiveWarnBytes = old }(archiveWarnBytes)
	archiveWarnBytes = 100
	path := g.archivePath("2026-11-01")
	os.MkdirAll(filepath.Dir(path), 0o750)
	if err := os.WriteFile(path, make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if found, _ := g.findArchiveProblems(ctx, g.now(), nil); len(found) != 0 {
		t.Fatalf("at the limit: %+v", found)
	}
	if err := os.WriteFile(path, make([]byte, 101), 0o600); err != nil {
		t.Fatal(err)
	}
	found, _ := g.findArchiveProblems(ctx, g.now(), nil)
	if len(found) != 1 || found[0].kind != model.ProblemArchiveSize || found[0].base != "archive:size" ||
		!strings.Contains(found[0].detail, "never deletes it") || !strings.Contains(found[0].detail, filepath.Join(g.opts.ArchiveDir, "calls")) {
		t.Fatalf("problems %+v", found)
	}
	if problemMessages[model.ProblemArchiveSize] == "" || problemMessages[model.ProblemArchiveFailed] == "" {
		t.Fatal("no alert message for the archive's problems")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("the archive was touched")
	}
}

// The archive key comes from the master key: the same for the same key.
func TestArchiveKeyFrom(t *testing.T) {
	a, b := ArchiveKeyFrom([]byte("master-one-0123456789abcdef01234")), ArchiveKeyFrom([]byte("master-two-0123456789abcdef01234"))
	if len(a) != 32 || string(a) == string(b) || string(a) != string(ArchiveKeyFrom([]byte("master-one-0123456789abcdef01234"))) {
		t.Fatal("archive keys")
	}
	if _, err := New(nil, Options{ArchiveDir: t.TempDir()}); err == nil {
		t.Fatal("an archive without its key was taken")
	}
}
