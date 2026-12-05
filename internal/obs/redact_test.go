package obs

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestRedactKeys(t *testing.T) {
	hidden := []string{"password", "api_key", "Authorization", "GITEA_TOKEN", "value", "dsn", "session_cookie", "client_secret", "credentials", "passwd"}
	for _, k := range hidden {
		t.Run(k, func(t *testing.T) {
			got := redactAttr(slog.String(k, "s3cr3t"))
			if got.Value.String() != hiddenText {
				t.Fatalf("%s = %q, want %q", k, got.Value.String(), hiddenText)
			}
		})
	}
	kept := []string{"trace_id", "install_id", "account_id", "request_id", "order_id", "path", "component"}
	for _, k := range kept {
		t.Run(k, func(t *testing.T) {
			got := redactAttr(slog.String(k, "x1"))
			if got.Value.String() != "x1" {
				t.Fatalf("%s = %q, want it kept", k, got.Value.String())
			}
		})
	}
}

func TestRedactNestedGroups(t *testing.T) {
	a := slog.Group("req", slog.String("path", "/x"), slog.Group("auth", slog.String("token", "abc")))
	got := redactAttr(a)
	outer := got.Value.Group()
	if outer[0].Value.String() != "/x" {
		t.Fatalf("path = %q, want kept", outer[0].Value.String())
	}
	inner := outer[1].Value.Group()
	if inner[0].Value.String() != hiddenText {
		t.Fatalf("nested token = %q, want hidden", inner[0].Value.String())
	}

	// A group whose own key is secret is hidden as a whole.
	got = redactAttr(slog.Group("credentials", slog.String("user", "u")))
	if got.Value.String() != hiddenText {
		t.Fatalf("credentials group = %v, want hidden", got.Value)
	}
}

func TestRedactErrorText(t *testing.T) {
	hexRun := "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b"     // 40 hex chars
	b64Run := "dGhpcyBpcyBhIHNlY3JldCB2YWx1ZSBmb3IgdGVzdHM=" // base64 with mixed case and digits
	for name, secret := range map[string]string{"hex": hexRun, "base64": b64Run} {
		t.Run(name, func(t *testing.T) {
			err := errors.New("vault: open failed for " + secret + ": bad seal")
			got := redactAttr(slog.Any("err", err)).Value.String()
			if strings.Contains(got, secret) {
				t.Fatalf("err text kept the secret: %q", got)
			}
			if !strings.Contains(got, hiddenText) || !strings.Contains(got, "vault: open failed for") {
				t.Fatalf("err text = %q, want the secret replaced by %q", got, hiddenText)
			}
		})
	}
}

func TestScrubKeepsOrdinaryText(t *testing.T) {
	for _, s := range []string{
		"install 3 finished in 12s",
		"/var/lib/hatchyard/data/backups/latest",
		"550e8400-e29b-41d4-a716-446655440000",
		"https://git.example.com/acme/shop.git",
	} {
		if got := scrubSecrets(s); got != s {
			t.Errorf("scrubSecrets(%q) = %q, want unchanged", s, got)
		}
	}
}

func TestRedactKeepsTraceIDValue(t *testing.T) {
	id := "4bf92f3577b34da6a3ce929d0e0e4736"
	if got := redactAttr(slog.String("trace_id", id)).Value.String(); got != id {
		t.Fatalf("trace_id = %q, want %q", got, id)
	}
}

func TestScrubPII(t *testing.T) {
	in := "login for admin@example.com from 192.0.2.10:443 and [2001:db8::1]:80 at 12:30:45"
	got := scrubPII(in)
	for _, bad := range []string{"admin@example.com", "192.0.2.10", "2001:db8::1"} {
		if strings.Contains(got, bad) {
			t.Fatalf("scrubPII kept %q: %q", bad, got)
		}
	}
	if !strings.Contains(got, "12:30:45") {
		t.Fatalf("scrubPII removed a time of day: %q", got)
	}
}

func TestScrubBase64URLTokenWithoutDigits(t *testing.T) {
	// 43 chars, base64.RawURLEncoding of 32 bytes, with no digit.
	tok := "qQxbRtVwZpLmNcKeHyFdGsJaUoIvBnMxErTyWuPlKjh"
	if len(tok) != 43 {
		t.Fatalf("test token is %d chars, want 43", len(tok))
	}
	got := redactAttr(slog.Any("err", errors.New("auth: token "+tok+" rejected"))).Value.String()
	if strings.Contains(got, tok) || !strings.Contains(got, hiddenText) {
		t.Fatalf("err text = %q, want the token hidden", got)
	}
}

func TestScrubURLCredentials(t *testing.T) {
	got := scrubSecrets("connect postgres://u:p@db.example.com/d: refused")
	want := "connect postgres://" + hiddenText + "@db.example.com/d: refused"
	if got != want {
		t.Fatalf("scrubSecrets = %q, want %q", got, want)
	}
	// Local log lines get it too.
	if v := redactAttr(slog.String("dest", "https://admin:pw@git.example.com/x")).Value.String(); strings.Contains(v, "pw") {
		t.Fatalf("dest = %q, want the password hidden", v)
	}
	// A URL with no password is left alone.
	if s := "https://git.example.com/acme/shop.git"; scrubSecrets(s) != s {
		t.Fatalf("plain URL changed: %q", scrubSecrets(s))
	}
}

// NewRedactHandler applies the same rules to any handler: secret-named
// attrs, long secret-looking runs in messages, and the ctx trace ID, without
// touching the ring of recent errors.
func TestNewRedactHandler(t *testing.T) {
	var out strings.Builder
	before := len(Recent())
	l := slog.New(NewRedactHandler(slog.NewTextHandler(&out, nil))).With("api_key", "s3cr3t-with")
	ctx := WithTrace(context.Background(), "4bf92f3577b34da6a3ce929d0e0e4736")
	l.ErrorContext(ctx, "failed with "+strings.Repeat("ab12", 10), "password", "hunter2", "path", "/x")
	got := out.String()
	for _, secret := range []string{"hunter2", "s3cr3t", strings.Repeat("ab12", 10)} {
		if strings.Contains(got, secret) {
			t.Fatalf("%q reached the output: %s", secret, got)
		}
	}
	for _, want := range []string{"password=[hidden]", "api_key=[hidden]", "path=/x", "trace_id=4bf92f3577b34da6a3ce929d0e0e4736"} {
		if !strings.Contains(got, want) {
			t.Fatalf("output lacks %q: %s", want, got)
		}
	}
	if len(Recent()) != before {
		t.Fatal("a redact-only handler filled the ring of recent errors")
	}
}
