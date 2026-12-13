package config

import (
	"errors"
	"go/build"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestDefaultPolicy(t *testing.T) {
	p := DefaultPolicy("me@example.com")
	if p.Scans.BlockOn != "none" {
		t.Errorf("block_on = %q, want none: findings are reported, never blocking by default", p.Scans.BlockOn)
	}
	if p.Audit.RetainDays != 90 {
		t.Errorf("retain_days = %d", p.Audit.RetainDays)
	}
	if p.Limits.CallsPerMinute != 600 {
		t.Errorf("calls_per_minute = %d", p.Limits.CallsPerMinute)
	}
	if !reflect.DeepEqual(p.Scans.Notify, []string{"me@example.com"}) {
		t.Errorf("notify = %v", p.Scans.Notify)
	}
}

func TestLoadPolicyFillsDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(path, []byte("scans: {block_on: none}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	if p.Scans.BlockOn != "none" {
		t.Errorf("block_on = %q", p.Scans.BlockOn)
	}
	if p.Audit.RetainDays != 90 || p.Limits.CallsPerMinute != 600 {
		t.Errorf("defaults not filled: %+v", p)
	}
}

// An install whose policy.yaml sets block_on keeps it; one that leaves it
// out gets none.
func TestLoadPolicyKeepsExplicitBlockOn(t *testing.T) {
	for body, want := range map[string]string{
		"scans: {block_on: critical}\n": "critical",
		"scans: {block_on: high}\n":     "high",
		"scans: {notify: [a@b.test]}\n": "none",
		"audit: {retain_days: 30}\n":    "none",
	} {
		p, err := ParsePolicy([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if p.Scans.BlockOn != want {
			t.Errorf("%q: block_on = %q, want %q", body, p.Scans.BlockOn, want)
		}
	}
}

func TestLoadPolicyMissingFile(t *testing.T) {
	p, err := LoadPolicy(filepath.Join(t.TempDir(), "nope.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p, DefaultPolicy("")) {
		t.Errorf("got %+v", p)
	}
}

func TestLoadPolicyRejectsBadBlockOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(path, []byte("scans: {block_on: x}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadPolicy(path)
	want := `policy.yaml: scans.block_on must be critical, high or none (found "x")`
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}

func TestConfigImportsOnlyStdlibAndYAML(t *testing.T) {
	pkg, err := build.Import(".", ".", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range pkg.Imports {
		first := strings.SplitN(imp, "/", 2)[0]
		if strings.Contains(first, ".") && imp != "gopkg.in/yaml.v3" {
			t.Errorf("disallowed import %q", imp)
		}
	}
}

func TestSaveLoadInstallRoundTrip(t *testing.T) {
	dir := t.TempDir()
	in := &Install{
		Domain:       "yard.example.com",
		Email:        "me@example.com",
		Kubeconfig:   "/etc/rancher/k3s/k3s.yaml",
		IngressClass: "nginx",
		Gateway:      GatewayConf{URL: "https://yard.yard.example.com", Namespace: "hatchyard"},
		Bundles:      map[string]Installed{"gitea": {Version: "1.22.6", Revision: 1}},
	}
	if err := SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	out, err := LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Errorf("round trip mismatch: %+v vs %+v", in, out)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "hatchyard.yaml"))
	if err != nil || !strings.Contains(string(raw), "ingressClass: nginx") {
		t.Errorf("hatchyard.yaml does not hold ingressClass: %q (%v)", raw, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dir, "hatchyard.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("mode = %v", fi.Mode().Perm())
		}
	}
}

func TestLoadInstallMissing(t *testing.T) {
	_, err := LoadInstall(t.TempDir())
	if !errors.Is(err, ErrNotInstalled) {
		t.Errorf("err = %v", err)
	}
}

func TestValidateDomain(t *testing.T) {
	long := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 62)
	if len(long) != 254 {
		t.Fatalf("test setup: len = %d", len(long))
	}
	ok := []string{"yard.example.com", "a-b.example.co.uk"}
	bad := []string{"", "2001:db8::1", "localhost", "exa mple.com", `ex"ample.com`, "example.com.", "-a.example.com", "a..b.com", "x{{.}}.com", long, "a.com\nb: c"}
	for _, s := range ok {
		if err := ValidateDomain(s); err != nil {
			t.Errorf("%q: unexpected error %v", s, err)
		}
	}
	for _, s := range bad {
		if err := ValidateDomain(s); err == nil {
			t.Errorf("%q: expected error", s)
		}
	}
}

// The stack domain may also be localhost (the Docker edition's local mode);
// no other one-part name is, and a public name still is not localhost.
func TestValidateStackDomain(t *testing.T) {
	for _, s := range []string{"localhost", "yard.example.com"} {
		if err := ValidateStackDomain(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{"", "local", "Localhost", "localhost.", "x.localhost\n"} {
		if err := ValidateStackDomain(s); err == nil {
			t.Errorf("%q was taken", s)
		}
	}
	if ValidateDomain(LocalDomain) == nil {
		t.Error("localhost is not a public domain")
	}
}

// Host names are case-blind, but the Ingress rules and certificates are not:
// the domain must be written in lower case.
func TestValidateDomainLowerCase(t *testing.T) {
	for _, s := range []string{"Example.com", "yard.EXAMPLE.com", "example.cOm"} {
		err := ValidateDomain(s)
		if err == nil || !strings.Contains(err.Error(), "use lower-case letters in the domain") {
			t.Errorf("%q: got %v", s, err)
		}
	}
}

// The --set values of each bundle are saved, so upgrade can use them again.
func TestInstalledSetRoundTrip(t *testing.T) {
	dir := t.TempDir()
	in := &Install{
		Domain: "example.com", Email: "me@example.com",
		Bundles: map[string]Installed{
			"gitea":  {Version: "1.22.6", Revision: 1, Set: map[string]string{"title": "My Git", "x": "a=b"}},
			"argocd": {Version: "3.1.0", Revision: 1},
		},
	}
	if err := SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	out, err := LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in.Bundles, out.Bundles) {
		t.Errorf("round trip: %+v vs %+v", in.Bundles, out.Bundles)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "hatchyard.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "set:") || strings.Count(string(raw), "set:") != 1 {
		t.Errorf("want one set: (empty ones left out):\n%s", raw)
	}
}

func TestValidateEmail(t *testing.T) {
	if err := ValidateEmail("me@example.com"); err != nil {
		t.Error(err)
	}
	for _, s := range []string{"Me <me@example.com>", "me@", "a@b.com\nx"} {
		if err := ValidateEmail(s); err == nil {
			t.Errorf("%q: expected error", s)
		}
	}
}

func TestLoadInstallWithoutBundlesGivesEmptyMap(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hatchyard.yaml"), []byte("domain: yard.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in, err := LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if in.Bundles == nil {
		t.Fatal("Bundles is nil")
	}
	in.Bundles["gitea"] = Installed{Version: "1", Revision: 1}
}

func TestLoadPolicyRejectsNonPositiveLimits(t *testing.T) {
	cases := map[string]string{
		"audit: {retain_days: 0}\n":       `policy.yaml: audit.retain_days must be 1 or more (found 0)`,
		"audit: {retain_days: -3}\n":      `policy.yaml: audit.retain_days must be 1 or more (found -3)`,
		"limits: {calls_per_minute: 0}\n": `policy.yaml: limits.calls_per_minute must be 1 or more (found 0)`,
	}
	for body, want := range cases {
		path := filepath.Join(t.TempDir(), "policy.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadPolicy(path)
		if err == nil || err.Error() != want {
			t.Errorf("%q: err = %v, want %q", body, err, want)
		}
	}
}

func TestLoadInstallParentIsFileMeansNotInstalled(t *testing.T) {
	file := filepath.Join(t.TempDir(), "plain-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadInstall(filepath.Join(file, "sub")); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("got %v, want ErrNotInstalled", err)
	}
}

func TestInstallIDRoundTrip(t *testing.T) {
	dir := t.TempDir()
	in := &Install{Domain: "example.com", Gateway: GatewayConf{URL: "https://yard.example.com", Namespace: "hatchyard", InstallID: "0123abcd"}}
	if err := SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "hatchyard.yaml"))
	if !strings.Contains(string(raw), "installID: 0123abcd") {
		t.Fatalf("saved %q", raw)
	}
	got, err := LoadInstall(dir)
	if err != nil || got.Gateway.InstallID != "0123abcd" {
		t.Fatalf("loaded %+v, %v", got, err)
	}
	// A config written before the id was saved has none, and saving keeps it out.
	in.Gateway.InstallID = ""
	if err := SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(filepath.Join(dir, "hatchyard.yaml"))
	if strings.Contains(string(raw), "installID") {
		t.Fatalf("empty id was written: %q", raw)
	}
}

func TestValidateIP(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.10":     "203.0.113.10",
		"2001:db8::1":      "2001:db8::1",
		"::ffff:192.0.2.1": "192.0.2.1",
		"127.0.0.1":        "127.0.0.1",
	} {
		got, err := ValidateIP(in)
		if err != nil || got != want {
			t.Errorf("ValidateIP(%q) = %q, %v; want %q", in, got, err, want)
		}
		if !IsIP(in) {
			t.Errorf("IsIP(%q) is false", in)
		}
	}
	for _, in := range []string{"", "0.0.0.0", "::", "224.0.0.1", "example.com", "203.0.113", "fe80::1%eth0", "203.0.113.10.sslip.io"} {
		if got, err := ValidateIP(in); err == nil {
			t.Errorf("ValidateIP(%q) = %q; want refused", in, got)
		}
	}
	if IsIP("example.com") || IsIP("203.0.113.10.sslip.io") {
		t.Fatal("a name was taken for an IP")
	}
	for _, s := range []string{"local", "public"} {
		if err := ValidateListen(s); err != nil {
			t.Error(err)
		}
	}
	if err := ValidateListen("all"); err == nil {
		t.Fatal("listen all accepted")
	}
}

func TestIPModeRoundTrip(t *testing.T) {
	dir := t.TempDir()
	in := &Install{Mode: ModeIP, IP: "203.0.113.10", Listen: ListenPublic, Gateway: GatewayConf{URL: "http://203.0.113.10:8080", Namespace: "hatchyard"}}
	if err := SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "hatchyard.yaml"))
	for _, want := range []string{"mode: ip", "ip: 203.0.113.10", "listen: public"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("saved %q, missing %q", raw, want)
		}
	}
	got, err := LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IPMode() || !got.ListenPublicly() || got.BindIP() != "203.0.113.10" {
		t.Fatalf("loaded %+v", got)
	}
	got.Listen = ""
	if got.ListenPublicly() || got.BindIP() != "127.0.0.1" {
		t.Fatalf("empty listen is not local: %+v", got)
	}
	// A config written before IP mode is domain mode, and writes no mode.
	old := &Install{Domain: "example.com"}
	if old.IPMode() || old.BindIP() != "" {
		t.Fatal("an old config reads as IP mode")
	}
	if err := SaveInstall(dir, old); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(filepath.Join(dir, "hatchyard.yaml"))
	if strings.Contains(string(raw), "mode") || strings.Contains(string(raw), "listen") {
		t.Fatalf("a domain config wrote IP mode fields: %q", raw)
	}
}

func TestLoadInstallRefusesMixedModes(t *testing.T) {
	for name, body := range map[string]string{
		"ip with domain":     "mode: ip\nip: 203.0.113.10\ndomain: example.com\n",
		"ip without address": "mode: ip\n",
		"every address":      "mode: ip\nip: 0.0.0.0\n",
		"bad listen":         "mode: ip\nip: 203.0.113.10\nlisten: all\n",
		"listen on a domain": "domain: example.com\nlisten: public\n",
		"unknown mode":       "mode: tunnel\ndomain: example.com\n",
		"unusual form":       "mode: ip\nip: ::ffff:203.0.113.10\n",
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "hatchyard.yaml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadInstall(dir); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

func TestValidateACMEEmail(t *testing.T) {
	for _, s := range []string{"ops@yard.example.com", "me@mail.example.co.uk", "a.b+c@x-y.io"} {
		if err := ValidateACMEEmail(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	// The domains Let's Encrypt refuses: its named list, the reserved
	// top-level names, names with no dot, and IP addresses.
	for _, s := range []string{
		"ops@example.com", "ops@EXAMPLE.ORG", "ops@example.net",
		"ops@yard.example", "ops@box.test", "ops@x.invalid", "ops@app.localhost",
		"ops@printer.local", "ops@localhost", "ops@[192.0.2.1]",
	} {
		err := ValidateACMEEmail(s)
		if err == nil || !strings.Contains(err.Error(), "Let's Encrypt refuses") {
			t.Errorf("%q: got %v, want a Let's Encrypt refusal", s, err)
		}
	}
	// A malformed address gets the ordinary message.
	if err := ValidateACMEEmail("me@"); err == nil || strings.Contains(err.Error(), "Let's Encrypt") {
		t.Errorf("me@: %v", err)
	}
}
