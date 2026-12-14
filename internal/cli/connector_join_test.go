package cli

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hatch-work/hatchyard/internal/connector"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// joinGateway is the gateway's /join over TLS on 127.0.0.1, reached as
// example.com (the test certificate's name), with normal certificate
// checks against the test CA.
type joinGateway struct {
	srv    *httptest.Server
	calls  atomic.Int32
	status int
	answer map[string]any
	got    connector.JoinRequest
}

func newJoinGateway(t *testing.T) *joinGateway {
	t.Helper()
	sk, _ := tunnel.GenerateKey()
	g := &joinGateway{status: 200, answer: map[string]any{
		"server_public_key": sk.Public().String(), "address": "100.96.5.3",
		"endpoint": "connect.team.example.com", "names": ".team.example.com",
	}}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/join" || r.Host != "example.com" {
			http.Error(w, "wrong request", 400)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&g.got)
		w.WriteHeader(g.status)
		_ = json.NewEncoder(w).Encode(g.answer)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

// client dials the test server whatever name is asked for; the TLS check
// is the usual one, against the test certificate.
func (g *joinGateway) client() *http.Client {
	c := g.srv.Client()
	tr := c.Transport.(*http.Transport).Clone()
	addr := g.srv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	c.Transport = tr
	return c
}

func joinEnv(dir string) map[string]string {
	return map[string]string{
		"HATCHYARD_DATA":     dir,
		"HATCHYARD_JOIN":     "code-123",
		"HATCHYARD_ENDPOINT": "example.com",
		"HATCHYARD_LAN_ADDR": "192.168.1.20",
	}
}

func TestConnectorJoinsOnceAndKeepsIt(t *testing.T) {
	g := newJoinGateway(t)
	dir := t.TempDir()
	env := joinEnv(dir)
	env["HATCHYARD_ALLOW_NAMES"] = "extra.example.org"
	cfg, err := connectorConfig(context.Background(), envMap(env), false, g.client())
	if err != nil {
		t.Fatal(err)
	}
	if g.calls.Load() != 1 || g.got.Code != "code-123" || g.got.LANAddress != "192.168.1.20" || g.got.PublicKey != cfg.PrivateKey.Public().String() {
		t.Fatalf("join sent %+v (%d calls)", g.got, g.calls.Load())
	}
	if cfg.Addr.String() != "100.96.5.3" || cfg.Endpoint != "connect.team.example.com" ||
		strings.Join(cfg.AllowSuffixes, ",") != ".team.example.com" || strings.Join(cfg.AllowNames, ",") != "extra.example.org" {
		t.Fatalf("cfg %+v", cfg)
	}
	if _, err := os.Stat(filepath.Join(dir, connector.KeyFileName)); err != nil {
		t.Fatal("no key kept")
	}
	raw, err := os.ReadFile(filepath.Join(dir, connector.StateFileName))
	if err != nil || !strings.Contains(string(raw), `"names": ".team.example.com"`) || strings.Contains(string(raw), "code-123") {
		t.Fatalf("state %s %v", raw, err)
	}
	// The second start uses the saved join: no call, the code ignored,
	// manual variables ignored.
	env["HATCHYARD_JOIN"] = "another-code"
	env["HATCHYARD_ADDR"] = "100.96.9.9"
	again, err := connectorConfig(context.Background(), envMap(env), false, g.client())
	if err != nil || g.calls.Load() != 1 || again.Addr != cfg.Addr || again.PrivateKey != cfg.PrivateKey {
		t.Fatalf("second start: %v (%d calls) %+v", err, g.calls.Load(), again.Addr)
	}
}

func TestConnectorJoinRefusals(t *testing.T) {
	short := map[string]any{"server_public_key": "c2hvcnQ=", "address": "100.96.5.3", "endpoint": "connect.team.example.com", "names": ".team.example.com"}
	sk, _ := tunnel.GenerateKey()
	noNames := map[string]any{"server_public_key": sk.Public().String(), "address": "100.96.5.3", "endpoint": "connect.team.example.com"}
	cases := []struct {
		name   string
		status int
		answer map[string]any
		want   string
	}{
		{"used or expired", 410, map[string]any{"error": "x"}, connector.JoinGoneWords},
		{"unknown", 403, map[string]any{"error": "x"}, connector.JoinInvalidWords},
		{"key in use", 409, map[string]any{"error": "this connector's key is already used"}, "already used"},
		{"short server key", 200, short, "no usable server key"},
		{"no names", 200, noNames, "no usable app names"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newJoinGateway(t)
			g.status, g.answer = c.status, c.answer
			dir := t.TempDir()
			_, err := connectorConfig(context.Background(), envMap(joinEnv(dir)), false, g.client())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if _, serr := os.Stat(filepath.Join(dir, connector.StateFileName)); serr == nil {
				t.Fatal("a refused join was saved")
			}
		})
	}
}

// The usual certificate checks: a server the client doesn't trust is
// refused.
func TestConnectorJoinChecksTheCertificate(t *testing.T) {
	g := newJoinGateway(t)
	c := g.client()
	c.Transport.(*http.Transport).TLSClientConfig.RootCAs = nil
	if _, err := connectorConfig(context.Background(), envMap(joinEnv(t.TempDir())), false, c); err == nil {
		t.Fatal("joined a server with an untrusted certificate")
	}
}

func TestConnectorWithoutJoinOrState(t *testing.T) {
	dir := t.TempDir()
	_, err := connectorConfig(context.Background(), envMap(map[string]string{"HATCHYARD_DATA": dir}), false, nil)
	if err == nil || !strings.Contains(err.Error(), "make a new connector in Hatchyard") || !strings.Contains(err.Error(), "remove the old connector") {
		t.Fatalf("%v", err)
	}
}

// A data folder that can't be written stops the connector before its code
// is sent.
func TestConnectorJoinNeedsAWritableDataFolder(t *testing.T) {
	g := newJoinGateway(t)
	// A file where the folder should be.
	notDir := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := connectorConfig(context.Background(), envMap(joinEnv(notDir)), false, g.client()); err == nil {
		t.Fatal("joined without a data folder")
	}
	if g.calls.Load() != 0 {
		t.Fatal("the code was sent")
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("folder permissions don't stop this user here")
	}
	ro := t.TempDir()
	if err := os.Chmod(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o700) })
	_, err := connectorConfig(context.Background(), envMap(joinEnv(ro)), false, g.client())
	if err == nil || !strings.Contains(err.Error(), "didn't use its join code") || g.calls.Load() != 0 {
		t.Fatalf("%v (%d calls)", err, g.calls.Load())
	}
}
