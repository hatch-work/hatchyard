package gateway

import (
	"net/http"
	"strings"
	"testing"
)

// An app's domains of its own are kept on its record, checked, and only
// an operator key may set them.
func TestAppExtraHosts(t *testing.T) {
	h := newAppsHarness(t)
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "status", "recipe": "uptime-kuma", "extra_hosts": []string{"Status.Acme.org."}})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	id := m["id"].(string)
	if hs, _ := m["extra_hosts"].([]any); len(hs) != 1 || hs[0] != "status.acme.org" {
		t.Fatalf("extra hosts %v", m["extra_hosts"])
	}
	other := h.createApp(t, "other", "uptime-kuma")

	code, _, raw = h.do(t, h.operator, "PUT", "/api/apps/"+id+"/extra-hosts", map[string]any{"extra_hosts": []string{"status.acme.org", "www.acme.org"}})
	if code != http.StatusOK {
		t.Fatalf("set: %d %s", code, raw)
	}
	code, m, raw = h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	if hs, _ := m["extra_hosts"].([]any); code != 200 || len(hs) != 2 || hs[1] != "www.acme.org" {
		t.Fatalf("get: %d %s", code, raw)
	}

	for _, tc := range []struct {
		hosts []string
		code  int
		want  string
	}{
		{[]string{"www.acme.org"}, http.StatusConflict, "already a domain of app status"},
		{[]string{"x.acme.org", "x.acme.org"}, http.StatusBadRequest, "twice"},
		{[]string{"*.acme.org"}, http.StatusBadRequest, "wildcard"},
		{[]string{"10.0.0.1.sslip.io"}, http.StatusBadRequest, "public name"},
		{[]string{"metadata.google.internal"}, http.StatusBadRequest, "public name"},
		{[]string{"hatchyard.acme.org"}, http.StatusBadRequest, "keeps for itself"},
		{[]string{"169.254.169.254"}, http.StatusBadRequest, "top-level"},
		{[]string{"a b.acme.org"}, http.StatusBadRequest, "valid domain"},
	} {
		code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+other+"/extra-hosts", map[string]any{"extra_hosts": tc.hosts})
		if code != tc.code || !strings.Contains(raw, tc.want) {
			t.Errorf("%v: %d %s, want %d with %q", tc.hosts, code, raw, tc.code, tc.want)
		}
	}
	// The agent key cannot set them, nor can a client key.
	if code, _, _ := h.do(t, h.agent, "PUT", "/api/apps/"+other+"/extra-hosts", map[string]any{"extra_hosts": []string{"y.acme.org"}}); code == http.StatusOK {
		t.Fatal("the agent key set an app's domains")
	}
	// An empty list takes them all away.
	if code, m, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/extra-hosts", map[string]any{"extra_hosts": []string{}}); code != 200 || len(m["extra_hosts"].([]any)) != 0 {
		t.Fatalf("clear: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.operator, "PUT", "/api/apps/"+strings.Repeat("0", 32)+"/extra-hosts", map[string]any{"extra_hosts": []string{}}); code != http.StatusNotFound {
		t.Fatalf("unknown app: %d", code)
	}
}

// With the stack's domain known, the gateway refuses it and every name
// under it (the gateway and the platform tools live there), on create and
// on PUT, as the engine does.
func TestAppExtraHostsRefuseThePlatformDomain(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.Domain = "box.acme.org"
	id := h.createApp(t, "status", "uptime-kuma")
	for _, host := range []string{"box.acme.org", "yard.box.acme.org", "gitea.box.acme.org", "x.status.box.acme.org"} {
		code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/extra-hosts", map[string]any{"extra_hosts": []string{host}})
		if code != http.StatusBadRequest || !strings.Contains(raw, "stack's own domain") {
			t.Errorf("PUT %s: %d %s", host, code, raw)
		}
		code, _, raw = h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "other", "recipe": "uptime-kuma", "extra_hosts": []string{host}})
		if code != http.StatusBadRequest {
			t.Errorf("create with %s: %d %s", host, code, raw)
		}
	}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/extra-hosts", map[string]any{"extra_hosts": []string{"status.acme.org"}}); code != http.StatusOK {
		t.Fatalf("a name beside the stack's domain: %d %s", code, raw)
	}
}
