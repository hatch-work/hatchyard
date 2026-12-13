package console

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// The team overview, at /workspaces and at / with two workspaces, uses
// customer words: builds are stopped by a check, never failed; deploy
// health and blue/green switches are for site admins only; the Needs
// attention pills are amber; people are members and MCP clients.
func TestTeamOverviewCustomerWords(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	alpha := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	// yard/alpha-docs's scan could not finish: that stopped nothing, so it
	// is not a build stopped by a check.
	alpha.scans[1].Repo, alpha.scans[1].Verdict = "yard/alpha-docs", "error"
	bravo := stackFixture(t, gwKeyB, "b0000000000000000000000000000002", "bravo", now)
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.86")
	a.mustSignIn("lead@example.test", "the lead's long password")
	a.mustAddInstall("Alpha", alpha.URL(), gwKeyA)
	a.mustAddInstall("Bravo", bravo.URL(), gwKeyB)
	stale := regexp.MustCompile(`(?i)degraded|unhealthy|blue/green|people and your AI|Failed builds|\bFix\b`)
	for _, p := range []string{"/workspaces", "/"} {
		rec := a.do("GET", p, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", p, rec.Code)
		}
		body := rec.Body.String()
		assertCustomerPage(t, p, body, "Needs attention", "A security scan stopped the deploy of yard/alpha-web on Alpha",
			"what members and MCP clients did lately", "Members and MCP clients, newest first.")
		if strings.Contains(body, "yard/alpha-docs was stopped") {
			t.Errorf("%s: a scan that did not finish reads as a stopped build", p)
		}
		if m := stale.FindString(visibleText(body)); m != "" {
			t.Errorf("%s says %q", p, m)
		}
		attn := between(body, `aria-labelledby="h-attn"`, `</section>`)
		if strings.Contains(attn, "pill-bad") || !strings.Contains(attn, "pill-warn") {
			t.Errorf("%s: Needs attention is not amber only", p)
		}
		if !strings.Contains(body, `<section class="card" id="input"`) {
			t.Errorf("%s: Needs attention has no #input anchor for the bell", p)
		}
	}
	if body := a.do("GET", "/workspaces", nil).Body.String(); strings.Contains(body, "yard-alpha-api is degraded") {
		t.Error("a customer sees deploy health")
	}
}

// A site admin who is also in the team sees deploy health on the overview.
func TestTeamOverviewDeployRowsForSiteAdmins(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	alpha := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	e.addAccount("lead@example.test", "the lead's long password", true)
	a := e.browser("192.0.2.88")
	a.mustSignIn("lead@example.test", "the lead's long password")
	a.mustAddInstall("Alpha", alpha.URL(), gwKeyA)
	body := a.do("GET", "/workspaces", nil).Body.String()
	if !strings.Contains(body, "yard-alpha-api is degraded on Alpha.") {
		t.Error("a site admin does not see deploy health")
	}
}

// Call results never say failed, whatever the status.
func TestCallWordsNeverFailed(t *testing.T) {
	for _, st := range []string{"ok", "refused", "rate_limited", "upstream_error", "handler_error", "upstream_timeout", "not_found", "revoked", "unauthenticated", "failed", "tool_failed", "error"} {
		if w := callWords(st); customerV4Banned.MatchString(w) || strings.Contains(strings.ToLower(w), "fail") || strings.Contains(w, "_") {
			t.Errorf("callWords(%q) = %q", st, w)
		}
	}
}

// The bell links to #input on the page it names, which has that anchor:
// the team overview outside a workspace, the workspace page inside one.
// Inside a workspace the dot is about that workspace only.
func TestBellAnchorAndScope(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	alpha := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	calm := newFakeGateway(t, gwKeyB, "b0000000000000000000000000000002")
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.89")
	a.mustSignIn("lead@example.test", "the lead's long password")
	a.mustAddInstall("Alpha", alpha.URL(), gwKeyA)
	calmID := a.mustAddInstall("Calm", calm.URL(), gwKeyB)
	a.do("GET", "/workspaces", nil) // reads both: Alpha needs attention
	const dot = `class="bell-dot"`
	body := a.do("GET", "/credentials", nil).Body.String()
	if !strings.Contains(body, `class="bell" href="/workspaces#input"`) || !strings.Contains(body, dot) {
		t.Error("outside a workspace the bell does not point at the overview's #input, lit")
	}
	body = a.do("GET", "/installs/"+calmID+"/keys", nil).Body.String()
	if !strings.Contains(body, `class="bell" href="/installs/`+calmID+`#input"`) {
		t.Error("inside a workspace the bell does not point at its #input")
	}
	if strings.Contains(body, dot) {
		t.Error("the bell lights in a calm workspace for another workspace's trouble")
	}
}
