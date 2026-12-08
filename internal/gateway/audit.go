package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxSummaryString = 200
	maxSummaryBytes  = 4096
)

var (
	// secretKeyWords are the words in a key name that mark its value secret.
	secretKeyWords     = map[string]bool{"token": true, "secret": true, "password": true, "passwd": true, "authorization": true, "cookie": true, "key": true, "apikey": true, "auth": true, "credential": true, "credentials": true}
	secretValuePattern = regexp.MustCompile(`^(hy_|ghp_|github_pat_|sk-|sk_live_|sk_test_|rk_live_|xox[abps]-|eyJ[A-Za-z0-9_-]{10,}\.)`)
	// ErrAuditUnavailable is the gateway refusing a call because its audit log
	// cannot be written: a call that cannot be logged is not made.
	ErrAuditUnavailable = errors.New("the gateway cannot write its audit log right now, so the call was not made; the operator needs to look at the gateway's storage")
)

// Summarize turns call arguments into what the audit log may keep: valid JSON
// with long strings cut to 200 characters, anything that looks like a secret
// (by key name or by value shape) replaced with "[redacted]", and the whole
// thing capped at 4 KiB. Nil gives "".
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
	s := string(out)
	if len(s) > maxSummaryBytes {
		// The cap is in bytes; cut back to the start of a character so the
		// summary stays valid UTF-8.
		n := maxSummaryBytes
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n] + "…[cut]"
	}
	return s
}

// secretKey reports whether a JSON key names a secret: it is split on
// underscores, dashes, dots and camel-case, and any part is a secret word.
func secretKey(key string) bool {
	if key == "" {
		return false
	}
	var parts []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			parts = append(parts, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	for i, r := range key {
		switch {
		case r == '_' || r == '-' || r == '.' || r == ' ':
			flush()
		case unicode.IsUpper(r) && i > 0:
			flush()
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	for _, p := range parts {
		if secretKeyWords[p] {
			return true
		}
	}
	return false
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
		if secretKey(key) || secretValuePattern.MatchString(x) {
			return "[redacted]"
		}
		if r := []rune(x); len(r) > maxSummaryString {
			return string(r[:maxSummaryString]) + "…"
		}
		return x
	default:
		if secretKey(key) {
			return "[redacted]"
		}
		return v
	}
}

// scrubError makes error text safe for the audit log and the client: tokens
// are redacted and the text is cut to 500 characters.
func scrubError(s string) string {
	return scrubText(s, 500)
}

// Record appends one audit row. A zero At means now. A failure is reported
// through Options.OnAuditError and returned.
func (g *Gateway) Record(ctx context.Context, c Call) error {
	if c.At.IsZero() {
		c.At = time.Now()
	}
	c.Error = scrubError(c.Error)
	if g.auditBroken.Load() {
		return ErrAuditUnavailable
	}
	if err := g.store.InsertCall(c); err != nil {
		if g.opts.OnAuditError != nil {
			g.opts.OnAuditError(err)
		}
		return ErrAuditUnavailable
	}
	return nil
}

// begin writes the row for a call before it runs, so a call that cannot be
// logged is never made; finish fills in the outcome.
func (g *Gateway) begin(ctx context.Context, c Call) (int64, error) {
	if c.At.IsZero() {
		c.At = time.Now()
	}
	c.Status = StatusStarted
	if g.auditBroken.Load() {
		return 0, ErrAuditUnavailable
	}
	id, err := g.store.InsertCallID(c)
	if err != nil {
		if g.opts.OnAuditError != nil {
			g.opts.OnAuditError(err)
		}
		return 0, ErrAuditUnavailable
	}
	return id, nil
}

func (g *Gateway) finish(ctx context.Context, id int64, status Status, errText string, took time.Duration) {
	if err := g.store.UpdateCall(id, status, scrubError(errText), took.Milliseconds()); err != nil && g.opts.OnAuditError != nil {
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
