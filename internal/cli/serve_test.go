package cli

import (
	"bytes"
	"context"
	"encoding/hex"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

func TestServeRefusesABadMasterKeyBeforeTouchingTheDatabase(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master-key")
	os.WriteFile(keyFile, []byte("too short"), 0o600)
	db := filepath.Join(dir, "gateway.db")
	var stdout, stderr bytes.Buffer
	code := Run([]string{"serve", "--master-key-file", keyFile, "--db", db, "--listen", "127.0.0.1:0"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "must hold 32 bytes (64 hex characters)") {
		t.Fatalf("stderr = %q", stderr.String())
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatal("the database was created although the key was bad")
	}
}

func TestServeNeedsAMasterKeyPath(t *testing.T) {
	t.Setenv("HATCHYARD_MASTER_KEY_FILE", "")
	var stdout, stderr bytes.Buffer
	code := Run([]string{"serve", "--db", filepath.Join(t.TempDir(), "g.db")}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "--master-key-file") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
}

// Test ports come from below the kernel's ephemeral range (Linux uses
// 32768-60999), so an outgoing connection's source port cannot take the
// port between freePort closing it and serve listening on it.
const (
	testPortLow  = 20000
	testPortHigh = 32000
)

func freePort(t *testing.T) string {
	t.Helper()
	for range 200 {
		addr := "127.0.0.1:" + strconv.Itoa(testPortLow+rand.IntN(testPortHigh-testPortLow))
		l, err := net.Listen("tcp", addr)
		if err != nil {
			continue
		}
		l.Close()
		return addr
	}
	t.Fatal("no free test port")
	return ""
}

func TestServeBootstrapsTheOperatorKeyFromTheHash(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master-key")
	os.WriteFile(keyFile, []byte(hex.EncodeToString(bytes.Repeat([]byte{5}, 32))), 0o600)
	plain := "hy_bootstrap-test-key"
	t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", sha256Hex(plain))
	addr := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runServeContext(ctx, []string{"--master-key-file", keyFile, "--db", filepath.Join(dir, "g.db"), "--listen", addr}, IO{Stdout: &stdout, Stderr: &stderr})
	}()
	waitForHealth(t, "http://"+addr)
	req, _ := http.NewRequest("GET", "http://"+addr+"/api/keys", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("operator key from the hash was not accepted: %d", resp.StatusCode)
	}
	http.DefaultClient.CloseIdleConnections()
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve exit = %d stderr=%s", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop")
	}
	if strings.Contains(stdout.String(), "hy_") {
		t.Fatalf("a key was printed although one was bootstrapped: %s", stdout.String())
	}
}

func TestServePrintsAFreshOperatorKeyOnceWhenNothingIsBootstrapped(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master-key")
	os.WriteFile(keyFile, bytes.Repeat([]byte{6}, 32), 0o600)
	t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", "")
	addr := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runServeContext(ctx, []string{"--master-key-file", keyFile, "--db", filepath.Join(dir, "g.db"), "--listen", addr, "--dev-print-key"}, IO{Stdout: &stdout, Stderr: &stderr})
	}()
	waitForHealth(t, "http://"+addr)
	cancel()
	<-done
	out := stdout.String()
	if !strings.Contains(out, "Your operator key (shown once, store it safely): hy_") {
		t.Fatalf("stdout = %q", out)
	}
	// Second start on the same database: no new key, nothing printed.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	stdout.Reset()
	addr2 := freePort(t)
	go func() {
		done <- runServeContext(ctx2, []string{"--master-key-file", keyFile, "--db", filepath.Join(dir, "g.db"), "--listen", addr2, "--dev-print-key"}, IO{Stdout: &stdout, Stderr: &stderr})
	}()
	waitForHealth(t, "http://"+addr2)
	cancel2()
	<-done
	if strings.Contains(stdout.String(), "hy_") {
		t.Fatalf("second start printed a key: %s", stdout.String())
	}
}

func waitForHealth(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the gateway never answered /healthz")
}

func TestServeReadsThePolicyFileAndRefusesABadOne(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master-key")
	os.WriteFile(keyFile, bytes.Repeat([]byte{8}, 32), 0o600)
	policy := filepath.Join(dir, "policy.yaml")
	os.WriteFile(policy, []byte("audit:\n  retain_days: 0\n"), 0o600)
	var stdout, stderr bytes.Buffer
	code := Run([]string{"serve", "--master-key-file", keyFile, "--db", filepath.Join(dir, "g.db"), "--policy", policy, "--listen", "127.0.0.1:0"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "retain_days") {
		t.Fatalf("bad policy: exit=%d stderr=%q", code, stderr.String())
	}
	// A policy that is absent is fine: defaults apply.
	t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", sha256Hex("hy_x"))
	addr := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- runServeContext(ctx, []string{"--master-key-file", keyFile, "--db", filepath.Join(dir, "g2.db"), "--policy", filepath.Join(dir, "absent.yaml"), "--listen", addr}, IO{Stdout: &stdout, Stderr: &stderr})
	}()
	waitForHealth(t, "http://"+addr)
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("absent policy: exit=%d stderr=%q", code, stderr.String())
	}
}

func TestServeRegistersTheKubeBundleWhenGivenAServiceAccount(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master-key")
	os.WriteFile(keyFile, bytes.Repeat([]byte{4}, 32), 0o600)
	saToken := filepath.Join(dir, "sa-token")
	os.WriteFile(saToken, []byte("t"), 0o600)
	plain := "hy_kube-test"
	t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", sha256Hex(plain))
	addr := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runServeContext(ctx, []string{"--master-key-file", keyFile, "--db", filepath.Join(dir, "g.db"), "--listen", addr,
			"--kube-api", "https://127.0.0.1:1", "--kube-token-file", saToken}, IO{Stdout: &stdout, Stderr: &stderr})
	}()
	waitForHealth(t, "http://"+addr)
	req, _ := http.NewRequest("GET", "http://"+addr+"/api/bundles", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body := make([]byte, 1<<16)
	n, _ := resp.Body.Read(body)
	resp.Body.Close()
	http.DefaultClient.CloseIdleConnections()
	cancel()
	<-done
	got := string(body[:n])
	if !strings.Contains(got, `"kube.pod_logs"`) || !strings.Contains(got, `"scans.latest"`) {
		t.Fatalf("bundles = %s", got)
	}
}

// Review finding 6: no key is ever printed unless asked for in development.
func TestServeRefusesToInventAnOperatorKeyUnlessAsked(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master-key")
	os.WriteFile(keyFile, bytes.Repeat([]byte{3}, 32), 0o600)
	t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", "")
	var stdout, stderr bytes.Buffer
	code := Run([]string{"serve", "--master-key-file", keyFile, "--db", filepath.Join(dir, "g.db"), "--listen", "127.0.0.1:0"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "HATCHYARD_BOOTSTRAP_KEY_SHA256") || !strings.Contains(stderr.String(), "--dev-print-key") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "hy_") {
		t.Fatal("a key was printed")
	}
	t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", "NOTHEX"+strings.Repeat("0", 58))
	code = Run([]string{"serve", "--master-key-file", keyFile, "--db", filepath.Join(dir, "g2.db"), "--listen", "127.0.0.1:0"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "64 lower-case hex") {
		t.Fatalf("bad hash: exit=%d stderr=%q", code, stderr.String())
	}
}

// Review finding 5: after the only operator key is revoked, a restart with the
// bootstrap hash makes a new one.
func TestServeRecoversAnOperatorKeyAfterRevocation(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master-key")
	os.WriteFile(keyFile, bytes.Repeat([]byte{2}, 32), 0o600)
	db := filepath.Join(dir, "g.db")
	first, second := "hy_first", "hy_second"
	t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", sha256Hex(first))
	start := func(hashOf string) (cancel func(), base string) {
		t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", sha256Hex(hashOf))
		addr := freePort(t)
		ctx, c := context.WithCancel(context.Background())
		done := make(chan int, 1)
		var stdout, stderr bytes.Buffer
		go func() {
			done <- runServeContext(ctx, []string{"--master-key-file", keyFile, "--db", db, "--listen", addr}, IO{Stdout: &stdout, Stderr: &stderr})
		}()
		waitForHealth(t, "http://"+addr)
		return func() { c(); <-done }, "http://" + addr
	}
	stop, base := start(first)
	req, _ := http.NewRequest("DELETE", base+"/api/keys/operator", nil)
	req.Header.Set("Authorization", "Bearer "+first)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke: %v %v", err, resp)
	}
	resp.Body.Close()
	http.DefaultClient.CloseIdleConnections()
	stop()
	stop2, base2 := start(second)
	defer stop2()
	req, _ = http.NewRequest("GET", base2+"/api/keys", nil)
	req.Header.Set("Authorization", "Bearer "+second)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("new operator key after revocation: %v %v", err, resp)
	}
	resp.Body.Close()
	http.DefaultClient.CloseIdleConnections()
}

// --dev-fake-bundle gives a fresh gateway two harmless tools to try with an AI.
func TestServeDevFakeBundle(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master-key")
	os.WriteFile(keyFile, bytes.Repeat([]byte{7}, 32), 0o600)
	plain := "hy_fake-test"
	t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", sha256Hex(plain))
	addr := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runServeContext(ctx, []string{"--master-key-file", keyFile, "--db", filepath.Join(dir, "g.db"), "--listen", addr, "--dev-fake-bundle"}, IO{Stdout: &stdout, Stderr: &stderr})
	}()
	waitForHealth(t, "http://"+addr)
	req, _ := http.NewRequest("GET", "http://"+addr+"/api/bundles", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body := make([]byte, 1<<16)
	n, _ := resp.Body.Read(body)
	resp.Body.Close()
	http.DefaultClient.CloseIdleConnections()
	cancel()
	<-done
	if !strings.Contains(string(body[:n]), `"fake.echo"`) {
		t.Fatalf("bundles = %s", body[:n])
	}
}

// The gateway logs through slog.Default, which serve sets up with obs.
func TestServeLogsThroughObs(t *testing.T) {
	keepSlogDefault(t)
	t.Setenv("HATCHYARD_LOG_FORMAT", "json")
	t.Setenv("HATCHYARD_MASTER_KEY_FILE", "")
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"serve", "--db", filepath.Join(t.TempDir(), "g.db")}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	slog.Default().Error("gateway probe")
	if r := obs.Recent(); len(r) == 0 || r[0].Message != "gateway probe" || r[0].Component != "gateway" {
		t.Fatalf("recent errors %+v", r)
	}
	if !strings.Contains(stderr.String(), `"component":"gateway"`) {
		t.Fatalf("stderr %q", stderr.String())
	}
}
