package cli

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/connector"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

func envMap(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConnectorConfigFromEnv(t *testing.T) {
	sk, _ := tunnel.GenerateKey()
	keyFile := filepath.Join(t.TempDir(), "connector.key")
	env := map[string]string{
		"HATCHYARD_SERVER_KEY":  sk.Public().String(),
		"HATCHYARD_ENDPOINT":    "connect.team.example.com",
		"HATCHYARD_KEY_FILE":    keyFile,
		"HATCHYARD_ADDR":        "100.96.1.2",
		"HATCHYARD_ALLOW_NAMES": "app.example.com, wiki.example.com ,",
		"HATCHYARD_TRANSPORT":   "tcp",
		"HATCHYARD_ALLOW":       "192.0.2.5:1433, erp.example.com:8080",
		"HATCHYARD_DATA":        t.TempDir(),
	}
	if _, err := connectorConfig(context.Background(), envMap(env), false, nil); err == nil || !strings.Contains(err.Error(), keyFile) {
		t.Fatalf("missing key file without create: %v", err)
	}
	cfg, err := connectorConfig(context.Background(), envMap(env), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerKey != sk.Public() || cfg.Endpoint != "connect.team.example.com" || cfg.Addr.String() != "100.96.1.2" ||
		cfg.Mode != connector.ModeTCP || strings.Join(cfg.AllowNames, "|") != "app.example.com|wiki.example.com" ||
		strings.Join(cfg.Allow, "|") != "192.0.2.5:1433|erp.example.com:8080" {
		t.Fatalf("cfg %+v", cfg)
	}
	again, err := connectorConfig(context.Background(), envMap(env), false, nil)
	if err != nil || again.PrivateKey != cfg.PrivateKey {
		t.Fatalf("key not kept: %v", err)
	}

	for _, k := range []string{"HATCHYARD_SERVER_KEY", "HATCHYARD_KEY_FILE", "HATCHYARD_ADDR"} {
		bad := map[string]string{}
		for kk, v := range env {
			bad[kk] = v
		}
		delete(bad, k)
		if _, err := connectorConfig(context.Background(), envMap(bad), true, nil); err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("without %s: %v", k, err)
		}
	}
	env["HATCHYARD_TRANSPORT"] = "carrier-pigeon"
	if _, err := connectorConfig(context.Background(), envMap(env), true, nil); err == nil {
		t.Error("bad transport accepted")
	}
}

func TestPeerFlags(t *testing.T) {
	k, _ := tunnel.GenerateKey()
	p := peerFlags{}
	if err := p.Set(k.Public().String() + "=100.96.1.2"); err != nil {
		t.Fatal(err)
	}
	if p[k.Public()].String() != "100.96.1.2" {
		t.Fatalf("got %v", p)
	}
	for _, bad := range []string{"nokey", k.Public().String() + "=10.0.0.1", "short=100.96.1.2"} {
		if err := p.Set(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestTunnelCommandStartsAndStops(t *testing.T) {
	old := tunnelSignalContext
	t.Cleanup(func() { tunnelSignalContext = old })
	tunnelSignalContext = func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, cancel
	}
	k, _ := tunnel.GenerateKey()
	keyFile := filepath.Join(t.TempDir(), "tunnel.key")
	var out, errb bytes.Buffer
	code := Run([]string{"tunnel", "--key-file", keyFile, "--create-key", "--udp", "127.0.0.1:0", "--listen", "127.0.0.1:0",
		"--upstream", "127.0.0.1:1", "--dns-upstream", "127.0.0.1:1", "--peer", k.Public().String() + "=100.96.1.2"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(errb.String(), "tunnel started") {
		t.Fatalf("no start line: %s", errb.String())
	}
	if strings.Contains(errb.String(), "private_key") {
		t.Fatal("the private key reached the log")
	}
	errb.Reset()
	if code := Run([]string{"tunnel", "--key-file", keyFile, "--trusted-proxy", "nonsense", "--udp", "127.0.0.1:0",
		"--listen", "127.0.0.1:0", "--upstream", "127.0.0.1:1", "--dns-upstream", "127.0.0.1:1"}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "trusted-proxy") {
		t.Fatalf("bad trusted proxy: exit %d, %s", code, errb.String())
	}
	errb.Reset()
	if code := Run([]string{"tunnel", "--udp", "127.0.0.1:0"}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "key") {
		t.Fatalf("no key file: exit %d, %s", code, errb.String())
	}
}

func TestTrustWarning(t *testing.T) {
	pod := []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}
	all := &net.TCPAddr{IP: net.IPv4zero, Port: 8080}
	loop := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
	if w := trustWarning(nil, all); !strings.Contains(w, "NetworkPolicy") || !strings.Contains(w, "--trusted-proxy") {
		t.Fatalf("no warning for an open listener with nothing trusted: %q", w)
	}
	if w := trustWarning(nil, loop); w != "" {
		t.Fatalf("warning on loopback: %q", w)
	}
	if w := trustWarning(pod, all); w != "" {
		t.Fatalf("warning with a trusted proxy: %q", w)
	}
}

func TestConnectorCommandNeedsSettings(t *testing.T) {
	t.Setenv("HATCHYARD_SERVER_KEY", "")
	var out, errb bytes.Buffer
	if code := Run([]string{"connector"}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "HATCHYARD_SERVER_KEY") {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
}
