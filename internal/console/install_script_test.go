package console

import (
	"net/http"
	"testing"

	"github.com/hatch-work/hatchyard/deploy"
)

// GET /install.sh serves the installer built into the binary, signed out, as
// plain text, so `curl -fsSL https://<console>/install.sh | sh` works.
func TestInstallScriptServed(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	rec := e.browser("192.0.2.80").do("GET", "/install.sh", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /install.sh: %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type %q", ct)
	}
	if rec.Body.String() != deploy.InstallScript {
		t.Error("GET /install.sh is not deploy/install.sh byte for byte")
	}
	checkHeaders(t, "GET /install.sh", rec.Header(), false)
}
