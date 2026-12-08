package console

import (
	"net/url"
	"strings"
	"testing"
)

// FuzzSafeNext: whatever sign-in is handed as next, safeNext returns either
// "" or the input unchanged, and what it returns is a path on the console
// itself: one leading "/" (never "//" or "/\"), no scheme, host or user, no
// control character or backslash a browser would rewrite, and never a
// sign-in or sign-out page.
func FuzzSafeNext(f *testing.F) {
	for _, s := range []string{
		"/marketplace/tools/argocd", "/marketplace?kind=apps&q=db", "/", "", "marketplace",
		"//evil.example", `/\evil.example`, `/x\y`, "https://evil.example/", "http:/evil",
		"javascript:alert(1)", "/a\r\nLocation: x", "/a\x00", "/signin", "/signout",
		"/signout-everywhere", "/signin?x=1", "/%2f%2fevil.example", "/\t/evil.example",
		"/a#//evil", "/a?//evil", "/@evil.example", "/..//evil", "/\u3000/evil",
		"/" + strings.Repeat("a", 600),
	} {
		f.Add(s)
	}
	base, _ := url.Parse("https://console.example.test/account")
	f.Fuzz(func(t *testing.T, next string) {
		got := safeNext(next)
		if got == "" {
			return
		}
		if got != next {
			t.Fatalf("safeNext(%q) = %q, want the input or nothing", next, got)
		}
		if len(got) > maxNext || got[0] != '/' || (len(got) > 1 && (got[1] == '/' || got[1] == '\\')) {
			t.Fatalf("safeNext(%q) is not a single-slash path", next)
		}
		for _, c := range got {
			if c < 0x20 || c == 0x7f || c == '\\' {
				t.Fatalf("safeNext(%q) keeps %q", next, c)
			}
		}
		u, err := url.Parse(got)
		if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
			t.Fatalf("safeNext(%q) parses as %#v (%v)", next, u, err)
		}
		if r := base.ResolveReference(u); r.Scheme != base.Scheme || r.Host != base.Host || r.User != nil {
			t.Fatalf("safeNext(%q) leaves the console: %s", next, r)
		}
		switch u.Path {
		case "/signin", "/signout", "/signout-everywhere":
			t.Fatalf("safeNext(%q) returns to %s", next, u.Path)
		}
	})
}
