package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCertificatesSettings(t *testing.T) {
	ok := &Certificates{DNSProvider: DNSProviderDigitalOcean, TokenFile: "/etc/hatchyard/dns-token"}
	cases := []struct {
		name string
		in   Install
		want string // "" means valid
		zone string
	}{
		{"off", Install{Domain: "example.com"}, "", ""},
		{"on", Install{Domain: "example.com", Certificates: ok}, "", "example.com"},
		{"ip mode", Install{Mode: ModeIP, IP: "203.0.113.10", Certificates: ok}, "IP mode", ""},
		{"unknown provider", Install{Domain: "example.com", Certificates: &Certificates{DNSProvider: "elsewhere", TokenFile: "/x"}}, "dnsProvider", ""},
		{"relative file", Install{Domain: "example.com", Certificates: &Certificates{DNSProvider: DNSProviderDigitalOcean, TokenFile: "dns-token"}}, "full path", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.in.checkMode()
			switch {
			case c.want == "" && err != nil:
				t.Fatal(err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if err == nil && c.in.WildcardZone() != c.zone {
				t.Fatalf("zone %q, want %q", c.in.WildcardZone(), c.zone)
			}
		})
	}
}

// The settings survive a save and load, and an install without them
// writes no certificates block at all.
func TestCertificatesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	in := &Install{Domain: "example.com", Email: "me@example.com", Bundles: map[string]Installed{}}
	if err := SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, installFile))
	if strings.Contains(string(b), "certificates") {
		t.Fatalf("an install without wildcard certificates wrote:\n%s", b)
	}
	in.Certificates = &Certificates{DNSProvider: DNSProviderDigitalOcean, TokenFile: "/etc/hatchyard/dns-token"}
	if err := SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	got, err := LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Certificates == nil || *got.Certificates != *in.Certificates || got.WildcardZone() != "example.com" {
		t.Fatalf("loaded %+v", got.Certificates)
	}
}
