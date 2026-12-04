package recipes_test

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

func TestCheckExtraHost(t *testing.T) {
	for _, ok := range []string{"www.acme.org", "acme.org", "status.apps.acme.co.uk", "a-b.c-d.io", "xn--bcher-kva.de"} {
		if err := recipes.CheckExtraHost(ok, "203-0-113-7.sslip.io"); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "acme", "WWW.acme.org", "www.acme.org.", "-x.acme.org", "x_y.acme.org", "*.acme.org", "acme.123",
		"10.0.0.1", "169.254.169.254", "localhost", "box.localhost", "nas.local", "metadata.google.internal", "app.lan",
		"1.0.0.127.in-addr.arpa", "x.test", "www.example.com", "10.0.0.1.sslip.io", "x.127.0.0.1.nip.io",
		"hatchyard.acme.org", "hatchyard-console.acme.org", "yard.box.acme.org", "box.acme.org", "status.box.acme.org",
		"a.b c.org", "a/b.org", "a@b.org", strings.Repeat("a", 64) + ".org", strings.Repeat("abcdefghi.", 26) + "org",
	} {
		if err := recipes.CheckExtraHost(bad, "box.acme.org"); err == nil {
			t.Errorf("%q passed", bad)
		}
	}
}

func TestCheckExtraHostsRefusesRepeatsAndTooMany(t *testing.T) {
	if err := recipes.CheckExtraHosts([]string{"a.acme.org", "a.acme.org"}, ""); err == nil {
		t.Error("a repeat passed")
	}
	var many []string
	for i := 0; i <= recipes.MaxExtraHosts; i++ {
		many = append(many, string(rune('a'+i))+".acme.org")
	}
	if err := recipes.CheckExtraHosts(many, ""); err == nil {
		t.Error("too many passed")
	}
}

// A domain of the app's own goes to its first public port, after the names
// Hatchyard gives it, and CheckHosts refuses it when something else serves
// it (or a wildcard covers it).
func TestResolveAddsExtraHosts(t *testing.T) {
	r, vs := parse(t, base)
	if vs != nil {
		t.Fatal(vs)
	}
	in := recipes.Inputs{
		App: "demo", Namespace: "apps", Domain: "box.acme.org", Size: "small", InstallID: "id",
		Secrets: map[string]string{"session": "s"}, Creds: map[string]map[string]string{"openai": {"key": "k"}},
		ExtraHosts: []string{"www.acme.org"},
	}
	res, err := recipes.Resolve(r, in)
	if err != nil {
		t.Fatal(err)
	}
	last := res.Hosts[len(res.Hosts)-1]
	if last.Host != "www.acme.org" || !last.Extra || last.Port != res.Hosts[0].Port || last.Number != res.Hosts[0].Number {
		t.Fatalf("hosts %+v", res.Hosts)
	}
	if err := res.CheckHosts([]string{"gitea.box.acme.org"}); err != nil {
		t.Fatal(err)
	}
	if err := res.CheckHosts([]string{"www.acme.org"}); err == nil || !strings.Contains(err.Error(), "choose another domain") {
		t.Fatalf("taken: %v", err)
	}
	if err := res.CheckHosts([]string{"*.acme.org"}); err == nil {
		t.Fatal("a wildcard over it passed")
	}
	for _, bad := range []string{"demo.box.acme.org", "yard.box.acme.org", "hatchyard.acme.org", "10.0.0.1.sslip.io"} {
		in.ExtraHosts = []string{bad}
		if _, err := recipes.Resolve(r, in); err == nil {
			t.Errorf("%s resolved", bad)
		}
	}
}
