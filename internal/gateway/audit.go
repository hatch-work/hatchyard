package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/obs"
)

const (
	maxSummaryString = 200
	maxSummaryBytes  = 4096
)

var (
	// The words in a key name that mark its value secret are
	// model.SecretKeyWords, the list environment variables share.
	secretValuePattern = regexp.MustCompile(`^(hy_|ghp_|github_pat_|sk-|sk_live_|sk_test_|rk_live_|xox[abps]-|eyJ[A-Za-z0-9_-]{10,}\.)`)
	// urlUserinfo is the user name and password a URL may carry, as in
	// https://ana:secret@git.example.com/: everything from the scheme's
	// :// to the last @ before the host ends.
	urlUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://)[^\s/?#"]+@`)
	// ErrAuditUnavailable is the gateway refusing a call because its audit log
	// cannot be written: a call that cannot be logged is not made.
	ErrAuditUnavailable = errors.New("the gateway cannot write its audit log right now, so the call was not made; the operator needs to look at the gateway's storage")
)

// Summarize turns call arguments into what the audit log may keep: valid JSON
// with long strings cut to 200 characters, the user name and password of
// any URL removed, anything that looks like a secret
// (by key name or by value shape) replaced with "[redacted]", and the whole
// thing capped at 4 KiB. Nil gives "".
func Summarize(args json.RawMessage) string {
	return summarize(args, nil)
}

// toolSecretArgs names, per built-in tool, the arguments that carry
// values to keep (a secret setting, a template's inputs): the audit log
// keeps their names, never their values, whatever they are called.
var toolSecretArgs = map[string][]string{
	"apps.install":      {"secrets"},
	"apps.set_secret":   {"value"},
	"templates.install": {"inputs"},
}

// toolEntryArgs names, per built-in tool, the argument that maps variable
// names to {"value", "secret"} entries (env.set). The records keep each
// name and its secret flag, never a value, plain or secret: an observer
// reads the records, and may never read a value.
var toolEntryArgs = map[string]string{
	EnvSetTool: "set",
}

// SummarizeCall is Summarize for a call of tool: its secret arguments
// (toolSecretArgs) and its entries' values (toolEntryArgs) are redacted
// too. Every audit row of a tool call is made with it, also for a call
// that is refused before the tool runs.
func SummarizeCall(tool string, args json.RawMessage) string {
	return summarize(args, toolSecretArgs[tool], toolEntryArgs[tool])
}

// redactEntries keeps of each entry under m[arg] its secret flag (as
// kind) and whether it had a value.
func redactEntries(m map[string]any, arg string) {
	entries, _ := m[arg].(map[string]any)
	for name, x := range entries {
		e, _ := x.(map[string]any)
		kept := map[string]any{}
		// The flag is kept as "kind": a key named secret is redacted
		// whatever it holds.
		if secret, ok := e["secret"].(bool); ok {
			kept["kind"] = "plain"
			if secret {
				kept["kind"] = "secret"
			}
		}
		if _, has := e["value"]; has {
			kept["value"] = "[redacted]"
		}
		entries[name] = kept
	}
}

func summarize(args json.RawMessage, secret []string, entries ...string) string {
	if len(bytes.TrimSpace(args)) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(args, &v); err != nil {
		return "[invalid json]"
	}
	if m, ok := v.(map[string]any); ok {
		for _, arg := range entries {
			if arg != "" {
				redactEntries(m, arg)
			}
		}
		for _, k := range secret {
			switch x := m[k].(type) {
			case nil:
			case map[string]any:
				for n := range x {
					x[n] = "[redacted]"
				}
			default:
				m[k] = "[redacted]"
			}
		}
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
		if slices.Contains(model.SecretKeyWords, p) {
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
			// Under a secret key ("secrets": {...}) every value is
			// secret, whatever its own key says.
			if secretKey(key) {
				m[k] = redact(val, key)
				continue
			}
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
		x = redactUserinfo(x)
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

// redactUserinfo replaces the user name and password of every URL in s
// with [redacted], so https://ana:secret@host/ is kept as
// https://[redacted]@host/.
func redactUserinfo(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	return urlUserinfo.ReplaceAllString(s, "${1}[redacted]@")
}

// scrubError makes error text safe for the audit log and the client: tokens
// and the passwords in URLs are redacted and the text is cut to 500
// characters.
func scrubError(s string) string {
	return scrubText(s, 500)
}

// Record appends one audit row. A zero At means now. A failure is reported
// through Options.OnAuditError and returned.
func (g *Gateway) Record(ctx context.Context, c Call) error {
	if c.At.IsZero() {
		c.At = time.Now()
	}
	withMember(ctx, &c)
	if c.TraceID == "" {
		c.TraceID = obs.TraceID(ctx)
	}
	c.Error = scrubError(c.Error)
	// Summaries built by hand, not by Summarize, too.
	c.ArgsSummary = redactUserinfo(c.ArgsSummary)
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
	if c.TraceID == "" {
		c.TraceID = obs.TraceID(ctx)
	}
	withMember(ctx, &c)
	c.ArgsSummary = redactUserinfo(c.ArgsSummary)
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

// finish fills in a call's outcome. upstreamStatus is the HTTP status the
// tool's API failed with, or 0; responseBytes is how big the answer was.
func (g *Gateway) finish(ctx context.Context, id int64, status Status, errText string, took time.Duration, upstreamStatus int, responseBytes int) {
	if err := g.store.UpdateCall(id, status, scrubError(errText), took.Milliseconds(), upstreamStatus, int64(responseBytes)); err != nil && g.opts.OnAuditError != nil {
		g.opts.OnAuditError(err)
	}
}

// Calls reads the audit log, newest first: no row older than VisibleDays.
func (g *Gateway) Calls(ctx context.Context, f CallFilter) ([]Call, error) {
	g.limitVisible(&f)
	calls, err := g.store.ListCalls(f)
	for i := range calls {
		calls[i].InstallID = g.installID
	}
	return calls, err
}

// MaxCallPage is the most rows one CallPage holds; DefaultCallPage is the
// size when the filter sets none.
const (
	MaxCallPage     = 1000
	DefaultCallPage = 100
)

// CallPage reads one page of the audit log, newest first, for the
// activity dashboard. Pass the page's Next as the filter's Before for the
// following one.
func (g *Gateway) CallPage(ctx context.Context, f CallFilter) (CallPage, error) {
	if f.Limit <= 0 {
		f.Limit = DefaultCallPage
	}
	f.Limit = min(f.Limit, MaxCallPage)
	if f.Days != 0 || f.GroupByKey {
		return CallPage{}, errBadFilter{"days and group are for the numbers (/api/calls/stats), not the list"}
	}
	if _, err := g.scopeKeys(ctx, &f); err != nil {
		return CallPage{}, err
	}
	g.limitVisible(&f)
	calls, next, err := g.store.ListCallsPage(f)
	if err != nil {
		return CallPage{}, err
	}
	for i := range calls {
		calls[i].InstallID = g.installID
	}
	if calls == nil {
		calls = []Call{}
	}
	return CallPage{InstallID: g.installID, Calls: calls, Next: next}, nil
}

// DefaultRetainDays is how long the audit log is kept when nothing else is
// set (policy.yaml's audit.retain_days, or hatchyard serve --retain-days).
const DefaultRetainDays = 90

// RetainDays is how many days of audit log the gateway keeps.
func (g *Gateway) RetainDays() int {
	if g.opts.AuditRetainDays > 0 {
		return g.opts.AuditRetainDays
	}
	return DefaultRetainDays
}

// VisibleDays is how many days of audit log the gateway shows: every read
// of call rows or daily counts through it stops there (audit.visible_days;
// RetainDays when it is not set). Older rows are kept, up to RetainDays,
// for the operator's own analysis, but never returned.
func (g *Gateway) VisibleDays() int {
	if v := g.opts.AuditVisibleDays; v > 0 && v <= g.RetainDays() {
		return v
	}
	return g.RetainDays()
}

// visibleFrom is the oldest time a read may return a row of.
func (g *Gateway) visibleFrom() time.Time {
	return g.now().Add(-time.Duration(g.VisibleDays()) * 24 * time.Hour)
}

// limitVisible narrows f to rows no older than VisibleDays. A filter
// asking only for older rows then matches none, without an error.
func (g *Gateway) limitVisible(f *CallFilter) {
	if from := g.visibleFrom(); f.Since.Before(from) {
		f.Since = from
	}
}

// Prune removes audit rows older than retainDays and returns how many
// went. 0 means the gateway's own setting (RetainDays). It first rolls
// the finished days up into the daily counts and drops counts older than
// MaxCallDays (RollUpCalls); rows of a day not rolled up yet stay until
// it is, so the daily counts never miss a call.
//
// With an ArchiveDir, rows are archived as usage metadata before they are
// deleted (archive.go), a whole UTC day at a time once the day is wholly
// older than retainDays; without one they are only deleted.
func (g *Gateway) Prune(ctx context.Context, retainDays int) (int64, error) {
	if retainDays <= 0 {
		retainDays = g.RetainDays()
	}
	now := g.now()
	keepFrom, rollErr := g.rollUp(now)
	cut := now.Add(-time.Duration(retainDays) * 24 * time.Hour)
	if keepFrom.Before(cut) {
		cut = keepFrom
	}
	var n int64
	var err error
	if g.opts.ArchiveDir == "" {
		n, err = g.store.DeleteCallsBefore(cut)
	} else {
		n, err = g.archiveBefore(ctx, utcDay(cut))
	}
	if rollErr != nil {
		rollErr = fmt.Errorf("the daily call counts could not be updated: %w", rollErr)
	}
	if terr := g.pruneTrafficDays(ctx, now); terr != nil {
		// Not the audit log's: its own message (the caller logs ours as
		// the audit log's).
		g.sleepLog().Error(terr.Error(), "kind", "traffic")
	}
	// The same sweep drops ended incidents past their keep (probe.go).
	incErr := g.pruneIncidents(now)
	if incErr != nil {
		incErr = fmt.Errorf("old incidents could not be pruned: %w", incErr)
	}
	return n, errors.Join(err, rollErr, incErr)
}

// withMember fills in the member and OAuth client of a row made for the
// principal of a console-issued access token (tokens.go): the request's
// principal, when the row names it.
func withMember(ctx context.Context, c *Call) {
	if c.Member != "" {
		return
	}
	if k, ok := keyFrom(ctx); ok && k.Member != "" && k.Name == c.KeyName {
		c.Member, c.ClientID = k.Member, k.ClientID
	}
}
