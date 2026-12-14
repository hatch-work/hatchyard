package tunnel

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"
)

// The private network's address plan. Everything about it is here, in one
// place: the range, the server's own address, the size of each workspace's
// share, and the limits that follow from them.
var (
	// Range is every address the private network uses. It sits inside the
	// carrier-grade NAT block 100.64.0.0/10, so it can clash with a carrier
	// or another VPN; the connector warns when it does.
	Range = netip.MustParsePrefix("100.96.0.0/12")

	// ServerAddr is the server's own address on the private network: the
	// front door every connector and VPN device talks to.
	ServerAddr = netip.MustParseAddr("100.96.0.1")

	// serverBlock is the /24 holding ServerAddr. No workspace gets it.
	serverBlock = netip.PrefixFrom(ServerAddr, WorkspaceBits).Masked()

	// avoided is never handed out: 100.100.100.100 is a well-known
	// resolver address of another VPN product, so the whole /16 stays clear.
	avoided = netip.MustParsePrefix("100.100.0.0/16")
)

const (
	// WorkspaceBits is the size of each workspace's share: one /24.
	WorkspaceBits = 24

	// MaxDevicesPerWorkspace is how many connectors and VPN devices one
	// workspace can have: hosts .1 to .254 of its /24.
	MaxDevicesPerWorkspace = 254

	// MaxWorkspaces is how many /24s the range holds once the server's
	// /24 and the avoided /16 are left out: 4096 - 1 - 256.
	MaxWorkspaces = 1<<(WorkspaceBits-12) - 1 - 1<<(WorkspaceBits-16)
)

// ValidPeerAddr reports whether a is an address a device may have: inside
// the range, outside the server's /24 and the avoided /16, and neither the
// first nor the last address of its /24.
func ValidPeerAddr(a netip.Addr) error {
	if !a.Is4() || !Range.Contains(a) {
		return fmt.Errorf("%s is outside the private network's range %s", a, Range)
	}
	if serverBlock.Contains(a) {
		return fmt.Errorf("%s is in the server's own block %s", a, serverBlock)
	}
	if avoided.Contains(a) {
		return fmt.Errorf("%s is in %s, which is never used", a, avoided)
	}
	if host := a.As4()[3]; host == 0 || host == 255 {
		return fmt.Errorf("%s is not a device address", a)
	}
	return nil
}

// DeviceAddr is host n (1 to MaxDevicesPerWorkspace) of a workspace's /24.
func DeviceAddr(ws netip.Prefix, n int) (netip.Addr, error) {
	if ws.Bits() != WorkspaceBits || !ws.Addr().Is4() {
		return netip.Addr{}, fmt.Errorf("%s is not a workspace block", ws)
	}
	if n < 1 || n > MaxDevicesPerWorkspace {
		return netip.Addr{}, fmt.Errorf("device number %d is outside 1 to %d", n, MaxDevicesPerWorkspace)
	}
	b := ws.Masked().Addr().As4()
	b[3] = byte(n)
	return netip.AddrFrom4(b), nil
}

// NextDeviceAddr is the lowest device address of ws that is not in used.
func NextDeviceAddr(ws netip.Prefix, used []netip.Addr) (netip.Addr, error) {
	taken := make(map[netip.Addr]bool, len(used))
	for _, a := range used {
		taken[a] = true
	}
	for n := 1; n <= MaxDevicesPerWorkspace; n++ {
		a, err := DeviceAddr(ws, n)
		if err != nil {
			return netip.Addr{}, err
		}
		if !taken[a] {
			return a, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("all %d device addresses of %s are in use", MaxDevicesPerWorkspace, ws)
}

// ErrRangeFull is returned when every workspace block is taken.
var ErrRangeFull = errors.New("every block of the private network's range is taken")

// Allocator hands each workspace, by key (its namespace), one /24 of the
// range, and gives the same key the same block every time. It keeps no
// state of its own on disk: the caller stores the result and passes it back
// to NewAllocator at start.
type Allocator struct {
	mu    sync.Mutex
	byKey map[string]netip.Prefix
	taken map[netip.Prefix]bool
}

// NewAllocator starts from the blocks already handed out.
func NewAllocator(existing map[string]netip.Prefix) (*Allocator, error) {
	a := &Allocator{byKey: map[string]netip.Prefix{}, taken: map[netip.Prefix]bool{}}
	for k, p := range existing {
		if !usableBlock(p) {
			return nil, fmt.Errorf("workspace %q has block %s, which is not a usable /%d of %s", k, p, WorkspaceBits, Range)
		}
		if a.taken[p] {
			return nil, fmt.Errorf("block %s is given to two workspaces", p)
		}
		a.byKey[k] = p
		a.taken[p] = true
	}
	return a, nil
}

func usableBlock(p netip.Prefix) bool {
	return p.Bits() == WorkspaceBits && p.Addr().Is4() && p == p.Masked() &&
		Range.Contains(p.Addr()) && p != serverBlock && !avoided.Overlaps(p)
}

// Workspace returns the key's block, handing out the lowest free one the
// first time.
func (a *Allocator) Workspace(key string) (netip.Prefix, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p, ok := a.byKey[key]; ok {
		return p, nil
	}
	for p := serverBlock; Range.Contains(p.Addr()); p = nextBlock(p) {
		if usableBlock(p) && !a.taken[p] {
			a.byKey[key] = p
			a.taken[p] = true
			return p, nil
		}
	}
	return netip.Prefix{}, ErrRangeFull
}

// Release frees the key's block for reuse.
func (a *Allocator) Release(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p, ok := a.byKey[key]; ok {
		delete(a.byKey, key)
		delete(a.taken, p)
	}
}

func nextBlock(p netip.Prefix) netip.Prefix {
	b := p.Addr().As4()
	b[2]++
	if b[2] == 0 {
		b[1]++
	}
	return netip.PrefixFrom(netip.AddrFrom4(b), WorkspaceBits)
}
