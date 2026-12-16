package console

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestDNSCreateRecord(t *testing.T) {
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"domain_record":{"id":42}}`)
	})
	id, err := c.CreateRecord(context.Background(), "example.com", DNSRecord{Type: "A", Name: "acme", Data: "203.0.113.7", TTL: 300})
	if err != nil || id != 42 {
		t.Fatalf("create: %d %v", id, err)
	}
	r := d.reqs[0]
	if r.Method != "POST" || r.URL.Path != "/v2/domains/example.com/records" {
		t.Fatalf("request: %s %s", r.Method, r.URL.Path)
	}
	b := d.body[0]
	if b["type"] != "A" || b["name"] != "acme" || b["data"] != "203.0.113.7" || b["ttl"] != float64(300) || len(b) != 4 {
		t.Fatalf("body: %v", b)
	}
}

func TestDNSRefusesBadInputBeforeCalling(t *testing.T) {
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"domain_record":{"id":7}}`)
	})
	ctx := context.Background()
	for _, name := range []string{"", "a", "Acme", "a.b.acme", "-x.acme", "x-.acme", "*.x.acme", "-acme", "acme-", "1acme", "acme/../x", "*.", "**.acme", "acme corp"} {
		if _, err := c.CreateRecord(ctx, "example.com", DNSRecord{Type: "A", Name: name, Data: "203.0.113.7", TTL: 300}); err == nil {
			t.Errorf("created a record named %q", name)
		}
	}
	for _, dom := range []string{"", "example", "Example.com", "example.com/../x", "example.com."} {
		if err := c.CheckDomain(ctx, dom); err == nil {
			t.Errorf("checked domain %q", dom)
		}
		if err := c.DeleteRecord(ctx, dom, 1); err == nil {
			t.Errorf("deleted in domain %q", dom)
		}
	}
	if err := c.DeleteRecord(ctx, "example.com", 0); err == nil {
		t.Error("deleted record 0")
	}
	if len(d.reqs) != 0 {
		t.Fatalf("%d requests reached DigitalOcean", len(d.reqs))
	}
	// One app's name under a workspace (privnames.go) is a name it makes.
	if _, err := c.CreateRecord(ctx, "example.com", DNSRecord{Type: "A", Name: "orders.acme", Data: "192.168.1.20", TTL: 60}); err != nil {
		t.Fatalf("an app's name: %v", err)
	}
	if _, err := c.CreateRecord(ctx, "example.com", DNSRecord{Type: "A", Name: "*.acme", Data: "203.0.113.7", TTL: 300}); err != nil {
		t.Fatalf("wildcard name refused: %v", err)
	}
}

func TestDNSDeleteRecord(t *testing.T) {
	status := http.StatusNoContent
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		if status == http.StatusNotFound {
			io.WriteString(w, `{"id":"not_found","message":"gone"}`)
		}
	})
	ctx := context.Background()
	if err := c.DeleteRecord(ctx, "example.com", 42); err != nil {
		t.Fatalf("204: %v", err)
	}
	if r := d.reqs[0]; r.Method != "DELETE" || r.URL.Path != "/v2/domains/example.com/records/42" {
		t.Fatalf("request: %s %s", r.Method, r.URL.Path)
	}
	status = http.StatusNotFound
	if err := c.DeleteRecord(ctx, "example.com", 42); err != nil {
		t.Fatalf("404 is already gone: %v", err)
	}
}

func TestDNSCheckDomain(t *testing.T) {
	status := http.StatusOK
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })
	ctx := context.Background()
	if err := c.CheckDomain(ctx, "example.com"); err != nil {
		t.Fatalf("200: %v", err)
	}
	if r := d.reqs[0]; r.Method != "GET" || r.URL.Path != "/v2/domains/example.com" {
		t.Fatalf("request: %s %s", r.Method, r.URL.Path)
	}
	status = http.StatusForbidden
	err := c.CheckDomain(ctx, "example.com")
	if err == nil || strings.Contains(err.Error(), testDOToken) || !strings.Contains(err.Error(), "403") {
		t.Fatalf("403: %v", err)
	}
	status = http.StatusNotFound
	if err := c.CheckDomain(ctx, "example.com"); err == nil {
		t.Fatal("a missing domain passed the check")
	}
}

func TestDNSErrorsNeverHoldToken(t *testing.T) {
	_, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"id":"server_error","message":"got `+r.Header.Get("Authorization")+`"}`)
	})
	ctx := context.Background()
	_, e1 := c.CreateRecord(ctx, "example.com", DNSRecord{Type: "A", Name: "acme", Data: "203.0.113.7", TTL: 300})
	e2 := c.CheckDomain(ctx, "example.com")
	e3 := c.DeleteRecord(ctx, "example.com", 1)
	for _, err := range []error{e1, e2, e3} {
		if err == nil || strings.Contains(err.Error(), testDOToken) || !strings.Contains(err.Error(), "500") {
			t.Fatalf("error: %v", err)
		}
	}
}

// stubDNS is a DNSClient for tests of what uses one.
type stubDNS struct{ checkErr error }

func (f *stubDNS) CheckDomain(context.Context, string) error { return f.checkErr }
func (f *stubDNS) CreateRecord(context.Context, string, DNSRecord) (int64, error) {
	return 1, nil
}
func (f *stubDNS) DeleteRecord(context.Context, string, int64) error { return nil }

func TestNamesOffWhenTokenCannotReadDomain(t *testing.T) {
	e := newEnvWith(t, "", func(c *Config) {
		c.Provision = &ProvisionConfig{DO: newFakeDO(), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", Version: "dev",
			Names: &WorkspaceNames{DNS: &stubDNS{checkErr: &doError{op: "check domain", status: http.StatusForbidden}}, Domain: "example.com"}}
	})
	if d := e.srv.workspaceDomain(); d != "" {
		t.Fatalf("workspaceDomain = %q", d)
	}
	if e.srv.liveNames() != nil {
		t.Fatal("names are still on")
	}
	e.addAccount("admin@example.test", "admin-password-1", true)
	a := e.browser("192.0.2.10")
	a.mustSignIn("admin@example.test", "admin-password-1")
	body := a.do("GET", "/admin/health", nil).Body.String()
	want := "Workspace names are off: the DigitalOcean token can&#39;t read example.com. Make a new token with the scopes domain:read, domain:create, domain:update and domain:delete, and point HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE at it."
	if !strings.Contains(body, want) {
		t.Fatalf("Health lacks the namesOff text; body: %s", body)
	}
	if !strings.Contains(e.log.String(), "Workspace names are off") {
		t.Fatalf("no warning logged: %s", e.log.String())
	}
}

func TestNamesOnAndNotSetUp(t *testing.T) {
	on := newEnvWith(t, "", func(c *Config) {
		c.Provision = &ProvisionConfig{DO: newFakeDO(), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", Version: "dev",
			Names: &WorkspaceNames{DNS: &stubDNS{}, Domain: "example.com"}}
	})
	if d := on.srv.workspaceDomain(); d != "example.com" {
		t.Fatalf("workspaceDomain = %q", d)
	}
	off := newEnv(t, "")
	if d := off.srv.workspaceDomain(); d != "" {
		t.Fatalf("workspaceDomain without provisioning = %q", d)
	}
	for _, c := range []struct {
		e    *testEnv
		want string
	}{{on, "On: <code>example.com</code>"}, {off, "Not set up"}} {
		c.e.addAccount("admin@example.test", "admin-password-1", true)
		a := c.e.browser("192.0.2.10")
		a.mustSignIn("admin@example.test", "admin-password-1")
		body := a.do("GET", "/admin/health", nil).Body.String()
		if !strings.Contains(body, "Workspace names") || !strings.Contains(body, c.want) {
			t.Errorf("Health lacks %q", c.want)
		}
	}
}
