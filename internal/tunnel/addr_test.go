package tunnel

import (
	"net/netip"
	"testing"
)

func TestRangeAndServerAddr(t *testing.T) {
	if Range.String() != "100.96.0.0/12" {
		t.Fatalf("Range = %s", Range)
	}
	if ServerAddr.String() != "100.96.0.1" || !Range.Contains(ServerAddr) {
		t.Fatalf("ServerAddr = %s", ServerAddr)
	}
}

func TestAllocatorGivesEachWorkspaceItsOwn24(t *testing.T) {
	a, err := NewAllocator(nil)
	if err != nil {
		t.Fatal(err)
	}
	p1, err := a.Workspace("team-a")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := a.Workspace("team-b")
	if err != nil {
		t.Fatal(err)
	}
	if p1.Bits() != 24 || p2.Bits() != 24 || p1 == p2 {
		t.Fatalf("prefixes %s %s", p1, p2)
	}
	if p1.Contains(ServerAddr) || p2.Contains(ServerAddr) {
		t.Fatalf("a workspace got the server's /24: %s %s", p1, p2)
	}
	again, _ := a.Workspace("team-a")
	if again != p1 {
		t.Fatalf("same key gave %s then %s", p1, again)
	}
	a.Release("team-a")
	p3, _ := a.Workspace("team-c")
	if p3 != p1 {
		t.Fatalf("released /24 not reused: %s, want %s", p3, p1)
	}
}

func TestAllocatorKeepsExistingAndSkipsReserved(t *testing.T) {
	first := netip.MustParsePrefix("100.96.1.0/24")
	a, err := NewAllocator(map[string]netip.Prefix{"old": first})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := a.Workspace("new")
	if p == first {
		t.Fatalf("existing /24 handed out twice")
	}
	if _, err := NewAllocator(map[string]netip.Prefix{"x": netip.MustParsePrefix("10.0.0.0/24")}); err == nil {
		t.Fatal("a /24 outside the range was accepted")
	}
	if _, err := NewAllocator(map[string]netip.Prefix{"x": netip.MustParsePrefix("100.96.0.0/24")}); err == nil {
		t.Fatal("the server's /24 was accepted")
	}
	// Every handed-out /24 stays clear of 100.100.0.0/16 and inside the range.
	for i := 0; i < MaxWorkspaces-2; i++ { // "old" and "new" hold two
		p, err := a.Workspace(string(rune('a'+i%26)) + string(rune(i)))
		if err != nil {
			t.Fatalf("after %d: %v", i, err)
		}
		if avoided.Overlaps(p) || !Range.Contains(p.Addr()) {
			t.Fatalf("handed out %s", p)
		}
	}
	if _, err := a.Workspace("one-too-many"); err == nil {
		t.Fatal("allocator did not run out")
	}
}

func TestDeviceAddr(t *testing.T) {
	ws := netip.MustParsePrefix("100.96.7.0/24")
	got, err := DeviceAddr(ws, 1)
	if err != nil || got.String() != "100.96.7.1" {
		t.Fatalf("DeviceAddr(1) = %s, %v", got, err)
	}
	if _, err := DeviceAddr(ws, 0); err == nil {
		t.Fatal("host 0 accepted")
	}
	if _, err := DeviceAddr(ws, MaxDevicesPerWorkspace+1); err == nil {
		t.Fatal("host 255 accepted")
	}
	next, err := NextDeviceAddr(ws, []netip.Addr{netip.MustParseAddr("100.96.7.1"), netip.MustParseAddr("100.96.7.2")})
	if err != nil || next.String() != "100.96.7.3" {
		t.Fatalf("NextDeviceAddr = %s, %v", next, err)
	}
}

func TestValidPeerAddr(t *testing.T) {
	for _, s := range []string{"100.96.1.2", "100.111.255.254"} {
		if err := ValidPeerAddr(netip.MustParseAddr(s)); err != nil {
			t.Errorf("%s refused: %v", s, err)
		}
	}
	for _, s := range []string{"100.96.0.1", "100.96.0.9", "100.96.1.0", "100.96.1.255", "10.0.0.1", "100.100.1.1", "::1"} {
		if err := ValidPeerAddr(netip.MustParseAddr(s)); err == nil {
			t.Errorf("%s accepted", s)
		}
	}
}
