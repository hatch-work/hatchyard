package gateway

import (
	"net/http"
	"testing"

	"github.com/hatch-work/hatchyard/internal/registryauth"
)

// The gateway makes the seed on first use and keeps it.
func TestRegistrySeedMadeOnce(t *testing.T) {
	h := newAPIHarness(t)
	_, first, _ := h.do(t, h.operator, "GET", "/api/registry/cert", nil)
	_, again, _ := h.do(t, h.operator, "GET", "/api/registry/cert", nil)
	if first["cert"] == nil || first["cert"] != again["cert"] {
		t.Error("the certificate changed between two reads")
	}
}

// The realm answers at most realmPerMinute requests a minute from one
// address.
func TestRegistryRealmRateLimit(t *testing.T) {
	h := newAPIHarness(t)
	got429 := false
	for i := 0; i < realmPerMinute+5; i++ {
		resp, err := http.Get(h.srv.URL + registryauth.TokenPath + "?service=" + registryauth.Service)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			got429 = true
			if i < realmPerMinute {
				t.Fatalf("limited after %d requests", i)
			}
			break
		}
	}
	if !got429 {
		t.Error("the realm was not rate-limited")
	}
}
