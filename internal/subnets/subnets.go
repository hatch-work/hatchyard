// Package subnets picks the address ranges of the Docker edition's app
// networks (section 3.3 of docs/specs/2026-12-12-docker-edition.md).
//
// At first start the runner picks one private /16, the app range, that
// overlaps no network Docker has and no route of the host. Each app
// network then gets a /27 of it (30 addresses: the app, its dependencies,
// Caddy and the shared databases), room for 2048 apps, without touching
// Docker's own default pool, which runs out at about 30 networks.
//
// The choice is kept in the caller's store (the runner keeps it through
// standalone, on /data), so it never changes once apps use it.
package subnets

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"strings"
	"sync"
)

// Bits are the sizes: an app range and an app network.
const (
	RangeBits  = 16
	SubnetBits = 27
)

// State is what the allocator keeps.
type State struct {
	// Range is the app range, empty before the first start.
	Range string `json:"range,omitempty"`
	// Subnets maps an owner (an app id, or shared-<instance>) to its /27.
	Subnets map[string]string `json:"subnets,omitempty"`
}

// Store keeps State. Load of a store that has none yet returns a zero
// State and no error.
type Store interface {
	Load(ctx context.Context) (State, error)
	Save(ctx context.Context, s State) error
}

// MemoryStore is a Store in memory, for tests and for a caller that keeps
// State inside a record of its own.
type MemoryStore struct {
	mu sync.Mutex
	s  State
}

// Load returns a copy of the state.
func (m *MemoryStore) Load(context.Context) (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copyState(m.s), nil
}

// Save keeps a copy of s.
func (m *MemoryStore) Save(_ context.Context, s State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.s = copyState(s)
	return nil
}

func copyState(s State) State {
	out := State{Range: s.Range, Subnets: map[string]string{}}
	for k, v := range s.Subnets {
		out.Subnets[k] = v
	}
	return out
}

// Candidates are the /16s the app range is picked from, in order: inside
// 10.0.0.0/8, away from the ranges clouds and VPNs most often use
// (10.0-10.20, 10.42-10.43 of k3s, 10.96 of Kubernetes services), and away
// from Docker's default pools (172.17-172.31, 192.168).
func Candidates() []netip.Prefix {
	var out []netip.Prefix
	for b := 200; b <= 250; b++ {
		out = append(out, netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(b), 0, 0}), RangeBits))
	}
	return out
}

// InUse lists the ranges the box uses now: every Docker network's range
// and the host's routes. The runner has no network of its own, so the
// host's routes come from the netguard container on the host's network
// (ParseProcRoute of its /proc/net/route).
type InUse func(ctx context.Context) ([]netip.Prefix, error)

// Allocator hands out app networks. It is safe for concurrent use.
type Allocator struct {
	Store Store
	InUse InUse
	// Candidates overrides the candidate /16s; nil is Candidates().
	Candidates []netip.Prefix

	mu sync.Mutex
}

var ownerRe = regexp.MustCompile(`^([0-9a-f]{32}|shared-[a-z0-9]{1,30})$`)

// ErrFull is an app range with no /27 left.
var ErrFull = errors.New("the app range has no free network left")

func overlaps(p netip.Prefix, used []netip.Prefix) bool {
	for _, u := range used {
		if p.Overlaps(u) {
			return true
		}
	}
	return false
}

// usedNow is InUse, without a default route (0.0.0.0/0 overlaps
// everything and blocks nothing).
func (a *Allocator) usedNow(ctx context.Context) ([]netip.Prefix, error) {
	if a.InUse == nil {
		return nil, nil
	}
	all, err := a.InUse(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not read the ranges the box uses: %w", err)
	}
	out := all[:0]
	for _, p := range all {
		if p.IsValid() && p.Bits() > 0 {
			out = append(out, p.Masked())
		}
	}
	return out, nil
}

// Range is the app range, picked and kept at the first call.
func (a *Allocator) Range(ctx context.Context) (netip.Prefix, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, err := a.Store.Load(ctx)
	if err != nil {
		return netip.Prefix{}, err
	}
	return a.rangeLocked(ctx, &st)
}

func (a *Allocator) rangeLocked(ctx context.Context, st *State) (netip.Prefix, error) {
	if st.Range != "" {
		p, err := netip.ParsePrefix(st.Range)
		if err != nil || p.Bits() != RangeBits || !p.Addr().Is4() || !p.Addr().IsPrivate() {
			return netip.Prefix{}, fmt.Errorf("the kept app range %q is not a private /16", st.Range)
		}
		return p, nil
	}
	used, err := a.usedNow(ctx)
	if err != nil {
		return netip.Prefix{}, err
	}
	cands := a.Candidates
	if cands == nil {
		cands = Candidates()
	}
	for _, c := range cands {
		if c.Bits() != RangeBits || !c.Addr().IsPrivate() || overlaps(c, used) {
			continue
		}
		st.Range = c.String()
		if err := a.Store.Save(ctx, *st); err != nil {
			return netip.Prefix{}, err
		}
		return c, nil
	}
	return netip.Prefix{}, errors.New("every private range Hatchyard picks app networks from is in use on this box; free one of 10.200.0.0/16 to 10.250.0.0/16 and start Hatchyard again")
}

// Allocate is owner's /27: the one it has, or the first free one. A /27
// that overlaps a range in use on the box (a network someone made by hand
// inside the app range) is skipped.
func (a *Allocator) Allocate(ctx context.Context, owner string) (netip.Prefix, error) {
	if !ownerRe.MatchString(owner) {
		return netip.Prefix{}, fmt.Errorf("%q is not an app id", owner)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st, err := a.Store.Load(ctx)
	if err != nil {
		return netip.Prefix{}, err
	}
	rng, err := a.rangeLocked(ctx, &st)
	if err != nil {
		return netip.Prefix{}, err
	}
	if s, ok := st.Subnets[owner]; ok {
		p, err := netip.ParsePrefix(s)
		if err != nil || p.Bits() != SubnetBits || !rng.Contains(p.Addr()) {
			return netip.Prefix{}, fmt.Errorf("the kept network %q of %s is not a /27 of the app range", s, owner)
		}
		return p, nil
	}
	taken := map[netip.Addr]bool{}
	for _, s := range st.Subnets {
		if p, err := netip.ParsePrefix(s); err == nil {
			taken[p.Addr()] = true
		}
	}
	used, err := a.usedNow(ctx)
	if err != nil {
		return netip.Prefix{}, err
	}
	base := binary.BigEndian.Uint32(rng.Addr().AsSlice())
	n := uint32(1) << (SubnetBits - RangeBits)
	for i := uint32(0); i < n; i++ {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], base+i<<(32-SubnetBits))
		p := netip.PrefixFrom(netip.AddrFrom4(b), SubnetBits)
		if taken[p.Addr()] || overlaps(p, used) {
			continue
		}
		if st.Subnets == nil {
			st.Subnets = map[string]string{}
		}
		st.Subnets[owner] = p.String()
		if err := a.Store.Save(ctx, st); err != nil {
			return netip.Prefix{}, err
		}
		return p, nil
	}
	return netip.Prefix{}, ErrFull
}

// Release gives owner's /27 back. One it does not have is fine.
func (a *Allocator) Release(ctx context.Context, owner string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, err := a.Store.Load(ctx)
	if err != nil {
		return err
	}
	if _, ok := st.Subnets[owner]; !ok {
		return nil
	}
	delete(st.Subnets, owner)
	return a.Store.Save(ctx, st)
}

// Subnets lists every /27 handed out, for the egress rules.
func (a *Allocator) Subnets(ctx context.Context) ([]netip.Prefix, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, err := a.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, s := range st.Subnets {
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p)
		}
	}
	return out, nil
}

// ParsePrefixes reads ranges such as Docker's network ranges; ones that do
// not parse, and IPv6 ones, are skipped.
func ParsePrefixes(in []string) []netip.Prefix {
	var out []netip.Prefix
	for _, s := range in {
		if p, err := netip.ParsePrefix(strings.TrimSpace(s)); err == nil && p.Addr().Is4() {
			out = append(out, p.Masked())
		}
	}
	return out
}

// ParseProcRoute reads Linux's /proc/net/route: each route's destination
// and mask, in the kernel's little-endian hex.
func ParseProcRoute(r io.Reader) ([]netip.Prefix, error) {
	sc := bufio.NewScanner(r)
	var out []netip.Prefix
	first := true
	for sc.Scan() {
		if first {
			first = false
			continue // the header
		}
		f := strings.Fields(sc.Text())
		if len(f) < 8 {
			continue
		}
		dst, err1 := leAddr(f[1])
		mask, err2 := leAddr(f[7])
		if err1 != nil || err2 != nil {
			continue
		}
		bits := 0
		m := binary.BigEndian.Uint32(mask.AsSlice())
		for m&0x80000000 != 0 {
			bits++
			m <<= 1
		}
		out = append(out, netip.PrefixFrom(dst, bits).Masked())
	}
	return out, sc.Err()
}

func leAddr(h string) (netip.Addr, error) {
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != 4 {
		return netip.Addr{}, fmt.Errorf("%q is not an address", h)
	}
	return netip.AddrFrom4([4]byte{b[3], b[2], b[1], b[0]}), nil
}

// ServerSources are source ranges a request reaching the Docker edition's
// Caddy from outside the server never has: the app range candidates, the
// first of Docker's default pools (172.16.0.0/12, also the address Docker's
// port forwarding shows for a client it proxies), loopback and IPv6 unique
// local addresses (Docker's IPv6 pools). A request from one of them comes
// from an app, from Docker, or from this server, so a restricted app
// refuses it whatever its list says, and its list may not name them. The
// runner adds the ranges of the Docker networks that exist (hy-front's
// among them).
func ServerSources() []netip.Prefix {
	return []netip.Prefix{
		// 10.200.0.0/16 to 10.250.0.0/16, as Candidates.
		netip.MustParsePrefix("10.200.0.0/13"),
		netip.MustParsePrefix("10.208.0.0/12"),
		netip.MustParsePrefix("10.224.0.0/12"),
		netip.MustParsePrefix("10.240.0.0/13"),
		netip.MustParsePrefix("10.248.0.0/15"),
		netip.MustParsePrefix("10.250.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("fc00::/7"),
	}
}

// ServerSource says which of sources p overlaps, if any.
func ServerSource(p netip.Prefix, sources []netip.Prefix) (netip.Prefix, bool) {
	for _, s := range sources {
		if s.Overlaps(p) {
			return s, true
		}
	}
	return netip.Prefix{}, false
}

// ServerSourceError is the plain refusal of a listed network that
// overlaps server, one of this server's own ranges.
func ServerSourceError(listed string, server netip.Prefix) error {
	return fmt.Errorf("the network %s overlaps %s, a range inside this server (its app networks, Docker's own networks or loopback). A request from there comes from an app or from Docker itself, not from the network you mean, so Hatchyard always refuses it. List the public addresses your clients connect from instead", listed, server)
}
