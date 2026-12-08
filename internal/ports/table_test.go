package ports

import (
	"strings"
	"testing"
)

func TestParseAndRender(t *testing.T) {
	in := []Entry{
		{Port: SetupPort, Target: ServiceTarget("hatchyard", "hatchyard", 8081), Owner: OwnerSetup, Proxy: true},
		{Port: GatewayPort, Target: ServiceTarget("hatchyard", "hatchyard", 80), Owner: OwnerGateway},
	}
	text := Render(in)
	if !strings.Contains(text, "8080 hatchyard.hatchyard.svc.cluster.local:80 gateway\n") ||
		!strings.Contains(text, "8081 hatchyard.hatchyard.svc.cluster.local:8081 gateway/setup proxy\n") {
		t.Fatalf("table:\n%s", text)
	}
	got, err := Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Port != GatewayPort || got[1] != in[0] {
		t.Fatalf("parsed %+v", got)
	}
}

func TestParseRefusesBadTables(t *testing.T) {
	for name, text := range map[string]string{
		"low port":         "80 a.b.svc.cluster.local:80 gateway",
		"high port":        "70000 a.b.svc.cluster.local:80 gateway",
		"outside target":   "8080 example.com:80 gateway",
		"ip target":        "8080 192.0.2.1:80 gateway",
		"short name":       "8080 a.svc.cluster.local:80 gateway",
		"bad target port":  "8080 a.b.svc.cluster.local:0 gateway",
		"no port":          "8080 a.b.svc.cluster.local gateway",
		"bad owner":        "8080 a.b.svc.cluster.local:80 Gateway!",
		"twice":            "8080 a.b.svc.cluster.local:80 gateway\n8080 a.b.svc.cluster.local:81 other",
		"bad flag":         "8080 a.b.svc.cluster.local:80 gateway tls",
		"too few":          "8080 a.b.svc.cluster.local:80",
		"not a number":     "x a.b.svc.cluster.local:80 gateway",
		"upper-case label": "8080 A.b.svc.cluster.local:80 gateway",
	} {
		if _, err := Parse(text); err == nil {
			t.Errorf("%s: accepted %q", name, text)
		}
	}
	if got, err := Parse("# comment\n\n  \n"); err != nil || len(got) != 0 {
		t.Fatalf("empty table: %v %v", got, err)
	}
}

func TestMergeKeepsAppLines(t *testing.T) {
	current := []Entry{
		{Port: 8080, Target: "old.hatchyard.svc.cluster.local:80", Owner: OwnerGateway},
		{Port: 9000, Target: "web.app-blog.svc.cluster.local:80", Owner: "app/0123/http"},
		{Port: 8081, Target: "x.y.svc.cluster.local:1", Owner: "app/stale/http"},
	}
	fixed := []Entry{
		{Port: 8080, Target: "hatchyard.hatchyard.svc.cluster.local:80", Owner: OwnerGateway},
		{Port: 8081, Target: "hatchyard.hatchyard.svc.cluster.local:8081", Owner: OwnerSetup, Proxy: true},
	}
	got := Merge(current, fixed)
	if len(got) != 3 || got[0] != fixed[0] || got[1] != fixed[1] || got[2] != current[1] {
		t.Fatalf("merged %+v", got)
	}
}

func TestCheckBind(t *testing.T) {
	for _, ok := range []string{"127.0.0.1", "203.0.113.10", "2001:db8::1", "::ffff:192.0.2.1"} {
		if _, err := CheckBind(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0", "::", "", "example.com", "224.0.0.1", "fe80::1%eth0", "::ffff:0.0.0.0"} {
		if _, err := CheckBind(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if u := DoorURL("2001:db8::1", 8080); u != "http://[2001:db8::1]:8080" {
		t.Fatal(u)
	}
}
