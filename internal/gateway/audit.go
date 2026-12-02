package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"time"
)

const maxSummaryString = 200

var (
	secretKeyPattern   = regexp.MustCompile(`(?i)(token|secret|password|passwd|key|authorization|cookie)`)
	secretValuePattern = regexp.MustCompile(`^(hy_|ghp_|github_pat_|sk-|xox[abps]-|eyJ[A-Za-z0-9_-]{10,}\.)`)
)

// Summarize turns call arguments into what the audit log may keep: valid JSON
// with long strings cut to 200 characters and anything that looks like a secret
// (by key name or by value shape) replaced with "[redacted]". Nil gives "".
func Summarize(args json.RawMessage) string {
	if len(bytes.TrimSpace(args)) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(args, &v); err != nil {
		return "[invalid json]"
	}
	out, err := json.Marshal(redact(v, ""))
	if err != nil {
		return "[invalid json]"
	}
	return string(out)
}

func redact(v any, key string) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[k] = redact(val, k)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = redact(val, key)
		}
		return out
	case string:
		if (key != "" && secretKeyPattern.MatchString(key)) || secretValuePattern.MatchString(x) {
			return "[redacted]"
		}
		if r := []rune(x); len(r) > maxSummaryString {
			return string(r[:maxSummaryString]) + "…"
		}
		return x
	default:
		if key != "" && secretKeyPattern.MatchString(key) {
			return "[redacted]"
		}
		return v
	}
}

// Record appends one audit row. A zero At means now. Failures to write the
// audit log are not surfaced to the caller of a tool; they are logged by serve.
func (g *Gateway) Record(ctx context.Context, c Call) {
	if c.At.IsZero() {
		c.At = time.Now()
	}
	if err := g.store.InsertCall(c); err != nil && g.opts.OnAuditError != nil {
		g.opts.OnAuditError(err)
	}
}

// Calls reads the audit log, newest first.
func (g *Gateway) Calls(ctx context.Context, f CallFilter) ([]Call, error) {
	return g.store.ListCalls(f)
}

// Prune deletes audit rows older than retainDays and returns how many went.
func (g *Gateway) Prune(ctx context.Context, retainDays int) (int64, error) {
	if retainDays <= 0 {
		retainDays = 90
	}
	return g.store.DeleteCallsBefore(time.Now().Add(-time.Duration(retainDays) * 24 * time.Hour))
}
