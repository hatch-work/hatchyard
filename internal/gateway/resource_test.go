package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Without a trusted issuer there is no sign-in server: the metadata is 404
// and a 401 names only the realm. With one, both point at the console.
func TestProtectedResourceMetadata(t *testing.T) {
	h := newAPIHarness(t)
	get := func(path string) (int, map[string]any) {
		t.Helper()
		resp, err := http.Get(h.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}
	challenge := func() string {
		t.Helper()
		req, _ := http.NewRequest("POST", h.srv.URL+"/mcp", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer hy_nope")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("/mcp without a key: %d", resp.StatusCode)
		}
		return resp.Header.Get("WWW-Authenticate")
	}

	if code, _ := get("/.well-known/oauth-protected-resource"); code != http.StatusNotFound {
		t.Fatalf("no issuer: %d", code)
	}
	if c := challenge(); c != `Bearer realm="hatchyard"` {
		t.Fatalf("no issuer challenge %q", c)
	}

	trustTestIssuer(t, h)
	code, m := get("/.well-known/oauth-protected-resource")
	if code != http.StatusOK || m["resource"] != testAudience {
		t.Fatalf("metadata: %d %v", code, m)
	}
	as, _ := m["authorization_servers"].([]any)
	if len(as) != 1 || as[0] != testIssuer {
		t.Fatalf("authorization_servers %v", m["authorization_servers"])
	}
	if sc, _ := m["scopes_supported"].([]any); len(sc) != 1 || sc[0] != GatewayScope {
		t.Fatalf("scopes_supported %v", m["scopes_supported"])
	}
	code, m = get("/.well-known/oauth-protected-resource/mcp")
	if code != http.StatusOK || m["resource"] != testAudience+"/mcp" {
		t.Fatalf("mcp metadata: %d %v", code, m)
	}
	want := `Bearer realm="hatchyard", resource_metadata="` + testAudience + `/.well-known/oauth-protected-resource"`
	if c := challenge(); c != want {
		t.Fatalf("challenge %q, want %q", c, want)
	}
}
