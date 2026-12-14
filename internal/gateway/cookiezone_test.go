package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// cookie_zone is queued alone, as none or a strict parent of the server's
// domain; anything else is refused with a reason and queues nothing.
func TestQueueCookieZoneRequest(t *testing.T) {
	h, _ := queueHarness(t)
	h.g.opts.Domain = "acme.example.com"
	for name, c := range map[string]struct {
		set  map[string]string
		want string
	}{
		"with retain_days":  {map[string]string{"cookie_zone": "example.com", "retain_days": "7"}, "cookie_zone must be alone in its request"},
		"with visible_days": {map[string]string{"cookie_zone": "none", "visible_days": "7"}, "cookie_zone must be alone in its request"},
		"with max_size":     {map[string]string{"cookie_zone": "example.com", "max_size": "small"}, "cookie_zone must be alone in its request"},
		"the domain itself": {map[string]string{"cookie_zone": "acme.example.com"}, "not under acme.example.com"},
		"another domain":    {map[string]string{"cookie_zone": "example.org"}, "not under example.org"},
		"under the domain":  {map[string]string{"cookie_zone": "blog.acme.example.com"}, "not under"},
		"one label":         {map[string]string{"cookie_zone": "com"}, "cookie_zone: "},
		"not a name":        {map[string]string{"cookie_zone": "exa mple.com"}, "cookie_zone: "},
		"empty":             {map[string]string{"cookie_zone": ""}, "cookie_zone: "},
		"sslip":             {map[string]string{"cookie_zone": "sslip.io"}, "names servers by their IP address"},
	} {
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": c.set})
		if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), c.want) {
			t.Fatalf("%s: %d %s, want %q", name, code, raw, c.want)
		}
	}
	if _, _, raw := h.do(t, h.operator, "GET", "/api/installs", nil); raw != "[]\n" {
		t.Fatalf("a refused request queued something: %s", raw)
	}
	for _, zone := range []string{"example.com", "none"} {
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"cookie_zone": zone}, "requested_by": "console:order"})
		if code != http.StatusCreated {
			t.Fatalf("%s: %d %s", zone, code, raw)
		}
		set, _ := m["set"].(map[string]any)
		if m["bundle"] != PolicyBundle || set["cookie_zone"] != zone || len(set) != 1 {
			t.Fatalf("created %v", m)
		}
		audited := false
		for _, r := range installRows(t, h) {
			audited = audited || (r.Tool == "installs.create" && strings.Contains(r.ArgsSummary, `"cookie_zone":"`+zone+`"`))
		}
		if !audited {
			t.Fatalf("no audit row for cookie_zone %s", zone)
		}
		h.do(t, h.operator, "GET", "/api/installs/next", nil)
		h.do(t, h.operator, "PATCH", "/api/installs/"+m["id"].(string), map[string]any{"state": "done"})
	}
}

// A server in IP mode has no domain, so no cookie zone; none is fine.
func TestQueueCookieZoneRequestInIPMode(t *testing.T) {
	h, _ := queueHarness(t)
	h.g.opts.Domain, h.g.opts.IP = "", "192.0.2.10"
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"cookie_zone": "example.com"}})
	if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), "IP mode") {
		t.Fatalf("%d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"cookie_zone": "none"}}); code != http.StatusCreated {
		t.Fatalf("none: %d %s", code, raw)
	}
}

// GET /api/install says the cookie zone in force ("" when off) and the
// release the gateway runs (dev without one).
func TestInstallInfoCookieZoneAndVersion(t *testing.T) {
	h, _ := queueHarness(t)
	read := func() InstallInfo {
		t.Helper()
		code, _, raw := h.do(t, h.operator, "GET", "/api/install", nil)
		var info InstallInfo
		if code != 200 || json.Unmarshal([]byte(raw), &info) != nil {
			t.Fatalf("%d %s", code, raw)
		}
		if !strings.Contains(raw, `"cookie_zone":`) || !strings.Contains(raw, `"version":`) {
			t.Fatalf("fields missing: %s", raw)
		}
		return info
	}
	if info := read(); info.CookieZone != "" || info.Version != "dev" {
		t.Fatalf("%+v", info)
	}
	h.g.opts.CookieZone, h.g.opts.Version, h.g.opts.Domain = "example.com", "v0.3.12", "apps.example.com"
	if info := read(); info.CookieZone != "example.com" || info.Version != "v0.3.12" || info.Domain != "apps.example.com" {
		t.Fatalf("%+v", info)
	}
	// Where the apps run: kubernetes unless the Docker edition says so.
	if info := read(); info.Runtime != RuntimeKubernetes {
		t.Fatalf("runtime %q", info.Runtime)
	}
	h.g.opts.Runtime = RuntimeDocker
	if info := read(); info.Runtime != RuntimeDocker {
		t.Fatalf("runtime %q", info.Runtime)
	}
}
