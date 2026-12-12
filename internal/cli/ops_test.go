package cli

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// opsConsoleFake stands in for the console's ops API: the device sign-in
// is allowed on the second poll, and a certificate is issued for the
// server "acme".
type opsConsoleFake struct {
	mu     sync.Mutex
	polls  int
	keys   []string
	tokens []string
	srv    *httptest.Server
}

func newOpsFake(t *testing.T) *opsConsoleFake {
	f := &opsConsoleFake{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/ops/device", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"device_code": "dev", "user_code": "ABCD-EFGH", "verify_url": f.srv.URL + "/ops/device", "interval": 1, "expires_in": 600})
	})
	mux.HandleFunc("POST /api/ops/device/token", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.polls++
		if f.polls < 2 {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "authorization_pending"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"token": "hyops_test", "expires_at": time.Now().Add(12 * time.Hour)})
	})
	mux.HandleFunc("POST /api/ops/ssh-cert", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Server, PublicKey string }
		json.NewDecoder(r.Body).Decode(&struct {
			Server    *string `json:"server"`
			PublicKey *string `json:"public_key"`
		}{&req.Server, &req.PublicKey})
		f.mu.Lock()
		f.keys = append(f.keys, req.PublicKey)
		f.tokens = append(f.tokens, r.Header.Get("Authorization"))
		f.mu.Unlock()
		if req.Server != "acme" {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"error": "no server is named that"})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"certificate": "ssh-ed25519-cert-v01@openssh.com AAAA", "address": "192.0.2.10", "host_alias": "hatchyard-" + strings.Repeat("ab", 16), "name": "Acme box", "user": "root"})
	})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.srv = httptest.NewUnstartedServer(mux)
	f.srv.Listener.Close()
	f.srv.Listener = l
	f.srv.Start()
	t.Cleanup(f.srv.Close)
	return f
}

func withOpsDeps(t *testing.T) (cfgDir string, sshArgs *[]string) {
	saved := opsDeps
	t.Cleanup(func() { opsDeps = saved })
	cfgDir = t.TempDir()
	opsDeps.configDir = func() (string, error) { return cfgDir, nil }
	opsDeps.sleep = func(time.Duration) {}
	opsDeps.allowHTTP = true
	t.Setenv("HATCHYARD_CONSOLE_URL", "")
	var args []string
	opsDeps.runSSH = func(a []string) int {
		args = a
		// The key and certificate exist while ssh runs.
		for i, v := range a {
			if v == "-i" {
				if _, err := os.Stat(a[i+1]); err != nil {
					t.Errorf("no key while ssh runs: %v", err)
				}
			}
		}
		return 0
	}
	return cfgDir, &args
}

// ops ssh signs in with the device code, saves the token 0600, sends a
// fresh key, and runs ssh with the certificate, the console's address and
// a host alias; it never prints the address, and the key is gone after.
func TestOpsSSH(t *testing.T) {
	f := newOpsFake(t)
	cfgDir, args := withOpsDeps(t)
	var out, errOut bytes.Buffer
	if code := runOps([]string{"ssh", "--console", f.srv.URL, "acme"}, IO{Stdout: &out, Stderr: &errOut}); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "ABCD-EFGH") || !strings.Contains(out.String(), "root shell on Acme box") || strings.Contains(out.String()+errOut.String(), "192.0.2.10") {
		t.Fatalf("said %q %q", out.String(), errOut.String())
	}
	joined := strings.Join(*args, " ")
	for _, want := range []string{"HostKeyAlias=hatchyard-" + strings.Repeat("ab", 16), "IdentitiesOnly=yes", "LogLevel=QUIET", "StrictHostKeyChecking=accept-new", "-l root", "-- 192.0.2.10"} {
		if !strings.Contains(joined, want) {
			t.Errorf("ssh args lack %q: %s", want, joined)
		}
	}
	if pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(f.keys[0])); err != nil || pk.Type() != ssh.KeyAlgoED25519 {
		t.Fatalf("sent key %q: %v", f.keys[0], err)
	}
	if f.tokens[0] != "Bearer hyops_test" {
		t.Fatalf("token sent %q", f.tokens[0])
	}
	for i, v := range *args {
		if v == "-i" {
			if _, err := os.Stat((*args)[i+1]); !os.IsNotExist(err) {
				t.Fatal("the key was left on disk")
			}
		}
	}
	p := filepath.Join(cfgDir, "hatchyard", "ops.json")
	b, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(b), "hyops_test") {
		t.Fatalf("saved %q %v", b, err)
	}
	// A second shell uses the saved sign-in, with a new key.
	polls := f.polls
	out.Reset()
	if code := runOps([]string{"ssh", "acme"}, IO{Stdout: &out, Stderr: &errOut}); code != 0 || f.polls != polls || f.keys[1] == f.keys[0] {
		t.Fatalf("second shell: exit %d polls %d", code, f.polls)
	}
	// A connection ssh could not make is explained without the address.
	opsDeps.runSSH = func([]string) int { return 255 }
	errOut.Reset()
	if code := runOps([]string{"ssh", "acme"}, IO{Stdout: &out, Stderr: &errOut}); code != 255 || !strings.Contains(errOut.String(), "could not be opened") || strings.Contains(errOut.String(), "192.0.2.10") {
		t.Fatalf("failed connection: %d %s", code, errOut.String())
	}
	opsDeps.runSSH = func(a []string) int { *args = a; return 0 }
	// An unknown server says the console's words and runs no ssh.
	*args = nil
	if code := runOps([]string{"ssh", "nope"}, IO{Stdout: &out, Stderr: &errOut}); code == 0 || *args != nil || !strings.Contains(errOut.String(), "no server is named that") {
		t.Fatalf("unknown server: %s", errOut.String())
	}
}

// The console must be https (plain http only on 127.0.0.1 in tests) with
// nothing after its name.
func TestOpsConsoleAddress(t *testing.T) {
	withOpsDeps(t)
	opsDeps.allowHTTP = false
	for _, bad := range []string{"http://console.example.com", "https://console.example.com/x", "https://u@console.example.com", "console.example.com"} {
		if _, err := opsConsole(bad, opsConfig{}); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
	if got, err := opsConsole("https://console.example.com/", opsConfig{}); err != nil || got != "https://console.example.com" {
		t.Fatalf("%q %v", got, err)
	}
}
