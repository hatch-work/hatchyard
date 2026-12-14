package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The private network's migration is number 41.
func TestNetworkMigrationIs41(t *testing.T) {
	s := open(t)
	for _, table := range []string{"network_settings", "tunnel_peers", "office_targets", "network_join_codes"} {
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s: %d %v", table, n, err)
		}
	}
	// It is the 41st entry: the tables are not there after 40.
	if want := 41; len(migrations) < want {
		t.Fatalf("only %d migrations", len(migrations))
	}
	for i, m := range migrations[:40] {
		if strings.Contains(m, "CREATE TABLE tunnel_peers") {
			t.Fatalf("tunnel_peers made in migration %d", i+1)
		}
	}
	if !strings.Contains(migrations[40], "CREATE TABLE tunnel_peers") {
		t.Fatal("migration 41 does not make tunnel_peers")
	}
}

func TestNetworkOffByDefaultAndRevMoves(t *testing.T) {
	s := open(t)
	on, rev, err := s.NetworkSettings()
	if err != nil || on || rev != 0 {
		t.Fatalf("%v %d %v", on, rev, err)
	}
	if err := s.SetNetworkEnabled(true); err != nil {
		t.Fatal(err)
	}
	on, rev2, _ := s.NetworkSettings()
	if !on || rev2 <= rev {
		t.Fatalf("on %v rev %d", on, rev2)
	}
}

func seq() func(used []string) (string, error) {
	return func(used []string) (string, error) {
		return fmt.Sprintf("100.96.1.%d", len(used)+1), nil
	}
}

func TestJoinConnector(t *testing.T) {
	s := open(t)
	now := time.Unix(1_800_000_000, 0)
	if err := s.AddConnector("c1", "Front office", now, "aa", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	p, err := s.TunnelPeer("c1")
	if err != nil || p.PublicKey != "" || p.Address != "" {
		t.Fatalf("before join: %+v %v", p, err)
	}
	if _, err := s.JoinConnector(JoinInput{CodeHash: "bb", PublicKey: "K1"}, now, seq()); !errors.Is(err, ErrJoinUnknown) {
		t.Fatalf("unknown code: %v", err)
	}
	if _, err := s.JoinConnector(JoinInput{CodeHash: "aa", PublicKey: "K1"}, now.Add(time.Hour), seq()); !errors.Is(err, ErrJoinExpired) {
		t.Fatalf("expired code: %v", err)
	}
	_, rev, _ := s.NetworkSettings()
	p, err = s.JoinConnector(JoinInput{CodeHash: "AA", PublicKey: "K1", Version: "v1", LANAddress: "192.168.1.5"}, now.Add(time.Minute), seq())
	if err != nil || p.Address != "100.96.1.1" || p.PublicKey != "K1" || p.Version != "v1" || p.LANAddress != "192.168.1.5" {
		t.Fatalf("join: %+v %v", p, err)
	}
	if _, rev2, _ := s.NetworkSettings(); rev2 <= rev {
		t.Fatal("rev did not move")
	}
	if _, err := s.JoinConnector(JoinInput{CodeHash: "aa", PublicKey: "K2"}, now.Add(2*time.Minute), seq()); !errors.Is(err, ErrJoinUsed) {
		t.Fatalf("reused code: %v", err)
	}
	// A second connector with the first one's key: refused, its code
	// unused.
	if err := s.AddConnector("c2", "Back office", now, "cc", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JoinConnector(JoinInput{CodeHash: "cc", PublicKey: "K1"}, now, seq()); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("taken key: %v", err)
	}
	if p, err := s.JoinConnector(JoinInput{CodeHash: "cc", PublicKey: "K3"}, now, seq()); err != nil || p.Address != "100.96.1.2" {
		t.Fatalf("second join: %+v %v", p, err)
	}
	// A connector joins once: a second code for it (none is ever made)
	// changes nothing.
	if _, err := s.db.Exec(`INSERT INTO network_join_codes (connector, code_hash, expires_at) VALUES ('c1', 'dd', ?)`, now.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JoinConnector(JoinInput{CodeHash: "dd", PublicKey: "K9"}, now, seq()); !errors.Is(err, ErrJoinUsed) {
		t.Fatalf("second join of one connector: %v", err)
	}
	if known, _ := s.JoinCodeKnown("AA"); !known {
		t.Fatal("a used code is not known")
	}
	if known, _ := s.JoinCodeKnown("zz"); known {
		t.Fatal("an unknown code is known")
	}
}

func TestJoinRemovedConnector(t *testing.T) {
	s := open(t)
	now := time.Unix(1_800_000_000, 0)
	_ = s.AddConnector("c1", "Front office", now, "aa", now.Add(time.Hour))
	if _, err := s.db.Exec(`INSERT INTO network_join_codes (connector, code_hash, expires_at) VALUES ('gone', 'ee', ?)`, now.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JoinConnector(JoinInput{CodeHash: "ee", PublicKey: "K1"}, now, seq()); !errors.Is(err, ErrJoinRemoved) {
		t.Fatalf("%v", err)
	}
	if _, err := s.RevokeTunnelPeer("c1", PeerConnector, now); err != nil {
		t.Fatal(err)
	}
	// Its codes went with it.
	if _, err := s.JoinConnector(JoinInput{CodeHash: "aa", PublicKey: "K1"}, now, seq()); !errors.Is(err, ErrJoinUnknown) {
		t.Fatalf("%v", err)
	}
}

func TestPersonPeersRevokeAndPrune(t *testing.T) {
	s := open(t)
	t0 := time.Unix(1_800_000_000, 0)
	add := func(id, member, key string, at time.Time) TunnelPeer {
		t.Helper()
		p, err := s.AddPersonPeer(TunnelPeer{ID: id, Member: member, Name: id, CreatedAt: at}, func(used []string) (string, string, error) {
			a, _ := seq()(used)
			return a, key, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	add("p1", "11", "KA", t0)
	add("p2", "11", "KB", t0)
	add("p3", "22", "KC", t0)
	late := add("p4", "33", "KD", t0.Add(time.Hour))
	if late.Address != "100.96.1.4" {
		t.Fatalf("%+v", late)
	}
	if _, err := s.AddPersonPeer(TunnelPeer{ID: "p5", Member: "11", Name: "x", CreatedAt: t0}, func([]string) (string, string, error) { return "100.96.1.9", "KA", nil }); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("taken key: %v", err)
	}
	// Wrong kind: a person's device is not a connector.
	if _, err := s.RevokeTunnelPeer("p1", PeerConnector, t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("%v", err)
	}
	got, err := s.RevokeMemberPeers("11", t0)
	if err != nil || len(got) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	// Prune keeps 22, and never judges p4 (made after the read).
	got, err = s.PruneMemberPeers(map[string]bool{"22": true}, t0.Add(time.Minute), t0)
	if err != nil || len(got) != 0 {
		t.Fatalf("prune: %+v %v", got, err)
	}
	got, err = s.PruneMemberPeers(map[string]bool{}, t0.Add(time.Minute), t0)
	if err != nil || len(got) != 1 || got[0].ID != "p3" {
		t.Fatalf("prune: %+v %v", got, err)
	}
	left, _ := s.TunnelPeers()
	if len(left) != 1 || left[0].ID != "p4" {
		t.Fatalf("left %+v", left)
	}
	// A revoked device's key and address are free again.
	again := add("p6", "22", "KC", t0)
	if again.Address != "100.96.1.2" {
		t.Fatalf("%+v", again)
	}
}

func TestOfficeTargetNames(t *testing.T) {
	s := open(t)
	now := time.Unix(1_800_000_000, 0)
	_ = s.AddConnector("c1", "Front office", now, "aa", now.Add(time.Hour))
	if err := s.SetOfficeTargetName("nope", "erp.lan:8080", "ERP"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if err := s.SetOfficeTargetName("c1", "erp.lan:8080", "ERP"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOfficeTargetName("c1", "erp.lan:8080", "Old ERP"); err != nil {
		t.Fatal(err)
	}
	list, _ := s.OfficeTargetNames()
	if len(list) != 1 || list[0].Name != "Old ERP" {
		t.Fatalf("%+v", list)
	}
	if _, err := s.RevokeTunnelPeer("c1", PeerConnector, now); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.OfficeTargetNames(); len(list) != 0 {
		t.Fatalf("names outlived their connector: %+v", list)
	}
}

func TestAllowTunnelRoundTrip(t *testing.T) {
	cases := []struct{ stored, mode string }{
		{"", model.AllowAnyone},
		{`{"mode":"tunnel","from":[]}`, model.AllowTunnel},
		{`{"mode":"networks","from":[{"cidr":"203.0.113.0/24"}]}`, model.AllowNetworks},
		// A mode this release doesn't know is nobody, never anyone.
		{`{"mode":"later","from":[]}`, model.AllowNetworks},
	}
	for _, c := range cases {
		var a model.App
		if err := readAllow(&a, c.stored); err != nil || a.AllowMode != c.mode {
			t.Errorf("%s: %q %v", c.stored, a.AllowMode, err)
		}
	}
	a := model.App{AllowMode: model.AllowTunnel, AllowFrom: []model.AllowEntry{{CIDR: "203.0.113.0/24"}}}
	if got := allowJSON(a); got != `{"mode":"tunnel","from":[]}` {
		t.Fatalf("%s", got)
	}
}

func TestPruneUnjoinedConnectors(t *testing.T) {
	s := open(t)
	now := time.Unix(1_800_000_000, 0)
	old := now.Add(-10 * 24 * time.Hour)
	if err := s.AddConnector("never", "Never started", old, "h1", old.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddConnector("fresh", "Just added", now.Add(-time.Hour), "h2", now); err != nil {
		t.Fatal(err)
	}
	if err := s.AddConnector("joined", "Front office", old, "h3", old.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JoinConnector(JoinInput{CodeHash: "h3", PublicKey: "KEY3"}, old.Add(time.Minute), seq()); err != nil {
		t.Fatal(err)
	}
	_, rev, _ := s.NetworkSettings()

	gone, err := s.PruneUnjoinedConnectors(now.Add(-7*24*time.Hour), now)
	if err != nil || len(gone) != 1 || gone[0].ID != "never" || gone[0].RevokedAt.IsZero() {
		t.Fatalf("%+v %v", gone, err)
	}
	peers, _ := s.TunnelPeers()
	if len(peers) != 2 || peers[0].ID != "joined" || peers[1].ID != "fresh" {
		t.Fatalf("left %+v", peers)
	}
	if ok, _ := s.JoinCodeKnown("h1"); ok {
		t.Fatal("the removed connector's code is still kept")
	}
	if _, rev2, _ := s.NetworkSettings(); rev2 <= rev {
		t.Fatalf("rev %d -> %d", rev, rev2)
	}
	// Nothing left to remove: no write, rev stays.
	_, rev, _ = s.NetworkSettings()
	if gone, err := s.PruneUnjoinedConnectors(now.Add(-7*24*time.Hour), now); err != nil || len(gone) != 0 {
		t.Fatalf("%+v %v", gone, err)
	}
	if _, rev2, _ := s.NetworkSettings(); rev2 != rev {
		t.Fatalf("an empty prune moved rev %d -> %d", rev, rev2)
	}
}
