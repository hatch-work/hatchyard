package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a bytes.Buffer safe to read while the console writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func consoleEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HATCHYARD_CONSOLE_DB", filepath.Join(dir, "console.db"))
	t.Setenv("HATCHYARD_CONSOLE_MASTER_KEY_FILE", filepath.Join(dir, "console-master.key"))
	t.Setenv("HATCHYARD_CONSOLE_PUBLIC_URL", "https://console.example.test")
	t.Setenv("HATCHYARD_CONSOLE_ADMIN_EMAIL", "admin@example.test")
	t.Setenv("HATCHYARD_CONSOLE_LISTEN", "")
	t.Setenv("HATCHYARD_CONSOLE_TRUST_PROXY", "")
	t.Setenv("HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS", "")
	t.Setenv("PORT", "")
	return dir
}

func TestConsoleRefusesAPublicURLThatIsNotHTTPS(t *testing.T) {
	dir := consoleEnv(t)
	t.Setenv("HATCHYARD_CONSOLE_PUBLIC_URL", "http://console.example.test")
	var stdout, stderr bytes.Buffer
	code := Run([]string{"console"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "https") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "console.db")); !os.IsNotExist(err) {
		t.Fatal("the database was created although the public URL was refused")
	}
	t.Setenv("HATCHYARD_CONSOLE_PUBLIC_URL", "")
	stderr.Reset()
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "HATCHYARD_CONSOLE_PUBLIC_URL") {
		t.Fatalf("missing URL: exit=%d stderr=%q", code, stderr.String())
	}
}

func TestConsoleServesWithPortWinningAndPrintsTheSetupTokenOnce(t *testing.T) {
	dir := consoleEnv(t)
	addr := freePort(t)
	_, port, _ := strings.Cut(addr, ":")
	t.Setenv("HATCHYARD_CONSOLE_LISTEN", "127.0.0.1:1")
	t.Setenv("PORT", port)
	stderr := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runConsoleContext(ctx, nil, IO{Stdout: io.Discard, Stderr: stderr}) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the console did not stop")
		}
	}()
	var resp *http.Response
	var err error
	for i := 0; i < 100; i++ {
		resp, err = http.Get("http://127.0.0.1:" + port + "/healthz")
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("healthz: %v (stderr %q)", err, stderr.String())
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.TrimSpace(string(body)) != "ok" {
		t.Fatalf("healthz body %q", body)
	}
	out := stderr.String()
	if strings.Count(out, "Console setup token (shown once): ") != 1 || !strings.Contains(out, "https://console.example.test/setup") {
		t.Fatalf("stderr = %q", out)
	}
	if fi, err := os.Stat(filepath.Join(dir, "console-master.key")); err != nil || fi.Size() != 32 {
		t.Fatalf("master key file: %v", err)
	}
}

func TestConsoleProxyHops(t *testing.T) {
	consoleEnv(t)
	t.Setenv("HATCHYARD_CONSOLE_TRUST_PROXY_HOPS", "")
	if n, err := consoleProxyHops(); n != 0 || err != nil {
		t.Fatalf("untrusted: %d %v", n, err)
	}
	t.Setenv("HATCHYARD_CONSOLE_TRUST_PROXY", "1")
	if n, err := consoleProxyHops(); n != 1 || err != nil {
		t.Fatalf("default: %d %v", n, err)
	}
	t.Setenv("HATCHYARD_CONSOLE_TRUST_PROXY_HOPS", "2")
	if n, err := consoleProxyHops(); n != 2 || err != nil {
		t.Fatalf("two: %d %v", n, err)
	}
	for _, bad := range []string{"0", "-1", "x", "11"} {
		t.Setenv("HATCHYARD_CONSOLE_TRUST_PROXY_HOPS", bad)
		if _, err := consoleProxyHops(); err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_TRUST_PROXY_HOPS") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "TRUST_PROXY_HOPS") {
		t.Fatalf("bad hops at start: exit=%d stderr=%q", code, stderr.String())
	}
}

func TestConsoleAllowPrivateGateways(t *testing.T) {
	consoleEnv(t)
	for v, want := range map[string]bool{"": false, "0": false, "1": true} {
		t.Setenv("HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS", v)
		if got, err := consoleAllowPrivateGateways(); got != want || err != nil {
			t.Fatalf("%q: %v %v", v, got, err)
		}
	}
	for _, bad := range []string{"yes", "true", "2"} {
		t.Setenv("HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS", bad)
		if _, err := consoleAllowPrivateGateways(); err == nil || !strings.Contains(err.Error(), "HATCHYARD_CONSOLE_ALLOW_PRIVATE_GATEWAYS") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"console"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "ALLOW_PRIVATE_GATEWAYS") {
		t.Fatalf("bad value at start: exit=%d stderr=%q", code, stderr.String())
	}
}
