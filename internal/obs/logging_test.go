package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testRequestID = "0123456789abcdef"

func TestValidRequestID(t *testing.T) {
	if !ValidRequestID(testRequestID) || !ValidRequestID(NewRequestID()) {
		t.Fatal("a good request ID was refused")
	}
	for _, bad := range []string{"", "0123456789ABCDEF", "0123456789abcde", "0123456789abcdef0", "0123456789abcdeg", " 123456789abcdef"} {
		if ValidRequestID(bad) {
			t.Fatalf("%q was taken", bad)
		}
		if got := RequestID(WithRequestID(context.Background(), bad)); got != "" {
			t.Fatalf("WithRequestID kept %q", got)
		}
	}
	if a, b := NewRequestID(), NewRequestID(); a == b {
		t.Fatal("two new request IDs are the same")
	}
}

// setupJSON makes obs the slog default for the test and returns its output.
func setupJSON(t *testing.T) (*slog.Logger, *bytes.Buffer) {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var out bytes.Buffer
	logger, shutdown := Setup(Options{Component: "gateway", Version: "v1", Format: "json", Out: &out})
	t.Cleanup(shutdown)
	return logger, &out
}

func jsonLines(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("not JSON: %q", l)
		}
		lines = append(lines, m)
	}
	return lines
}

// Every line written with a context that carries a request ID has
// request_id, once, even when the context's attrs or the record name
// keys of their own.
func TestLinesCarryTheRequestID(t *testing.T) {
	logger, out := setupJSON(t)
	ctx := WithAttrs(WithRequestID(context.Background(), testRequestID), slog.String("app", "from-context"), slog.String("kind", "deploy"))
	logger.InfoContext(ctx, "one", "app", "from-record")
	logger.Info("two")
	lines := jsonLines(t, out)
	if lines[0]["request_id"] != testRequestID || lines[0]["app"] != "from-record" || lines[0]["kind"] != "deploy" {
		t.Fatalf("line one: %v", lines[0])
	}
	if strings.Count(strings.Split(out.String(), "\n")[0], `"app"`) != 1 {
		t.Fatalf("app twice: %s", out.String())
	}
	if _, ok := lines[1]["request_id"]; ok {
		t.Fatalf("a line without a request has one: %v", lines[1])
	}
}

// The log ring keeps the last 1000 Warn+ records, newest first, filters
// by level, and holds them scrubbed as the lines are.
func TestLogRingSizeOrderLevelAndScrubbing(t *testing.T) {
	logger, _ := setupJSON(t)
	ctx := WithRequestID(context.Background(), testRequestID)
	for i := range 1100 {
		logger.WarnContext(ctx, fmt.Sprintf("w%d", i))
		if i%100 == 0 {
			logger.Error(fmt.Sprintf("e%d", i), slog.String("password", "hunter2-hunter2"), slog.String("note", "postgres://u:p4ss@db.example.com/x"))
		}
		logger.Info("info line")
	}
	all := RecentLogs(slog.LevelWarn, 0)
	if len(all) != 1000 {
		t.Fatalf("%d records, want 1000", len(all))
	}
	if all[0].Message != "w1099" || all[0].RequestID != testRequestID || all[0].Level != slog.LevelWarn {
		t.Fatalf("newest: %+v", all[0])
	}
	for i := 1; i < len(all); i++ {
		if all[i].Time.After(all[i-1].Time) {
			t.Fatalf("not newest first at %d", i)
		}
		if all[i].Message == "info line" {
			t.Fatal("an Info record was kept")
		}
	}
	errs := RecentLogs(slog.LevelError, 0)
	// e0 and e100 went out with the oldest records.
	if len(errs) != 9 || errs[0].Message != "e1000" || errs[8].Message != "e200" {
		t.Fatalf("errors: %d, first %q", len(errs), errs[0].Message)
	}
	if errs[0].Attrs["password"] != hiddenText || strings.Contains(errs[0].Attrs["note"], "p4ss") {
		t.Fatalf("not scrubbed: %v", errs[0].Attrs)
	}
	if got := RecentLogs(slog.LevelWarn, 5); len(got) != 5 || got[0].Message != "w1099" {
		t.Fatalf("limit 5: %d", len(got))
	}
	// A copy: changing it changes nothing kept.
	errs[0].Attrs["password"] = "changed"
	if RecentLogs(slog.LevelError, 1)[0].Attrs["password"] != hiddenText {
		t.Fatal("RecentLogs shares its maps with the ring")
	}
}

func TestSafelyLogsAPanicWithItsStack(t *testing.T) {
	_, out := setupJSON(t)
	ctx := WithRequestID(context.Background(), testRequestID)
	if !Safely(ctx, "the test job", func() { panic("a secret-ish value") }) {
		t.Fatal("Safely did not report the panic")
	}
	if Safely(ctx, "the test job", func() {}) {
		t.Fatal("Safely reported a panic that did not happen")
	}
	m := jsonLines(t, out)[0]
	if m["msg"] != "the test job failed unexpectedly" || m["level"] != "ERROR" || m["request_id"] != testRequestID ||
		m["kind"] != "panic" || m["panic"] != "a value of type string" || !strings.Contains(m["stack"].(string), "goroutine") {
		t.Fatalf("panic line: %v", m)
	}
	if strings.Contains(out.String(), "secret-ish") {
		t.Fatal("the panic's value was logged")
	}
}

// KeepRunning starts a job again after a panic, and stops when it returns.
func TestKeepRunningRestartsAfterAPanic(t *testing.T) {
	setupJSON(t)
	old := restartPause
	restartPause = time.Millisecond
	t.Cleanup(func() { restartPause = old })
	var runs atomic.Int32
	done := make(chan struct{})
	go func() {
		KeepRunning(context.Background(), "the test worker", func(context.Context) {
			if runs.Add(1) < 3 {
				panic("boom")
			}
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("KeepRunning did not return")
	}
	if runs.Load() != 3 {
		t.Fatalf("%d runs, want 3", runs.Load())
	}
	if n := len(RecentLogs(slog.LevelError, 0)); n != 2 {
		t.Fatalf("%d panic lines, want 2", n)
	}
}
