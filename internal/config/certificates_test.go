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

// The console takes no token file: a saved one is refused, and the
// settings survive a save and load without one.
func TestCertificatesConsoleProvider(t *testing.T) {
	for _, p := range DNSProviders {
		if err := ValidateDNSProvider(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	if err := ValidateDNSProvider("httpreq"); err == nil || !strings.Contains(err.Error(), "digitalocean and console") {
		t.Errorf("httpreq: %v", err)
	}
	if DNSProviderTakesToken(DNSProviderConsole) || !DNSProviderTakesToken(DNSProviderDigitalOcean) {
		t.Error("only the console takes no token")
	}
	on := Install{Domain: "acme.example.com", Certificates: &Certificates{DNSProvider: DNSProviderConsole}}
	if err := on.checkMode(); err != nil || on.WildcardZone() != "acme.example.com" {
		t.Fatalf("console: %v, zone %q", err, on.WildcardZone())
	}
	withFile := Install{Domain: "acme.example.com", Certificates: &Certificates{DNSProvider: DNSProviderConsole, TokenFile: "/etc/hatchyard/dns-token"}}
	if err := withFile.checkMode(); err == nil || !strings.Contains(err.Error(), "takes no token file") {
		t.Fatalf("console with a token file: %v", err)
	}
	ip := Install{Mode: ModeIP, IP: "203.0.113.10", Certificates: &Certificates{DNSProvider: DNSProviderConsole}}
	if err := ip.checkMode(); err == nil {
		t.Fatal("console in IP mode was accepted")
	}
	dir := t.TempDir()
	in := &Install{Domain: "acme.example.com", Email: "me@example.com", Bundles: map[string]Installed{}, Certificates: &Certificates{DNSProvider: DNSProviderConsole}}
	if err := SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, installFile))
	if strings.Contains(string(b), "tokenFile") {
		t.Fatalf("the console's settings wrote a token file:\n%s", b)
	}
	got, err := LoadInstall(dir)
	if err != nil || got.Certificates == nil || *got.Certificates != *in.Certificates {
		t.Fatalf("loaded %+v, %v", got, err)
	}
}
