package obs

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
	"testing"
)

func TestParseTraceparentValid(t *testing.T) {
	id, ok := ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if !ok || id != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("got (%q, %v), want the trace ID and true", id, ok)
	}
}

func TestParseTraceparentRejects(t *testing.T) {
	cases := map[string]string{
		"empty":            "",
		"all-zero trace":   "00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"upper-case trace": "00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01",
		"three parts":      "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7",
		"five parts":       "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-00",
		"version ff":       "ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"over 55 chars":    "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01x",
		"10 KB long":       "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" + strings.Repeat("a", 10<<10),
		"short trace":      "00-4bf92f3577b34da6a3ce929d0e0e473-00f067aa0ba902b7-01",
		"non-hex trace":    "00-4bf92f3577b34da6a3ce929d0e0e47zz-00f067aa0ba902b7-01",
		"all-zero parent":  "00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",
		"bad flags":        "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-0g",
		"upper version":    "0A-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			if id, ok := ParseTraceparent(h); ok || id != "" {
				t.Fatalf("ParseTraceparent accepted %q: got (%q, %v)", h, id, ok)
			}
		})
	}
}

func TestNewTraceID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for range 1000 {
		id := NewTraceID()
		if !re.MatchString(id) {
			t.Fatalf("NewTraceID() = %q, want 32 lower-case hex digits", id)
		}
		if id == strings.Repeat("0", 32) {
			t.Fatal("NewTraceID() returned all zeros")
		}
	}
}

func TestTraceparentRoundTrip(t *testing.T) {
	id := NewTraceID()
	h := Traceparent(id)
	if !regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`).MatchString(h) {
		t.Fatalf("Traceparent(%q) = %q, want version 00 and flags 01", id, h)
	}
	got, ok := ParseTraceparent(h)
	if !ok || got != id {
		t.Fatalf("round trip: got (%q, %v), want (%q, true)", got, ok, id)
	}
}

func TestTraceContext(t *testing.T) {
	ctx := context.Background()
	if TraceID(ctx) != "" {
		t.Fatal("empty context has a trace ID")
	}
	ctx = WithTrace(ctx, "4bf92f3577b34da6a3ce929d0e0e4736")
	if got := TraceID(ctx); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("TraceID = %q", got)
	}
	ctx = WithAttrs(ctx, slog.String("install_id", "i1"))
	ctx = WithAttrs(ctx, slog.String("account_id", "a1"))
	got := ctxAttrs(ctx)
	if len(got) != 2 || got[0].Key != "install_id" || got[1].Key != "account_id" {
		t.Fatalf("ctxAttrs = %v, want install_id then account_id", got)
	}
}
