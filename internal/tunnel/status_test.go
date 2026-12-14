package tunnel

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestPersonConfig(t *testing.T) {
	sk, _ := GenerateKey()
	addr := netip.MustParseAddr("100.96.3.7")
	text, pub, err := PersonConfig(sk.Public(), addr, "connect.team-a.example.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"[Interface]\nPrivateKey = ", "Address = 100.96.3.7/32\n", "DNS = 100.96.0.1\n",
		"[Peer]\nPublicKey = " + sk.Public().String() + "\n",
		"Endpoint = connect.team-a.example.com:51830\n", "AllowedIPs = 100.96.0.1/32\n", "PersistentKeepalive = 25\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("config lacks %q:\n%s", want, text)
		}
	}
	// The private key in the text belongs to pub.
	line := text[strings.Index(text, "PrivateKey = ")+len("PrivateKey = "):]
	k, err := parsePrivateKey(line[:strings.Index(line, "\n")])
	if err != nil || k.Public() != pub {
		t.Fatalf("private key doesn't match pub: %v", err)
	}
	// Each call makes a new key.
	_, pub2, _ := PersonConfig(sk.Public(), addr, "connect.team-a.example.com")
	if pub2 == pub {
		t.Fatal("two setups got one key")
	}
	for _, bad := range []string{"", "connect.example.com\nPostUp = rm -rf /", "a b.example.com", "-x.example.com", "x..example.com"} {
		if _, _, err := PersonConfig(sk.Public(), addr, bad); err == nil {
			t.Errorf("endpoint %q accepted", bad)
		}
	}
	if _, _, err := PersonConfig(sk.Public(), ServerAddr, "connect.example.com"); err == nil {
		t.Error("the server's address accepted")
	}
}

func TestStatus(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var clock atomicTime
	clock.set(now)
	s, _ := testServer(t, Config{clock: clock.get})
	ka, _ := GenerateKey()
	kb, _ := GenerateKey()
	_ = s.SetDevice(Device{PublicKey: ka.Public(), Addr: addrA, Workspace: "team-a", Kind: KindConnector, Name: "Front office", Version: "v1.2.3"})
	_ = s.SetDevice(Device{PublicKey: kb.Public(), Addr: addrB, Workspace: "team-a", Kind: KindPerson})
	kc, _ := GenerateKey()
	_ = s.SetDevice(Device{PublicKey: kc.Public(), Addr: netip.MustParseAddr("100.96.2.9"), Workspace: "team-b", Kind: KindPerson, Name: "Other team"})
	if err := s.SetDevice(Device{PublicKey: kb.Public(), Addr: addrB, Kind: "robot"}); err == nil {
		t.Fatal("an unknown kind was accepted")
	}

	testDevice(t, s, ka, addrA)
	waitUntil(t, "a handshake", 5*time.Second, func() bool {
		st, _ := s.StatusFor("team-a")
		return st[0].LastSeen != nil
	})
	clock.set(time.Now())
	st, err := s.StatusFor("team-a")
	if err != nil || len(st) != 2 {
		t.Fatalf("%v %v", st, err)
	}
	a, b := st[0], st[1]
	if a.Name != "Front office" || a.Kind != KindConnector || !a.Connected || a.Transport != "fast path" ||
		a.Version != "v1.2.3" || a.RxBytes == 0 || a.TxBytes == 0 || a.Workspace != "team-a" {
		t.Fatalf("connector: %+v", a)
	}
	if b.Name != addrB.String() || b.Kind != KindPerson || b.Connected || b.Transport != "" || b.LastSeen != nil {
		t.Fatalf("person: %+v", b)
	}

	clock.set(a.LastSeen.Add(ConnectedWindow + time.Second))
	st, _ = s.StatusFor("team-a")
	if st[0].Connected {
		t.Fatal("still connected after the window")
	}
	for _, d := range st {
		if d.Workspace != "team-a" {
			t.Fatalf("team-a's status shows %+v", d)
		}
	}
	if other, _ := s.StatusFor("team-b"); len(other) != 1 || other[0].Name != "Other team" {
		t.Fatalf("team-b: %+v", other)
	}

	js, _ := json.Marshal(st[0])
	for _, field := range []string{`"name"`, `"address"`, `"kind":"connector"`, `"connected":false`, `"transport":"fast path"`, `"last_seen"`, `"rx_bytes"`, `"tx_bytes"`, `"version"`} {
		if !bytes.Contains(js, []byte(field)) {
			t.Fatalf("JSON lacks %s: %s", field, js)
		}
	}
	if bytes.Contains(js, []byte(ka.Public().String())) {
		t.Fatal("status carries the key")
	}
}
