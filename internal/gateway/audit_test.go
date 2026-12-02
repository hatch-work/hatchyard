package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSummarizeTruncatesLongStrings(t *testing.T) {
	long := strings.Repeat("a", 250)
	out := Summarize(json.RawMessage(`{"text":"` + long + `","n":1}`))
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("summary is not JSON: %v: %s", err, out)
	}
	s := m["text"].(string)
	if len([]rune(s)) != 201 || !strings.HasSuffix(s, "…") || !strings.HasPrefix(s, "aaaa") {
		t.Fatalf("truncated = %q (len %d)", s, len([]rune(s)))
	}
	if m["n"] != float64(1) {
		t.Fatalf("other values changed: %v", m)
	}
}

func TestSummarizeRedactsByKeyAndByValue(t *testing.T) {
	in := `{
	  "token": "abc", "Password": "p", "api_key": "k", "Authorization": "Bearer x", "cookie": "c", "secretThing": "s", "passwd": "pw",
	  "ok": "hy_abcdefghijklmnopqrstuvwxyz0123456789ABCDEF",
	  "gh": "ghp_abcdefghijklmnopqrstuvwxyz0123456789",
	  "ant": "sk-ant-api03-abcdefghijklmnopqrstuvwxyz",
	  "slack": "xoxb-1234567890-abcdefghijkl",
	  "jwt": "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig",
	  "plain": "hello", "n": 2, "list": ["hy_abcdefghijklmnopqrstuvwxyz0123456789ABCDEF", "fine"],
	  "nested": {"inner_token": "zzz", "name": "x"}
	}`
	out := Summarize(json.RawMessage(in))
	for _, leaked := range []string{`"abc"`, `"p"`, `"k"`, "Bearer x", `"c"`, `"s"`, `"pw"`, "hy_abc", "ghp_", "sk-ant", "xoxb-", "eyJhbGci", "zzz"} {
		if strings.Contains(out, leaked) {
			t.Errorf("summary leaks %q: %s", leaked, out)
		}
	}
	for _, kept := range []string{`"plain":"hello"`, `"n":2`, `"fine"`, `"name":"x"`} {
		if !strings.Contains(out, kept) {
			t.Errorf("summary lost %q: %s", kept, out)
		}
	}
	if strings.Count(out, "[redacted]") < 12 {
		t.Fatalf("expected at least 12 redactions: %s", out)
	}
}

func TestSummarizeHandlesEmptyAndInvalid(t *testing.T) {
	if got := Summarize(nil); got != "" {
		t.Fatalf("nil → %q", got)
	}
	if got := Summarize(json.RawMessage(`{"a":`)); got != "[invalid json]" {
		t.Fatalf("invalid → %q", got)
	}
	if got := Summarize(json.RawMessage(`"just a string"`)); got != `"just a string"` {
		t.Fatalf("scalar → %q", got)
	}
}

func TestRecordCallsAndPrune(t *testing.T) {
	g := newTestGateway(t)
	ctx := context.Background()
	now := time.Now()
	g.Record(ctx, Call{At: now.Add(-100 * 24 * time.Hour), KeyName: "old", Tool: "fake.echo", Status: StatusOK})
	g.Record(ctx, Call{KeyName: "claude", Tool: "fake.echo", Status: StatusRefused, Error: "the key claude has no grant for fake.echo"})
	g.Record(ctx, Call{KeyName: "claude", Tool: "fake.upper", Status: StatusOK, DurationMS: 5})
	calls, err := g.Calls(ctx, CallFilter{KeyName: "claude"})
	if err != nil || len(calls) != 2 || calls[0].Tool != "fake.upper" || calls[0].At.IsZero() {
		t.Fatalf("calls = %+v, %v", calls, err)
	}
	n, err := g.Prune(ctx, 90)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want 1", n, err)
	}
	all, _ := g.Calls(ctx, CallFilter{})
	if len(all) != 2 {
		t.Fatalf("after prune = %d rows", len(all))
	}
}
