package console

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSecurityTxt(t *testing.T) {
	e := newEnvWith(t, "", func(c *Config) { c.AbuseEmail = "abuse@example.com" })
	rec := e.browser("192.0.2.90").do("GET", "/.well-known/security.txt", nil)
	want := "Contact: mailto:abuse@example.com\nExpires: 2027-12-04T00:00:00Z\nPreferred-Languages: en\n"
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("security.txt: %d %q, want %q", rec.Code, rec.Body.String(), want)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("content type %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=86400" {
		t.Errorf("cache control %q", cc)
	}
}

func TestSecurityTxtOffWithoutEmail(t *testing.T) {
	e := newEnv(t, "")
	if rec := e.browser("192.0.2.91").do("GET", "/.well-known/security.txt", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("without an abuse address: %d, want 404", rec.Code)
	}
}

func TestSecurityTxtNeedsNoSession(t *testing.T) {
	e := newEnvWith(t, "", func(c *Config) { c.AbuseEmail = "abuse@example.com" })
	b := e.browser("192.0.2.92")
	if rec := b.do("GET", "/.well-known/security.txt", nil); rec.Code != http.StatusOK || len(b.cookies) != 0 {
		t.Fatalf("signed out: %d, %d cookies", rec.Code, len(b.cookies))
	}
}

func TestAbuseEmailMustBeValid(t *testing.T) {
	for _, bad := range []string{"not-an-email", "A <a@example.com>", "a@example.com\nContact: x"} {
		st := newEnv(t, "").store
		sealer := newEnv(t, "").srv.sealer
		if _, err := New(Config{Store: st, Sealer: sealer, PublicURL: testPublicURL, AbuseEmail: bad}); err == nil ||
			!strings.Contains(err.Error(), "HATCHYARD_ABUSE_EMAIL") {
			t.Errorf("%q: error %v", bad, err)
		}
	}
}

func TestSuspendedBannerNamesSupport(t *testing.T) {
	for _, tc := range []struct {
		email, want string
		down        bool // the gateway does not answer
	}{
		{"", "This workspace is suspended. Contact support.", true},
		{"abuse@example.com", "This workspace is suspended. Contact support at abuse@example.com.", false},
	} {
		e, _ := newNamedEnv(t)
		e.srv.abuseEmail = tc.email
		acct, id := e.readyAcme()
		o := e.order(acct, id)
		if tc.down {
			// Left on 203.0.113.7, where nothing answers; the client gives
			// up after 200ms rather than the 10-second gatewayTimeout.
			e.srv.gatewayHTTP.Timeout = 200 * time.Millisecond
		} else {
			e.pinToFakeGateway(o.InstallRow)
		}
		e.adminBrowser().suspend(id, "why")
		cust := e.browser("192.0.2.77")
		cust.mustSignIn("ops@example.test", "a long test password")
		body := cust.do("GET", "/installs/"+o.InstallRow, nil).Body.String()
		if !strings.Contains(body, tc.want) {
			t.Errorf("abuse %q: banner %q missing", tc.email, tc.want)
		}
		if tc.email != "" && strings.Contains(body, "Contact support.") {
			t.Error("the plain banner shows beside the address form")
		}
	}
}
