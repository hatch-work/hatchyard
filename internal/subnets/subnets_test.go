package subnets

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"
)

func mustP(s string) netip.Prefix { return netip.MustParsePrefix(s) }

func appID(i int) string { return fmt.Sprintf("%032x", i) }

func inUse(ps ...string) InUse {
	return func(context.Context) ([]netip.Prefix, error) {
		var out []netip.Prefix
		for _, p := range ps {
			out = append(out, mustP(p))
		}
		return out, nil
	}
}

func TestRangeAvoidsWhatIsInUse(t *testing.T) {
	ctx := context.Background()
	// Docker's bridge, a hand-made network in 10.200, a host route into
	// 10.201, and the default route (which blocks nothing).
	a := &Allocator{Store: &MemoryStore{}, InUse: inUse("172.17.0.0/16", "10.200.0.0/16", "10.201.7.0/24", "0.0.0.0/0")}
	r, err := a.Range(ctx)
	if err != nil || r != mustP("10.202.0.0/16") {
		t.Fatalf("range %v %v", r, err)
	}
	// Kept: a later network in that range does not move it.
	a.InUse = inUse("10.202.0.0/16")
	if again, _ := a.Range(ctx); again != r {
		t.Errorf("the range moved to %v", again)
	}
	full := &Allocator{Store: &MemoryStore{}, InUse: inUse("10.0.0.0/8")}
	if _, err := full.Range(ctx); err == nil || !strings.Contains(err.Error(), "10.200.0.0/16") {
		t.Errorf("no free range: %v", err)
	}
	broken := &Allocator{Store: &MemoryStore{}, InUse: func(context.Context) ([]netip.Prefix, error) { return nil, errors.New("no daemon") }}
	if _, err := broken.Range(ctx); err == nil {
		t.Error("picked a range without knowing what is in use")
	}
}

func TestAllocate(t *testing.T) {
	ctx := context.Background()
	// The range was picked at an earlier start; since then someone made a
	// network inside it.
	st := &MemoryStore{s: State{Range: "10.200.0.0/16"}}
	a := &Allocator{Store: st, InUse: inUse("10.200.0.32/28")}
	p1, err := a.Allocate(ctx, appID(1))
	if err != nil || p1 != mustP("10.200.0.0/27") {
		t.Fatalf("first %v %v", p1, err)
	}
	// The next /27 overlaps a network someone made: skipped.
	p2, err := a.Allocate(ctx, appID(2))
	if err != nil || p2 != mustP("10.200.0.64/27") {
		t.Fatalf("second %v %v", p2, err)
	}
	if again, _ := a.Allocate(ctx, appID(1)); again != p1 {
		t.Errorf("app 1 moved to %v", again)
	}
	sh, err := a.Allocate(ctx, "shared-postgres")
	if err != nil || sh != mustP("10.200.0.96/27") {
		t.Errorf("shared %v %v", sh, err)
	}
	if err := a.Release(ctx, appID(1)); err != nil {
		t.Fatal(err)
	}
	if err := a.Release(ctx, appID(9)); err != nil {
		t.Errorf("releasing what is not there: %v", err)
	}
	if p3, _ := a.Allocate(ctx, appID(3)); p3 != p1 {
		t.Errorf("a released network is not handed out again: %v", p3)
	}
	all, _ := a.Subnets(ctx)
	if len(all) != 3 {
		t.Errorf("subnets %v", all)
	}
	saved, _ := st.Load(ctx)
	if saved.Range != "10.200.0.0/16" || saved.Subnets[appID(2)] != "10.200.0.64/27" {
		t.Errorf("stored %+v", saved)
	}
	for _, bad := range []string{"", "x", "../etc", "shared-", appID(1) + "0"} {
		if _, err := a.Allocate(ctx, bad); err == nil {
			t.Errorf("allocated for %q", bad)
		}
	}
}

func TestFull(t *testing.T) {
	ctx := context.Background()
	st := &MemoryStore{}
	st.s = State{Range: "10.250.0.0/16", Subnets: map[string]string{}}
	for i := 0; i < 2048; i++ {
		st.s.Subnets[appID(1000+i)] = netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 250, byte(i >> 3), byte(i & 7 << 5)}), 27).String()
	}
	a := &Allocator{Store: st}
	if _, err := a.Allocate(ctx, appID(1)); !errors.Is(err, ErrFull) {
		t.Errorf("full range: %v", err)
	}
	st.s.Range = "203.0.113.0/24"
	if _, err := a.Allocate(ctx, appID(1)); err == nil {
		t.Error("a public kept range was used")
	}
}

func TestConcurrent(t *testing.T) {
	ctx := context.Background()
	a := &Allocator{Store: &MemoryStore{}}
	var wg sync.WaitGroup
	got := make([]netip.Prefix, 50)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := a.Allocate(ctx, appID(i))
			if err != nil {
				t.Error(err)
			}
			got[i] = p
		}()
	}
	wg.Wait()
	seen := map[netip.Prefix]bool{}
	for _, p := range got {
		if seen[p] {
			t.Fatalf("%v handed out twice", p)
		}
		seen[p] = true
	}
}

func TestParse(t *testing.T) {
	route := `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
eth0	00000000	010200C0	0003	0	0	0	00000000	0	0	0
eth0	000200C0	00000000	0001	0	0	0	00FFFFFF	0	0	0
docker0	000011AC	00000000	0001	0	0	0	0000FFFF	0	0	0
br-1	0000C80A	00000000	0001	0	0	0	E0FFFFFF	0	0	0
`
	ps, err := ParseProcRoute(strings.NewReader(route))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"0.0.0.0/0", "192.0.2.0/24", "172.17.0.0/16", "10.200.0.0/27"}
	if len(ps) != len(want) {
		t.Fatalf("%v", ps)
	}
	for i, w := range want {
		if ps[i].String() != w {
			t.Errorf("route %d: %v, want %s", i, ps[i], w)
		}
	}
	got := ParsePrefixes([]string{"172.18.0.0/16", "fd00::/64", "nonsense", " 10.200.0.5/27"})
	if len(got) != 2 || got[1] != mustP("10.200.0.0/27") {
		t.Errorf("%v", got)
	}
}

func TestServerSources(t *testing.T) {
	src := ServerSources()
	// The app range part covers the candidates exactly.
	for b := 0; b < 256; b++ {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(b), 0, 0}), 16)
		_, in := ServerSource(p, src)
		if want := b >= 200 && b <= 250; in != want {
			t.Errorf("10.%d.0.0/16: in %v, want %v", b, in, want)
		}
	}
	for s, want := range map[string]bool{"172.17.0.0/16": true, "127.0.0.1/32": true, "fd12::/64": true, "::1/128": true,
		"10.0.0.0/8": true, "198.51.100.0/24": false, "192.0.2.7/32": false, "2001:db8::/32": false, "192.168.1.0/24": false} {
		if _, got := ServerSource(netip.MustParsePrefix(s), src); got != want {
			t.Errorf("%s: %v, want %v", s, got, want)
		}
	}
}
