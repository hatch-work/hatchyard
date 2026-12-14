package tunnel

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{PrivateKey: k, UDPAddr: "127.0.0.1:0", Upstream: "127.0.0.1:1", DNSUpstream: "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestConnectedWindow(t *testing.T) {
	hs := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	p := Peer{LastHandshake: hs}
	if !p.Connected(hs.Add(ConnectedWindow - time.Second)) {
		t.Fatal("not connected inside the window")
	}
	if p.Connected(hs.Add(ConnectedWindow)) {
		t.Fatal("still connected at the end of the window")
	}
	if (Peer{}).Connected(hs) {
		t.Fatal("a device that never connected counts as connected")
	}
	if ConnectedWindow != 3*time.Minute {
		t.Fatalf("ConnectedWindow = %s", ConnectedWindow)
	}
}

func TestSetPeerRulesAndSnapshot(t *testing.T) {
	s := newTestServer(t)
	a, _ := GenerateKey()
	b, _ := GenerateKey()
	addr := netip.MustParseAddr("100.96.1.2")
	if err := s.SetPeer(a.Public(), addr); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPeer(b.Public(), addr); err == nil {
		t.Fatal("two devices got one address")
	}
	if err := s.SetPeer(b.Public(), ServerAddr); err == nil {
		t.Fatal("a device got the server's address")
	}
	if err := s.SetPeer(b.Public(), netip.MustParseAddr("100.96.2.7")); err != nil {
		t.Fatal(err)
	}
	// Moving a device keeps exactly one /32.
	if err := s.SetPeer(a.Public(), netip.MustParseAddr("100.96.1.3")); err != nil {
		t.Fatal(err)
	}
	peers, err := s.Peers()
	if err != nil || len(peers) != 2 {
		t.Fatalf("peers %v %v", peers, err)
	}
	if peers[0].PublicKey != a.Public() || peers[0].Addr.String() != "100.96.1.3" || peers[0].Transport != "" || !peers[0].LastHandshake.IsZero() {
		t.Fatalf("first peer %+v", peers[0])
	}
	raw, _ := s.dev.IpcGet()
	if n := countLines(raw, "allowed_ip="); n != 2 {
		t.Fatalf("%d allowed IPs, want 2:\n%s", n, raw)
	}
	if err := s.RemovePeer(b.Public()); err != nil {
		t.Fatal(err)
	}
	if err := s.RemovePeer(b.Public()); err != nil {
		t.Fatal("removing twice failed")
	}
	if peers, _ := s.Peers(); len(peers) != 1 {
		t.Fatalf("after removal %v", peers)
	}
}

func countLines(raw, prefix string) int {
	n := 0
	for i := 0; i+len(prefix) <= len(raw); i++ {
		if raw[i:i+len(prefix)] == prefix && (i == 0 || raw[i-1] == '\n') {
			n++
		}
	}
	return n
}

func TestParsePeersReadsTransportAndHandshake(t *testing.T) {
	a, _ := GenerateKey()
	b, _ := GenerateKey()
	raw := "private_key=00\nlisten_port=1\n" +
		"public_key=" + a.Public().Hex() + "\nendpoint=192.0.2.4:5000\nlast_handshake_time_sec=1800000000\nlast_handshake_time_nsec=5\ntx_bytes=7\nrx_bytes=9\nallowed_ip=100.96.1.2/32\n" +
		"public_key=" + b.Public().Hex() + "\nendpoint=websocket/7\nlast_handshake_time_sec=0\nlast_handshake_time_nsec=0\nallowed_ip=100.96.1.3/32\n"
	got := ParsePeers(raw)
	if len(got) != 2 {
		t.Fatalf("got %v", got)
	}
	if got[0].Transport != TransportUDP || got[0].LastHandshake != time.Unix(1800000000, 5) || got[0].Addr.String() != "100.96.1.2" ||
		got[0].TxBytes != 7 || got[0].RxBytes != 9 {
		t.Fatalf("first %+v", got[0])
	}
	if got[1].Transport != TransportWebSocket || !got[1].LastHandshake.IsZero() {
		t.Fatalf("second %+v", got[1])
	}
}

func TestRedirectToHTTPS(t *testing.T) {
	cases := map[string]string{
		"app.example.com":    "https://app.example.com/a/b?c=d",
		"app.example.com:80": "https://app.example.com/a/b?c=d",
	}
	for host, want := range cases {
		r := httptest.NewRequest("GET", "http://x/a/b?c=d", nil)
		r.Host = host
		w := httptest.NewRecorder()
		redirectToHTTPS(w, r)
		if w.Code != http.StatusPermanentRedirect || w.Header().Get("Location") != want {
			t.Errorf("%s: %d %q", host, w.Code, w.Header().Get("Location"))
		}
	}
	r := httptest.NewRequest("GET", "http://x/", nil)
	r.Host = ""
	w := httptest.NewRecorder()
	redirectToHTTPS(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty host: %d", w.Code)
	}
}

func TestWebSocketHandlerRefusesBrowsersAndPlainRequests(t *testing.T) {
	s := newTestServer(t)
	ts := httptest.NewServer(s.WebSocketHandler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + WebSocketPath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("plain GET: %d", resp.StatusCode)
	}

	req, _ := http.NewRequest("GET", ts.URL+WebSocketPath, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Origin", "https://evil.example.com")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("upgrade with an Origin: %d", resp.StatusCode)
	}
}

func TestNewNeedsUpstreamAndKey(t *testing.T) {
	k, _ := GenerateKey()
	if _, err := New(Config{PrivateKey: k, UDPAddr: "127.0.0.1:0"}); err == nil {
		t.Fatal("no upstream accepted")
	}
	if _, err := New(Config{UDPAddr: "127.0.0.1:0", Upstream: "127.0.0.1:1"}); err == nil {
		t.Fatal("no key accepted")
	}
}
