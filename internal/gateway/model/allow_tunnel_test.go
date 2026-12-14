package model

import "testing"

// Every mode through every check (design §10 "Mode handling: fail closed").
func TestModesThroughEveryCheck(t *testing.T) {
	list := []AllowEntry{{CIDR: "203.0.113.0/24"}}
	cases := []struct {
		mode             string
		from             []AllowEntry
		restricted       bool
		allowsListed     bool // a client inside the list
		allowsOther      bool // a client outside it
		allowsTunnelAddr bool // a private network address
		cidrs            int
	}{
		{"", nil, false, true, true, true, 0},
		{AllowAnyone, nil, false, true, true, true, 0},
		{AllowNetworks, list, true, true, false, false, 1},
		{AllowNetworks, nil, true, false, false, false, 0},
		{AllowTunnel, nil, true, false, false, false, 0},
		// A tunnel record that somehow holds a list still lets nobody in
		// and names no range.
		{AllowTunnel, list, true, false, false, false, 0},
	}
	for _, c := range cases {
		a := App{AllowMode: c.mode, AllowFrom: c.from}
		if got := Restricted(c.mode); got != c.restricted {
			t.Errorf("Restricted(%q) = %v", c.mode, got)
		}
		if got := a.Restricted(); got != c.restricted {
			t.Errorf("App{%q}.Restricted() = %v", c.mode, got)
		}
		if got := a.Allows("203.0.113.9"); got != c.allowsListed {
			t.Errorf("%q %v allows a listed client = %v", c.mode, c.from, got)
		}
		if got := a.Allows("198.51.100.9"); got != c.allowsOther {
			t.Errorf("%q %v allows another client = %v", c.mode, c.from, got)
		}
		if got := a.Allows("100.96.1.2"); got != c.allowsTunnelAddr {
			t.Errorf("%q %v allows a private network address = %v", c.mode, c.from, got)
		}
		if got := len(a.AllowCIDRs()); got != c.cidrs {
			t.Errorf("%q %v has %d ranges", c.mode, c.from, got)
		}
	}
}

func TestNormalizeAllowTunnel(t *testing.T) {
	mode, from, err := NormalizeAllow(" Tunnel ", nil)
	if err != nil || mode != AllowTunnel || from == nil || len(from) != 0 {
		t.Fatalf("%q %v %v", mode, from, err)
	}
	if _, _, err := NormalizeAllow(AllowTunnel, []AllowEntry{{CIDR: "203.0.113.0/24"}}); err == nil {
		t.Fatal("tunnel took a list")
	}
	if _, _, err := NormalizeAllow("vpn", nil); err == nil {
		t.Fatal("an unknown mode was taken")
	}
}

func TestAllowTightensTunnel(t *testing.T) {
	list := []AllowEntry{{CIDR: "203.0.113.0/24"}}
	cases := []struct {
		cur     string
		curFrom []AllowEntry
		mode    string
		from    []AllowEntry
		tight   bool
	}{
		{AllowAnyone, nil, AllowTunnel, nil, true},
		{"", nil, AllowTunnel, nil, true},
		{AllowNetworks, list, AllowTunnel, nil, true},
		{AllowNetworks, nil, AllowTunnel, nil, true},
		{AllowTunnel, nil, AllowTunnel, nil, true},
		{AllowTunnel, nil, AllowAnyone, nil, false},
		{AllowTunnel, nil, AllowNetworks, list, false},
		{AllowTunnel, nil, AllowNetworks, nil, false},
		// Unchanged behaviour of the other modes.
		{AllowAnyone, nil, AllowNetworks, list, true},
		{AllowNetworks, list, AllowAnyone, nil, false},
	}
	for _, c := range cases {
		if got := AllowTightens(c.cur, c.curFrom, c.mode, c.from); got != c.tight {
			t.Errorf("%q %v -> %q %v tightens = %v, want %v", c.cur, c.curFrom, c.mode, c.from, got, c.tight)
		}
	}
}
