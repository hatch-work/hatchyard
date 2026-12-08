package gateway

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// FuzzParseGrant: a grant is accepted only as "operator", "observer" or
// "<bundle>:<scope>" of names, and splits back to exactly its text.
func FuzzParseGrant(f *testing.F) {
	for _, s := range []string{"gitea:read", "argo-cd:deploy", OperatorGrant, ObserverGrant, "gitea", "Gitea:read", "gitea:Read Write", "gitea:", ":read", "a:b:c", "a:b\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		bundle, scope, err := ParseGrant(s)
		if err != nil {
			if bundle != "" || scope != "" {
				t.Fatalf("ParseGrant(%q) refused but gave %q %q", s, bundle, scope)
			}
			return
		}
		if bundle == "" {
			if scope != s || (s != OperatorGrant && s != ObserverGrant) {
				t.Fatalf("ParseGrant(%q) = %q %q", s, bundle, scope)
			}
			return
		}
		if bundle+":"+scope != s || !namePattern.MatchString(bundle) || !namePattern.MatchString(scope) {
			t.Fatalf("ParseGrant(%q) = %q %q", s, bundle, scope)
		}
	})
}

// FuzzParseWait: ?wait= from the agent is accepted only as a duration from
// 0 to MaxInstallWait, and a whole number of seconds means that many
// seconds (a number so big it overflows must not wrap round into range).
func FuzzParseWait(f *testing.F) {
	for _, s := range []string{"", "30", "30s", "1m", "61s", "-1", "1h", "0", "18446744074", "9223372037", "1e3", "+5", " 5"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		d, err := parseWait(s)
		if err != nil {
			return
		}
		if d < 0 || d > MaxInstallWait {
			t.Fatalf("parseWait(%q) = %v", s, d)
		}
		if _, perr := time.ParseDuration(s); perr != nil && s != "" {
			n, nerr := strconv.Atoi(s)
			if nerr != nil || time.Duration(n) != d/time.Second || d%time.Second != 0 {
				t.Fatalf("parseWait(%q) = %v, want %s seconds", s, d, strings.TrimSpace(s))
			}
		}
	})
}
