package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

func TestWorkspaceFlags(t *testing.T) {
	var w workspaceFlags
	if err := w.Set("name=team-a,gateway=http://192.0.2.10:80,range=100.96.1.0/24"); err != nil {
		t.Fatal(err)
	}
	if len(w) != 1 || w[0].name != "team-a" || w[0].gateway != "http://192.0.2.10:80" || w[0].block != netip.MustParsePrefix("100.96.1.0/24") {
		t.Fatalf("parsed %+v", w)
	}
	for _, bad := range []string{
		"name=team-b,gateway=http://192.0.2.11:80",                       // no range
		"name=team-b,gateway=ftp://192.0.2.11,range=100.96.2.0/24",       // not http
		"name=team-b,gateway=http://192.0.2.11:80,range=10.0.0.0/24",     // outside the range
		"name=team-b,gateway=http://192.0.2.11:80,range=100.96.2.0/23",   // not a /24
		"name=team-a,gateway=http://192.0.2.11:80,range=100.96.2.0/24",   // twice
		"name=team-b,gateway=http://192.0.2.11:80,range=100.96.1.0/24",   // shared block
		"name=team-b,gateway=http://192.0.2.11:80,range=100.96.2.0/24,x", // stray
	} {
		if err := w.Set(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// fakeSink records what the sync does to the tunnel.
type fakeSink struct {
	devices map[tunnel.PublicKey]tunnel.Device
	names   map[string][]string
	sets    int
}

func newFakeSink() *fakeSink {
	return &fakeSink{devices: map[tunnel.PublicKey]tunnel.Device{}, names: map[string][]string{}}
}

func (f *fakeSink) SetDevice(d tunnel.Device) error {
	f.sets++
	f.devices[d.PublicKey] = d
	return nil
}
func (f *fakeSink) RemovePeer(pub tunnel.PublicKey) error { delete(f.devices, pub); return nil }
func (f *fakeSink) SetPrivateNames(ws string, names []string) {
	if len(names) == 0 {
		delete(f.names, ws)
		return
	}
	f.names[ws] = names
}

func testKey(t *testing.T) (tunnel.PublicKey, string) {
	t.Helper()
	k, err := tunnel.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k.Public(), k.Public().String()
}

func TestTunnelPeersApply(t *testing.T) {
	sink := newFakeSink()
	p := newTunnelPeers(sink, tunnel.PublicKey{}, slog.New(slog.DiscardHandler), []tunnelWorkspace{
		{name: "team-a", block: netip.MustParsePrefix("100.96.1.0/24")},
		{name: "team-b", block: netip.MustParsePrefix("100.96.2.0/24")},
	})
	conn, connS := testKey(t)
	person, personS := testKey(t)
	_, outsideS := testKey(t)
	snap := netpeers.Snapshot{
		Workspace: "team-a", Enabled: true, PeopleReady: false,
		Devices: []netpeers.Device{
			{PublicKey: connS, Addr: netip.MustParseAddr("100.96.1.1"), Kind: netpeers.KindConnector, Name: "Front office"},
			{PublicKey: personS, Addr: netip.MustParseAddr("100.96.1.2"), Kind: netpeers.KindPerson, Name: "Ana's laptop"},
			// Another workspace's address: refused.
			{PublicKey: outsideS, Addr: netip.MustParseAddr("100.96.2.9"), Kind: netpeers.KindConnector},
			{PublicKey: "not a key", Addr: netip.MustParseAddr("100.96.1.3"), Kind: netpeers.KindConnector},
		},
		PrivateNames: []string{"app.team-a.example.com"},
	}
	if err := p.apply("team-a", snap); err != nil {
		t.Fatal(err)
	}
	// People wait for a fresh member list; connectors don't.
	if len(sink.devices) != 1 || sink.devices[conn].Workspace != "team-a" || sink.devices[conn].Kind != tunnel.KindConnector {
		t.Fatalf("devices %+v", sink.devices)
	}
	if !slices.Equal(sink.names["team-a"], []string{"app.team-a.example.com"}) {
		t.Fatalf("names %v", sink.names)
	}
	snap.PeopleReady = true
	if err := p.apply("team-a", snap); err != nil {
		t.Fatal(err)
	}
	if len(sink.devices) != 2 || sink.devices[person].Kind != tunnel.KindPerson {
		t.Fatalf("devices %+v", sink.devices)
	}
	// Unchanged devices are not set again.
	sets := sink.sets
	if err := p.apply("team-a", snap); err != nil || sink.sets != sets {
		t.Fatalf("err %v, sets %d then %d", err, sets, sink.sets)
	}
	// Another workspace may not take team-a's device.
	if err := p.apply("team-b", netpeers.Snapshot{Workspace: "team-b", Enabled: true, PeopleReady: true, Devices: []netpeers.Device{
		{PublicKey: connS, Addr: netip.MustParseAddr("100.96.2.1"), Kind: netpeers.KindConnector},
	}}); err != nil {
		t.Fatal(err)
	}
	if sink.devices[conn].Workspace != "team-a" {
		t.Fatalf("team-b moved team-a's device: %+v", sink.devices[conn])
	}
	// A gateway answering for another workspace changes nothing.
	if err := p.apply("team-a", netpeers.Snapshot{Workspace: "team-b", Enabled: false}); err == nil || len(sink.devices) != 2 {
		t.Fatalf("err %v devices %d", err, len(sink.devices))
	}
	// Turned off: every device and name goes.
	snap.Enabled = false
	if err := p.apply("team-a", snap); err != nil {
		t.Fatal(err)
	}
	if len(sink.devices) != 0 || len(sink.names) != 0 {
		t.Fatalf("off, but devices %+v names %v", sink.devices, sink.names)
	}
	// A revoked device (missing from the list) goes.
	snap.Enabled = true
	_ = p.apply("team-a", snap)
	snap.Devices = snap.Devices[:1]
	if err := p.apply("team-a", snap); err != nil {
		t.Fatal(err)
	}
	if _, ok := sink.devices[person]; ok || len(sink.devices) != 1 {
		t.Fatalf("devices %+v after a revoke", sink.devices)
	}
}

// The poll reads the gateway through netpeers.HTTPSource and applies it.
func TestTunnelPeersPoll(t *testing.T) {
	_, connS := testKey(t)
	gw := httptest.NewServer(netpeers.PeersHandler(func(context.Context) (netpeers.Snapshot, error) {
		return netpeers.Snapshot{Workspace: "team-a", Enabled: true, Devices: []netpeers.Device{
			{PublicKey: connS, Addr: netip.MustParseAddr("100.96.1.1"), Kind: netpeers.KindConnector},
		}}, nil
	}, writeHash(t, "secret-token")))
	defer gw.Close()
	sink := newFakeSink()
	p := newTunnelPeers(sink, tunnel.PublicKey{}, slog.New(slog.DiscardHandler), []tunnelWorkspace{{name: "team-a", block: netip.MustParsePrefix("100.96.1.0/24")}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	src := &netpeers.HTTPSource{BaseURL: gw.URL, Token: "secret-token"}
	go func() { p.poll(ctx, "team-a", src, time.Hour); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.mu.Lock()
		n := len(p.have["team-a"])
		p.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the poll applied nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestTunnelInfoMux(t *testing.T) {
	k, err := tunnel.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := tunnel.New(tunnel.Config{PrivateKey: k, UDPAddr: "127.0.0.1:0", Upstream: "127.0.0.1:1", DNSUpstream: "127.0.0.1:53"})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	one := []tunnelWorkspace{{name: "hatchyard", block: netip.MustParsePrefix("100.96.1.0/24")}}
	ts := httptest.NewServer(tunnelInfoMux(srv, one, "connect.example.com"))
	defer ts.Close()
	resp, err := http.Get(ts.URL + netpeers.InfoPath + "?ws=hatchyard")
	if err != nil {
		t.Fatal(err)
	}
	var in netpeers.Info
	if err := json.NewDecoder(resp.Body).Decode(&in); err != nil || resp.StatusCode != 200 {
		t.Fatalf("status %d err %v", resp.StatusCode, err)
	}
	resp.Body.Close()
	if in.PublicKey != k.Public().String() || in.Range != netip.MustParsePrefix("100.96.1.0/24") || in.Endpoint != "connect.example.com" {
		t.Fatalf("info %+v", in)
	}
	for _, u := range []string{netpeers.InfoPath + "?ws=other", netpeers.StatusPath + "?ws=other", netpeers.InfoPath} {
		resp, err := http.Get(ts.URL + u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", u, resp.StatusCode)
		}
	}
	resp, err = http.Get(ts.URL + netpeers.StatusPath + "?ws=hatchyard")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status: %d", resp.StatusCode)
	}

	// Two workspaces: the tunnel cannot yet tell which namespace a caller
	// is in, so it refuses rather than guess.
	two := append(one, tunnelWorkspace{name: "team-b", block: netip.MustParsePrefix("100.96.2.0/24")})
	ts2 := httptest.NewServer(tunnelInfoMux(srv, two, "connect.example.com"))
	defer ts2.Close()
	resp, err = http.Get(ts2.URL + netpeers.InfoPath + "?ws=hatchyard")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("two workspaces: %d, want 403", resp.StatusCode)
	}
}

// writeHash keeps token's sha256 where a gateway would read it.
func writeHash(t *testing.T, token string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(token))
	p := filepath.Join(t.TempDir(), "hash")
	if err := os.WriteFile(p, []byte(hex.EncodeToString(sum[:])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunTunnelWorkspaceNeedsToken(t *testing.T) {
	dir := t.TempDir()
	code, _, errOut := run(t, "tunnel", "--key-file", dir+"/key", "--create-key", "--upstream", "127.0.0.1:1",
		"--workspace", "name=hatchyard,gateway=http://192.0.2.10:80,range=100.96.1.0/24")
	if code == 0 || !strings.Contains(errOut, "read token") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

// The key rules: the first workspace to list a key keeps it (never
// last-wins) and a WARN names both workspaces but not the key in full; the
// other may take it once the holder drops it; the tunnel's own key is
// never a device; an address must sit in the workspace's own /24.
func TestTunnelPeersKeyRules(t *testing.T) {
	self, selfS := testKey(t)
	shared, sharedS := testKey(t)
	other, otherS := testKey(t)
	dev := func(key, addr string) netpeers.Device {
		return netpeers.Device{PublicKey: key, Addr: netip.MustParseAddr(addr), Kind: netpeers.KindConnector, Name: "d"}
	}
	snapOf := func(ws string, ds ...netpeers.Device) netpeers.Snapshot {
		return netpeers.Snapshot{Workspace: ws, Enabled: true, PeopleReady: true, Devices: ds}
	}
	type step struct {
		ws   string
		snap netpeers.Snapshot
	}
	for _, tc := range []struct {
		name      string
		steps     []step
		wantOwner map[tunnel.PublicKey]string // key -> workspace on the tunnel
		wantCount int
		wantLog   []string
	}{{
		name: "first holder keeps the key",
		steps: []step{
			{"team-a", snapOf("team-a", dev(sharedS, "100.96.1.1"))},
			{"team-b", snapOf("team-b", dev(sharedS, "100.96.2.1"))},
		},
		wantOwner: map[tunnel.PublicKey]string{shared: "team-a"},
		wantCount: 1,
		wantLog:   []string{"level=WARN", "workspace=team-b", "holder=team-a", "key=" + sharedS[:8]},
	}, {
		name: "first holder keeps it on every later poll",
		steps: []step{
			{"team-a", snapOf("team-a", dev(sharedS, "100.96.1.1"))},
			{"team-b", snapOf("team-b", dev(sharedS, "100.96.2.1"))},
			{"team-a", snapOf("team-a", dev(sharedS, "100.96.1.1"))},
			{"team-b", snapOf("team-b", dev(sharedS, "100.96.2.1"))},
		},
		wantOwner: map[tunnel.PublicKey]string{shared: "team-a"},
		wantCount: 1,
	}, {
		name: "the other takes it once the holder drops it",
		steps: []step{
			{"team-a", snapOf("team-a", dev(sharedS, "100.96.1.1"))},
			{"team-b", snapOf("team-b", dev(sharedS, "100.96.2.1"))},
			{"team-a", snapOf("team-a")},
			{"team-b", snapOf("team-b", dev(sharedS, "100.96.2.1"))},
		},
		wantOwner: map[tunnel.PublicKey]string{shared: "team-b"},
		wantCount: 1,
	}, {
		name: "the tunnel's own key is never a device",
		steps: []step{
			{"team-a", snapOf("team-a", dev(selfS, "100.96.1.1"), dev(otherS, "100.96.1.2"))},
		},
		wantOwner: map[tunnel.PublicKey]string{other: "team-a"},
		wantCount: 1,
		wantLog:   []string{"level=WARN", "own key", "workspace=team-a"},
	}, {
		name: "an address in another workspace's /24 is refused",
		steps: []step{
			{"team-a", snapOf("team-a", dev(sharedS, "100.96.2.1"))},
		},
		wantLog: []string{"level=WARN", "outside its workspace's block"},
	}, {
		name: "the tunnel's own address is refused",
		steps: []step{
			{"team-a", snapOf("team-a", dev(sharedS, "100.96.0.1"))},
		},
	}, {
		name: "a network or broadcast address is refused",
		steps: []step{
			{"team-a", snapOf("team-a", dev(sharedS, "100.96.1.0"), dev(otherS, "100.96.1.255"))},
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			sink := newFakeSink()
			p := newTunnelPeers(sink, self, slog.New(slog.NewTextHandler(&logs, nil)), []tunnelWorkspace{
				{name: "team-a", block: netip.MustParsePrefix("100.96.1.0/24")},
				{name: "team-b", block: netip.MustParsePrefix("100.96.2.0/24")},
			})
			for _, s := range tc.steps {
				if err := p.apply(s.ws, s.snap); err != nil {
					t.Fatal(err)
				}
			}
			if len(sink.devices) != tc.wantCount {
				t.Fatalf("devices %+v, want %d", sink.devices, tc.wantCount)
			}
			if _, ok := sink.devices[self]; ok {
				t.Fatal("the tunnel's own key is a device")
			}
			for k, ws := range tc.wantOwner {
				if sink.devices[k].Workspace != ws || p.owner[k] != ws {
					t.Fatalf("key held by %q (owner %q), want %q", sink.devices[k].Workspace, p.owner[k], ws)
				}
			}
			for _, w := range tc.wantLog {
				if !strings.Contains(logs.String(), w) {
					t.Errorf("log lacks %q:\n%s", w, logs.String())
				}
			}
			for _, full := range []string{selfS, sharedS, otherS} {
				if strings.Contains(logs.String(), full) {
					t.Fatalf("a key is logged in full:\n%s", logs.String())
				}
			}
		})
	}
}

// scriptSource answers each Snapshot with snap, or err when set.
type scriptSource struct {
	snap netpeers.Snapshot
	err  error
}

func (s *scriptSource) Snapshot(context.Context) (netpeers.Snapshot, error) { return s.snap, s.err }

// A gateway that cannot be read keeps the tunnel's devices, but not its
// people's for longer than netpeers.PeopleFreshFor after the last good
// read; its connectors stay. A good read brings the people back.
func TestTunnelPeersStaleGatewayDropsPeople(t *testing.T) {
	sink := newFakeSink()
	p := newTunnelPeers(sink, tunnel.PublicKey{}, slog.New(slog.DiscardHandler), []tunnelWorkspace{{name: "team-a", block: netip.MustParsePrefix("100.96.1.0/24")}})
	conn, connS := testKey(t)
	person, personS := testKey(t)
	src := &scriptSource{snap: netpeers.Snapshot{Workspace: "team-a", Enabled: true, PeopleReady: true, Devices: []netpeers.Device{
		{PublicKey: connS, Addr: netip.MustParseAddr("100.96.1.1"), Kind: netpeers.KindConnector},
		{PublicKey: personS, Addr: netip.MustParseAddr("100.96.1.2"), Kind: netpeers.KindPerson},
	}}}
	ctx := context.Background()
	start := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	has := func(when string, wantPerson bool) {
		t.Helper()
		if _, ok := sink.devices[conn]; !ok {
			t.Fatalf("%s: the connector is gone", when)
		}
		if _, ok := sink.devices[person]; ok != wantPerson {
			t.Fatalf("%s: person device held %v, want %v", when, ok, wantPerson)
		}
	}
	if err := p.sync(ctx, "team-a", src, start); err != nil {
		t.Fatal(err)
	}
	has("after a good read", true)

	src.err = errors.New("gateway down")
	if err := p.sync(ctx, "team-a", src, start.Add(netpeers.PeopleFreshFor-time.Second)); err == nil {
		t.Fatal("a failed read reported no error")
	}
	has("a failed read within the window", true)
	if err := p.sync(ctx, "team-a", src, start.Add(netpeers.PeopleFreshFor)); err == nil {
		t.Fatal("a failed read reported no error")
	}
	has("a week without a read", false)
	sets := sink.sets
	_ = p.sync(ctx, "team-a", src, start.Add(netpeers.PeopleFreshFor+time.Hour))
	has("still unreadable", false)
	if sink.sets != sets {
		t.Fatalf("the stale workspace was applied again (%d sets, had %d)", sink.sets, sets)
	}

	src.err = nil
	if err := p.sync(ctx, "team-a", src, start.Add(netpeers.PeopleFreshFor+2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	has("readable again", true)
}

// A gateway never read since the tunnel started gives the tunnel nothing
// to hold, and a failed read changes nothing.
func TestTunnelPeersNeverReadHoldsNothing(t *testing.T) {
	sink := newFakeSink()
	p := newTunnelPeers(sink, tunnel.PublicKey{}, slog.New(slog.DiscardHandler), []tunnelWorkspace{{name: "team-a", block: netip.MustParsePrefix("100.96.1.0/24")}})
	src := &scriptSource{err: errors.New("gateway down")}
	if err := p.sync(context.Background(), "team-a", src, time.Now().Add(netpeers.PeopleFreshFor*2)); err == nil {
		t.Fatal("a failed read reported no error")
	}
	if len(sink.devices) != 0 || sink.sets != 0 {
		t.Fatalf("devices %+v after only failed reads", sink.devices)
	}
}
