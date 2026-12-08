package obs

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzCheckDSN: CheckDSN never panics, and whatever it accepts is safe to
// paste into a shell script or a unit file: short, printable ASCII without
// quotes, $, backslash or backtick, and an https URL with a host. Its error
// never repeats the value.
func FuzzCheckDSN(f *testing.F) {
	for _, s := range []string{
		"", "https://public@o1.ingest.example.com/1", "https://public:pw@sentry.example.com:8443/42",
		"http://public@sentry.example.com/1", "public@sentry.example.com/1", "https:///1",
		"https://public@sentry.example.com/1\nrm", "https://public@sentry.example.com/$1",
		"https://public@sentry.example.com/é", "https://[::1]:80/1", "https://%zz@x/1",
		"https://public@sentry.example.com/" + strings.Repeat("1", 512),
	} {
		f.Add(s)
	}
	// The error texts are fixed, so they cannot repeat the value.
	fixed := map[string]bool{}
	for _, bad := range []string{strings.Repeat("a", MaxDSNLength+1), " ", "http://x"} {
		fixed[CheckDSN(bad).Error()] = true
	}
	f.Fuzz(func(t *testing.T, dsn string) {
		err := CheckDSN(dsn)
		if err != nil {
			if !fixed[err.Error()] {
				t.Fatalf("unexpected error text (may repeat the value): %v", err)
			}
			return
		}
		if dsn == "" {
			return
		}
		if len(dsn) > MaxDSNLength {
			t.Fatalf("accepted %d bytes", len(dsn))
		}
		for i := 0; i < len(dsn); i++ {
			c := dsn[i]
			if c <= ' ' || c >= 0x7f || strings.IndexByte("'\"\\$`", c) >= 0 {
				t.Fatalf("accepted byte %q in %q", c, dsn)
			}
		}
		u, perr := url.Parse(dsn)
		if perr != nil || u.Scheme != "https" || u.Host == "" {
			t.Fatalf("accepted %q, which is not an https URL with a host", dsn)
		}
	})
}

var traceparentShape = regexp.MustCompile(`^[0-9a-f]{2}-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$`)

// FuzzParseTraceparent: never panics; an accepted header is exactly the
// W3C shape with a non-zero trace and parent and a version other than ff,
// the returned ID is the header's second field, and Traceparent(id) parses
// back to the same ID.
func FuzzParseTraceparent(f *testing.F) {
	for _, s := range []string{
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"", "00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01",
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-00",
		"0A-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, h string) {
		id, ok := ParseTraceparent(h)
		if !ok {
			if id != "" {
				t.Fatalf("rejected %q but returned %q", h, id)
			}
			return
		}
		if !traceparentShape.MatchString(h) || strings.HasPrefix(h, "ff-") {
			t.Fatalf("accepted malformed header %q", h)
		}
		if id != h[3:35] || isZeros(id) || isZeros(h[36:52]) {
			t.Fatalf("ParseTraceparent(%q) = %q", h, id)
		}
		back, ok := ParseTraceparent(Traceparent(id))
		if !ok || back != id {
			t.Fatalf("round trip of %q gave (%q, %v)", id, back, ok)
		}
	})
}

var longHex = regexp.MustCompile(`[0-9A-Fa-f]{32,}`)

func scrubSeeds(f *testing.F) {
	for _, s := range []string{
		"install 3 finished in 12s",
		"/var/lib/hatchyard/data/backups/latest",
		"550e8400-e29b-41d4-a716-446655440000",
		"https://git.example.com/acme/shop.git",
		"connect postgres://u:p@db.example.com/d: refused",
		"https://admin:pw@git.example.com/x",
		"auth: token qQxbRtVwZpLmNcKeHyFdGsJaUoIvBnMxErTyWuPlKjh rejected",
		"login for admin@example.com from 192.0.2.10:443 and [2001:db8::1]:80 at 12:30:45",
		"4bf92f3577b34da6a3ce929d0e0e4736",
		"1.2.3.4.5.6.7.8 ::1 fe80::1%eth0 a@b.co",
		"://a:b@://c:d@x",
	} {
		f.Add(s)
	}
}

// FuzzScrubSecrets: never panics, is idempotent, and leaves no run of 32 or
// more hex digits behind.
func FuzzScrubSecrets(f *testing.F) {
	scrubSeeds(f)
	f.Fuzz(func(t *testing.T, s string) {
		once := scrubSecrets(s)
		if twice := scrubSecrets(once); twice != once {
			t.Fatalf("not idempotent:\n in    %q\n once  %q\n twice %q", s, once, twice)
		}
		if m := longHex.FindString(once); m != "" {
			t.Fatalf("scrubSecrets(%q) = %q keeps hex run %q", s, once, m)
		}
	})
}

// FuzzScrubPII: scrubPII (HidePII) never panics and is idempotent, and the
// combined Sentry scrub (scrubText) is idempotent too.
func FuzzScrubPII(f *testing.F) {
	scrubSeeds(f)
	f.Fuzz(func(t *testing.T, s string) {
		once := HidePII(s)
		if twice := HidePII(once); twice != once {
			t.Fatalf("scrubPII not idempotent:\n in    %q\n once  %q\n twice %q", s, once, twice)
		}
		if utf8.ValidString(s) && !utf8.ValidString(once) {
			t.Fatalf("scrubPII broke UTF-8: %q -> %q", s, once)
		}
		text := scrubText(s)
		if again := scrubText(text); again != text {
			t.Fatalf("scrubText not idempotent:\n in    %q\n once  %q\n twice %q", s, text, again)
		}
	})
}
