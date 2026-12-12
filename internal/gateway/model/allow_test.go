package model

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestNormalizeAllow(t *testing.T) {
	mode, got, err := NormalizeAllow("networks", []AllowEntry{
		{CIDR: " 203.0.113.7/24 ", Label: " Head office "},
		{CIDR: "198.51.100.10"},
		{CIDR: "2001:db8::1"},
		{CIDR: "2001:db8:1::5/48"},
		{CIDR: "::ffff:192.0.2.9"},
		{CIDR: "::ffff:192.0.2.0/120"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []AllowEntry{
		{CIDR: "203.0.113.0/24", Label: "Head office"},
		{CIDR: "198.51.100.10/32"},
		{CIDR: "2001:db8::1/128"},
		{CIDR: "2001:db8:1::/48"},
		{CIDR: "192.0.2.9/32"},
		{CIDR: "192.0.2.0/24"},
	}
	if mode != AllowNetworks || !slices.Equal(got, want) {
		t.Fatalf("got %s %v", mode, got)
	}
}

func TestNormalizeAllowModes(t *testing.T) {
	for _, m := range []string{"", "anyone", " Anyone "} {
		mode, got, err := NormalizeAllow(m, nil)
		if err != nil || mode != AllowAnyone || got == nil || len(got) != 0 {
			t.Errorf("%q: %s %v %v", m, mode, got, err)
		}
	}
	// A newly restricted app starts locked: networks with nothing listed.
	mode, got, err := NormalizeAllow("networks", nil)
	if err != nil || mode != AllowNetworks || len(got) != 0 {
		t.Fatalf("empty networks: %s %v %v", mode, got, err)
	}
	if _, _, err := NormalizeAllow("anyone", []AllowEntry{{CIDR: "203.0.113.0/24"}}); err == nil {
		t.Error("anyone with a list was accepted")
	}
	if _, _, err := NormalizeAllow("everyone", nil); err == nil {
		t.Error("an unknown mode was accepted")
	}
}

func TestNormalizeAllowRefuses(t *testing.T) {
	for _, c := range []string{"0.0.0.0/0", "::/0", "1.2.3.4/0", "::ffff:0.0.0.0/96", "", "  ", "example.com", "203.0.113.0/33", "203.0.113.300", "fe80::1%eth0", "2001:db8::/129", "203.0.113.0/24/1", "::ffff:192.0.2.0/90"} {
		if _, _, err := NormalizeAllow("networks", []AllowEntry{{CIDR: c}}); err == nil {
			t.Errorf("%q was accepted", c)
		}
	}
	if _, _, err := NormalizeAllow("networks", []AllowEntry{{CIDR: "203.0.113.5/24"}, {CIDR: "203.0.113.0/24"}}); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("a range listed twice: %v", err)
	}
	if _, _, err := NormalizeAllow("networks", []AllowEntry{{CIDR: "203.0.113.1", Label: strings.Repeat("x", MaxAllowLabel+1)}}); err == nil {
		t.Error("a long label was accepted")
	}
	if _, _, err := NormalizeAllow("networks", []AllowEntry{{CIDR: "203.0.113.1", Label: "a\nb"}}); err == nil {
		t.Error("a label with a line break was accepted")
	}
	var many []AllowEntry
	for i := range MaxAllowEntries + 1 {
		many = append(many, AllowEntry{CIDR: fmt.Sprintf("198.51.100.%d", i)})
	}
	if _, _, err := NormalizeAllow("networks", many); err == nil {
		t.Error("more than the limit was accepted")
	}
	if _, _, err := NormalizeAllow("networks", many[:MaxAllowEntries]); err != nil {
		t.Errorf("the limit itself was refused: %v", err)
	}
}

func TestAllowsAddr(t *testing.T) {
	list := []AllowEntry{{CIDR: "203.0.113.0/24"}, {CIDR: "2001:db8::/32"}, {CIDR: "198.51.100.7/32"}}
	for _, c := range []struct {
		mode    string
		entries []AllowEntry
		addr    string
		want    bool
	}{
		{"", nil, "192.0.2.1", true},
		{"anyone", nil, "192.0.2.1", true},
		{"anyone", nil, "not an address", true},
		{"networks", nil, "192.0.2.1", false}, // locked: nobody
		{"networks", []AllowEntry{}, "203.0.113.5", false},
		{"networks", list, "203.0.113.5", true},
		{"networks", list, "::ffff:203.0.113.5", true},
		{"networks", list, "203.0.114.5", false},
		{"networks", list, "198.51.100.7", true},
		{"networks", list, "198.51.100.8", false},
		{"networks", list, "2001:db8:5::1", true},
		{"networks", list, "2001:db9::1", false},
		{"networks", list, "", false},
		{"networks", list, "garbage", false},
		{"networks", []AllowEntry{{CIDR: "0.0.0.0/0"}}, "192.0.2.1", false}, // never stored; skipped if it were
	} {
		if got := AllowsAddr(c.mode, c.entries, c.addr); got != c.want {
			t.Errorf("AllowsAddr(%q, %v, %q) = %v, want %v", c.mode, c.entries, c.addr, got, c.want)
		}
	}
	a := App{AllowMode: AllowNetworks, AllowFrom: list}
	if !a.Restricted() || !a.Allows("203.0.113.9") || a.Allows("192.0.2.1") {
		t.Error("App.Allows disagrees with AllowsAddr")
	}
	if got := a.AllowCIDRs(); !slices.Equal(got, []string{"203.0.113.0/24", "2001:db8::/32", "198.51.100.7/32"}) {
		t.Errorf("AllowCIDRs = %v", got)
	}
}

func FuzzNormalizeAllow(f *testing.F) {
	for _, s := range []string{"203.0.113.0/24", "::/0", "2001:db8::1", "::ffff:1.2.3.4/100", "0.0.0.0/1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, got, err := NormalizeAllow("networks", []AllowEntry{{CIDR: s}})
		if err != nil {
			return
		}
		// What is kept parses again to itself, and is never everyone.
		p, err := ParseAllowCIDR(got[0].CIDR)
		if err != nil || p.String() != got[0].CIDR || p.Bits() == 0 {
			t.Fatalf("%q kept as %q: %v", s, got[0].CIDR, err)
		}
	})
}
