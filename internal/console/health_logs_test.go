package console

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	gateway "github.com/hatch-work/hatchyard/internal/gateway/model"
)

const (
	logsApp = "812833834b85aa43f6db27bd6c55fe74"
	logsRef = "0123456789abcdef"
)

// logLine is a gateway log line about logsApp, made ago before now.
func logLine(now time.Time, ago time.Duration, level, msg, ref string) gateway.LogEntry {
	return gateway.LogEntry{Time: now.Add(-ago), Level: level, Msg: msg, RequestID: ref, App: logsApp, Recipe: "open-webui",
		Kind: "deploy", Err: "exit status 1", Attrs: map[string]string{"app_name": "chat"}}
}

func queriesOf(g *fakeGateway) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.logQueries)
}

func TestHealthLogsRenderEscaped(t *testing.T) {
	e, a, g, _ := problemsEnv(t)
	now := e.clock.Now()
	l := logLine(now, 20*time.Minute, "error", `deploy failed <script>alert(1)</script>`, logsRef)
	l.Err = `<b>boom</b>`
	l.Attrs["app_name"] = `<i>chat</i>`
	g.logs = []gateway.LogEntry{l}
	body := a.do("GET", "/admin/health", nil).Body.String()
	for _, want := range []string{
		"Recent errors", "20 minutes ago", "deploy", "open-webui",
		"deploy failed &lt;script&gt;alert(1)&lt;/script&gt;", "&lt;b&gt;boom&lt;/b&gt;", "&lt;i&gt;chat&lt;/i&gt;",
		`<code class="health-ref">` + logsRef + `</code>`, `href="/admin/health?warn=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the Health page lacks %q", want)
		}
	}
	for _, bad := range []string{"<script>alert(1)", "<b>boom", "<i>chat", "style="} {
		if strings.Contains(body, bad) {
			t.Errorf("the Health page has %q unescaped", bad)
		}
	}
	if q := queriesOf(g); len(q) != 1 || q[0] != "level=error&limit=20" {
		t.Fatalf("the console asked the gateway %v", q)
	}
}

func TestHealthLogsWarnToggle(t *testing.T) {
	e, a, g, _ := problemsEnv(t)
	now := e.clock.Now()
	g.logs = []gateway.LogEntry{
		logLine(now, time.Minute, "warn", "wake took long", ""),
		logLine(now, 2*time.Minute, "error", "deploy failed", ""),
	}
	body := a.do("GET", "/admin/health", nil).Body.String()
	if !strings.Contains(body, "deploy failed") || strings.Contains(body, "wake took long") {
		t.Fatal("errors only: wrong lines")
	}
	body = a.do("GET", "/admin/health?warn=1", nil).Body.String()
	if !strings.Contains(body, "deploy failed") || !strings.Contains(body, "wake took long") ||
		!strings.Contains(body, "Recent errors and warnings") || !strings.Contains(body, `href="/admin/health">Errors only`) {
		t.Fatal("with warnings: lines or toggle missing")
	}
	if q := queriesOf(g); len(q) != 2 || q[0] != "level=error&limit=20" || q[1] != "level=warn&limit=20" {
		t.Fatalf("the console asked the gateway %v", q)
	}
}

func TestHealthLogsEmptyAndOlderAndFailed(t *testing.T) {
	_, a, g, _ := problemsEnv(t)
	if body := html.UnescapeString(a.do("GET", "/admin/health", nil).Body.String()); !strings.Contains(body, "No errors in the server's recent log.") {
		t.Error("no empty state")
	}
	g.mu.Lock()
	g.noLogs = true
	g.mu.Unlock()
	if body := a.do("GET", "/admin/health", nil).Body.String(); !strings.Contains(body, "This server doesn&#39;t share its log yet.") ||
		strings.Contains(body, "No errors in the server") {
		t.Error("an older gateway is not named as one")
	}
	g.mu.Lock()
	g.noLogs, g.logsStatus = false, http.StatusInternalServerError
	g.mu.Unlock()
	if body := a.do("GET", "/admin/health", nil).Body.String(); !strings.Contains(body, "Could not read the log:") ||
		!strings.Contains(body, "the log is not available") {
		t.Error("a failed log read is not shown")
	}
}

func TestHealthLogsNonAdminRefused(t *testing.T) {
	e, _, g, _ := problemsEnv(t)
	g.logs = []gateway.LogEntry{logLine(e.clock.Now(), time.Minute, "error", "secret-ish log line", logsRef)}
	o := e.browser("192.0.2.20")
	o.mustSignIn("owner@example.test", "a long test password")
	for _, path := range []string{"/admin/health", "/admin/health?ref=" + logsRef} {
		rec := o.do("GET", path, nil)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "secret-ish log line") {
			t.Fatalf("%s: a non-admin got %d with the log", path, rec.Code)
		}
	}
	if q := queriesOf(g); len(q) != 0 {
		t.Fatalf("a non-admin's request read the gateway's log: %v", q)
	}
}

func TestHealthFindReference(t *testing.T) {
	e, a, g, _ := problemsEnv(t)
	now := e.clock.Now()
	acct := e.addAccount("other@example.test", "a long test password", false)
	g2 := newFakeGateway(t, gwKeyB, strings.Repeat("e", 32))
	seedInstall(t, e, acct, strings.Repeat("d", 32), "Data stack", g2, gwKeyB, "")
	const other = "fedcba9876543210"
	g.logs = []gateway.LogEntry{
		logLine(now, time.Minute, "warn", "chat wake slow", logsRef),
		logLine(now, 2*time.Minute, "error", "unrelated failure", other),
	}
	g2.logs = []gateway.LogEntry{logLine(now, 3*time.Minute, "error", "data restore failed", logsRef)}
	e.srv.log.ErrorContext(withRequestID(context.Background(), logsRef), "console could not reach the gateway")

	body := a.do("GET", "/admin/health?ref="+logsRef, nil).Body.String()
	find := body[strings.Index(body, "Find a reference"):strings.Index(body, "Servers stuck while being set up")]
	for _, want := range []string{"Chat stack", "chat wake slow", "Data stack", "data restore failed", "On the console", "console could not reach the gateway", `value="` + logsRef + `"`} {
		if !strings.Contains(find, want) {
			t.Errorf("the search lacks %q", want)
		}
	}
	if strings.Contains(find, "unrelated failure") {
		t.Error("the search shows a line with another reference")
	}
	for _, gw := range []*fakeGateway{g, g2} {
		if q := queriesOf(gw); len(q) != 1 || q[0] != "level=warn&limit=500" {
			t.Errorf("the search asked the gateway %v", q)
		}
	}

	for _, bad := range []string{"0123456789ABCDEF", "abc123", "<script>x</script>", "0123456789abcdefg"} {
		rec := a.do("GET", "/admin/health?ref="+url.QueryEscape(bad), nil)
		b := rec.Body.String()
		if rec.Code != http.StatusBadRequest || !strings.Contains(b, "That is not a reference.") {
			t.Errorf("%q: got %d without the plain refusal", bad, rec.Code)
		}
		if strings.Contains(b, "On the console") || strings.Contains(b, `placeholder="0123456789abcdef" value=`) || strings.Contains(b, bad) {
			t.Errorf("%q: an invalid reference was searched or echoed", bad)
		}
	}
}

// An app link is drawn only for a workspace of the viewer's own team, in
// the server lists and in the search.
func TestHealthLogsLinkOnlyOwnTeamApps(t *testing.T) {
	e, a, g, theirs := problemsEnv(t)
	admin, err := e.store.AccountByEmail("admin@example.test")
	if err != nil {
		t.Fatal(err)
	}
	ours := strings.Repeat("9", 32)
	seedInstall(t, e, admin.ID, ours, "Own stack", g, gwKeyA, "")
	g.logs = []gateway.LogEntry{logLine(e.clock.Now(), time.Minute, "error", "deploy failed", logsRef)}
	for _, path := range []string{"/admin/health", "/admin/health?ref=" + logsRef} {
		body := a.do("GET", path, nil).Body.String()
		if !strings.Contains(body, `href="/installs/`+ours+`/apps/`+logsApp+`">chat</a>`) {
			t.Errorf("%s: the admin's own workspace has no app link", path)
		}
		if strings.Contains(body, `href="/installs/`+theirs+`/apps/`) {
			t.Errorf("%s: another team's workspace has an app link", path)
		}
	}
}
