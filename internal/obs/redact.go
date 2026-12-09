package obs

import (
	"log/slog"
	"net"
	"regexp"
	"strings"
)

// hiddenText replaces every value that must not leave the process.
const hiddenText = "[hidden]"

// secretKey matches attribute keys whose values are hidden. The match is on
// the key, never the value.
var secretKey = regexp.MustCompile(`(?i)secret|token|password|passwd|key|dsn|cookie|authorization|credential|value`)

// idKeys are always kept, value included: they are not secret, and a trace
// ID, an install ID or an app ID (32 hex digits) would otherwise be
// scrubbed as a hex run.
var idKeys = map[string]bool{
	"trace_id":        true,
	"install_id":      true,
	"install":         true,
	"install_request": true,
	"app":             true,
	"account_id":      true,
	"request_id":      true,
	"order_id":        true,
}

var (
	// hexRun is a long run of hex digits: a hash, a key or a token.
	hexRun = regexp.MustCompile(`[0-9A-Fa-f]{32,}`)
	// b64Candidate is a long run of base64 or base64url characters. It counts
	// as a secret only when it mixes upper and lower case, so ordinary
	// lower-case paths and words are left alone.
	b64Candidate = regexp.MustCompile(`[A-Za-z0-9+/_-]{32,}={0,2}`)
	// urlUserinfo is the user:password part of a URL such as
	// postgres://u:p@db.example.com/d.
	urlUserinfo = regexp.MustCompile(`://[^/\s:@]+:[^/\s@]*@`)
)

func isSecretKey(k string) bool {
	return !idKeys[k] && secretKey.MatchString(k)
}

// redactAttr returns a with secret values hidden. Groups are redacted
// recursively; a group whose own key is secret is hidden as a whole. Strings
// and error texts have long hex or base64 runs replaced.
func redactAttr(a slog.Attr) slog.Attr {
	a.Value = a.Value.Resolve()
	if idKeys[a.Key] {
		return a
	}
	if isSecretKey(a.Key) {
		return slog.String(a.Key, hiddenText)
	}
	switch a.Value.Kind() {
	case slog.KindGroup:
		in := a.Value.Group()
		out := make([]slog.Attr, len(in))
		for i, g := range in {
			out[i] = redactAttr(g)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(out...)}
	case slog.KindString:
		return slog.String(a.Key, scrubSecrets(a.Value.String()))
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok && err != nil {
			return slog.String(a.Key, scrubSecrets(err.Error()))
		}
	}
	return a
}

func redactAttrs(in []slog.Attr) []slog.Attr {
	out := make([]slog.Attr, len(in))
	for i, a := range in {
		out[i] = redactAttr(a)
	}
	return out
}

// scrubSecrets replaces credentials in URLs and long hex and base64 runs in s
// with hiddenText. It catches a credential that reached a message or an
// error's text, where key-based redaction cannot see it.
func scrubSecrets(s string) string {
	if strings.Contains(s, "://") {
		s = urlUserinfo.ReplaceAllString(s, "://"+hiddenText+"@")
	}
	if len(s) < 32 {
		return s
	}
	s = hexRun.ReplaceAllString(s, hiddenText)
	return b64Candidate.ReplaceAllStringFunc(s, func(m string) string {
		if looksRandom(m) {
			return hiddenText
		}
		return m
	})
}

func looksRandom(s string) bool {
	var upper, lower bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= 'a' && c <= 'z':
			lower = true
		}
	}
	return upper && lower
}

var (
	emailPat = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`)
	ipv4Pat  = regexp.MustCompile(`\b(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}\b`)
	// ipv6Candidate finds runs that could be IPv6 addresses; net.ParseIP
	// decides, so times of day such as 12:30:45 are left alone.
	ipv6Candidate = regexp.MustCompile(`[0-9A-Fa-f]{0,4}(?::[0-9A-Fa-f]{0,4}){2,7}(?:%[0-9A-Za-z]+)?`)
)

// scrubPII replaces email addresses and IP addresses in s with hiddenText.
// It is applied to everything sent to Sentry.
func scrubPII(s string) string {
	if s == "" {
		return s
	}
	s = emailPat.ReplaceAllString(s, hiddenText)
	s = ipv4Pat.ReplaceAllString(s, hiddenText)
	if strings.Count(s, ":") >= 2 {
		s = ipv6Candidate.ReplaceAllStringFunc(s, func(m string) string {
			addr, _, _ := strings.Cut(m, "%")
			if ip := net.ParseIP(addr); ip != nil && strings.Contains(addr, ":") {
				return hiddenText
			}
			return m
		})
	}
	return s
}

// HidePII hides email and IP addresses in s, as every Sentry event does.
// Pages that show log text, such as the console's Health page, use it too.
func HidePII(s string) string { return scrubPII(s) }
