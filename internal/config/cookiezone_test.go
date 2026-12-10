package config

import (
	"strings"
	"testing"
)

func TestValidateCookieZone(t *testing.T) {
	cases := []struct {
		zone, domain, bad string
	}{
		{"example.com", "acme.example.com", ""},
		{"hosted.example.com", "acme.hosted.example.com", ""},
		{"example.com", "a.b.example.com", ""},
		{"example.com", "example.com", "not under"},
		{"example.org", "acme.example.com", "not under"},
		{"ample.com", "acme.example.com", "not under"},
		{"com", "acme.example.com", "two parts"},
		{"Example.com", "acme.example.com", "lower-case"},
		{"sslip.io", "203.0.113.7.sslip.io", "IP address"},
		{"7.sslip.io", "203.0.113.7.sslip.io", "IP address"},
		{"example.com", "", "IP mode"},
	}
	for _, c := range cases {
		err := ValidateCookieZone(c.zone, c.domain)
		switch {
		case c.bad == "" && err != nil:
			t.Errorf("ValidateCookieZone(%q, %q) = %v", c.zone, c.domain, err)
		case c.bad != "" && (err == nil || !strings.Contains(err.Error(), c.bad)):
			t.Errorf("ValidateCookieZone(%q, %q) = %v, want it to say %q", c.zone, c.domain, err, c.bad)
		}
	}
}

func TestLoadInstallChecksTheCookieZone(t *testing.T) {
	for _, c := range []struct {
		in  Install
		bad bool
	}{
		{Install{Domain: "acme.example.com", CookieZone: "example.com"}, false},
		{Install{Domain: "acme.example.com", CookieZone: "example.org"}, true},
		{Install{Mode: ModeIP, IP: "203.0.113.7", CookieZone: "example.com"}, true},
	} {
		dir := t.TempDir()
		if err := SaveInstall(dir, &c.in); err != nil {
			t.Fatal(err)
		}
		_, err := LoadInstall(dir)
		if (err != nil) != c.bad {
			t.Errorf("%+v: err = %v, want bad %v", c.in, err, c.bad)
		}
	}
}
