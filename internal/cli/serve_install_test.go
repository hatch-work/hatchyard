package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// GET /api/install says the release serve was built as (Version, which
// release builds set with -ldflags -X .../internal/cli.Version=<tag>) and
// the cookie zone in force from HATCHYARD_COOKIE_ZONE; a zone that does
// not fit the domain is left out rather than stop the gateway.
func TestServeReportsVersionAndCookieZone(t *testing.T) {
	saved := Version
	t.Cleanup(func() { Version = saved })
	Version = "v0.3.12"
	for _, c := range []struct{ zone, want string }{
		{"example.com", "example.com"},
		{"", ""},
		{"example.org", ""},
	} {
		dir := t.TempDir()
		keyFile := filepath.Join(dir, "master-key")
		os.WriteFile(keyFile, bytes.Repeat([]byte{8}, 32), 0o600)
		t.Setenv("HATCHYARD_BOOTSTRAP_KEY_SHA256", sha256Hex("hy_x"))
		t.Setenv("HATCHYARD_COOKIE_ZONE", c.zone)
		addr := freePort(t)
		ctx, cancel := context.WithCancel(context.Background())
		var stdout, stderr bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- runServeContext(ctx, []string{"--master-key-file", keyFile, "--db", filepath.Join(dir, "g.db"), "--policy", filepath.Join(dir, "absent.yaml"), "--domain", "acme.example.com", "--listen", addr}, IO{Stdout: &stdout, Stderr: &stderr})
		}()
		waitForHealth(t, "http://"+addr)
		req, _ := http.NewRequest("GET", "http://"+addr+"/api/install", nil)
		req.Header.Set("Authorization", "Bearer hy_x")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		var info gateway.InstallInfo
		json.NewDecoder(resp.Body).Decode(&info)
		resp.Body.Close()
		cancel()
		if code := <-done; code != 0 {
			t.Fatalf("exit=%d stderr=%q", code, stderr.String())
		}
		if resp.StatusCode != 200 || info.Version != "v0.3.12" || info.CookieZone != c.want {
			t.Fatalf("zone %q: %d %+v", c.zone, resp.StatusCode, info)
		}
	}
}
