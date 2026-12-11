package gateway

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

const (
	unpaidText = "This workspace is stopped because the plan is unpaid. A team admin can update the card in Billing."
	endedText  = "This team's plan has ended. A team admin can choose a plan in Billing."
)

// setHold sends a hold request through the API and checks it is done at
// once.
func setHold(t *testing.T, h apiHarness, hold string) map[string]any {
	t.Helper()
	code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"hold": hold}, "requested_by": "console:billing"})
	if code != http.StatusCreated {
		t.Fatalf("hold %q: %d %s", hold, code, raw)
	}
	set, _ := m["set"].(map[string]any)
	if m["kind"] != "policy" || m["bundle"] != PolicyBundle || m["state"] != "done" || m["finished_at"] == nil || set["hold"] != hold || len(set) != 1 {
		t.Fatalf("hold %q: %s", hold, raw)
	}
	return m
}

// installHold is GET /api/install's hold.
func installHold(t *testing.T, h apiHarness) string {
	t.Helper()
	code, m, raw := h.do(t, h.operator, "GET", "/api/install", nil)
	hold, ok := m["hold"].(string)
	if code != http.StatusOK || !ok {
		t.Fatalf("GET /api/install: %d %s", code, raw)
	}
	return hold
}

// hold is alone in its request, and unpaid, ended or "".
func TestHoldRequestRefusals(t *testing.T) {
	h, _ := queueHarness(t)
	for name, c := range map[string]struct {
		set  map[string]string
		want string
	}{
		"with retain_days":  {map[string]string{"hold": "unpaid", "retain_days": "7"}, "hold must be alone in its request"},
		"with visible_days": {map[string]string{"hold": "", "visible_days": "7"}, "hold must be alone in its request"},
		"with max_size":     {map[string]string{"hold": "ended", "max_size": "small"}, "hold must be alone in its request"},
		"with cookie_zone":  {map[string]string{"hold": "unpaid", "cookie_zone": "none"}, "hold must be alone in its request"},
		"another value":     {map[string]string{"hold": "late"}, `hold must be unpaid, ended, or "" to clear it`},
		"capitals":          {map[string]string{"hold": "Unpaid"}, `hold must be unpaid, ended, or "" to clear it`},
		"spaces":            {map[string]string{"hold": " ended"}, `hold must be unpaid, ended, or "" to clear it`},
	} {
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": c.set})
		if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), c.want) {
			t.Fatalf("%s: %d %s, want %q", name, code, raw, c.want)
		}
	}
	if _, _, raw := h.do(t, h.operator, "GET", "/api/installs", nil); raw != "[]\n" {
		t.Fatalf("a refused request queued something: %s", raw)
	}
	if h.g.Hold() != "" || installHold(t, h) != "" {
		t.Fatalf("a refused request set a hold: %q", h.g.Hold())
	}
	// Only operators may send one.
	if code, _, raw := h.do(t, h.reader, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"hold": "unpaid"}}); code != http.StatusForbidden {
		t.Fatalf("reader: %d %s", code, raw)
	}
}

// A hold takes effect at once, is never handed to the agent, is audited,
// and GET /api/install reports it; it does not keep another policy
// request out.
func TestHoldAppliesAtOnce(t *testing.T) {
	h, _ := queueHarness(t)
	ctx := context.Background()
	if installHold(t, h) != "" {
		t.Fatal("a new gateway is held")
	}
	m := setHold(t, h, "unpaid")
	if h.g.Hold() != HoldUnpaid || installHold(t, h) != "unpaid" {
		t.Fatalf("hold %q", h.g.Hold())
	}
	if !strings.Contains(m["message"].(string), "held") {
		t.Fatalf("message %v", m["message"])
	}
	if r, ok, err := h.g.NextInstall(ctx, "hatchyard-agent", 0); err != nil || ok {
		t.Fatalf("the agent was handed %+v %v", r, err)
	}
	var created, finished bool
	for _, r := range installRows(t, h) {
		created = created || (r.Tool == "installs.create" && strings.Contains(r.ArgsSummary, `"hold":"unpaid"`) && strings.Contains(r.ArgsSummary, `"requested_by":"console:billing"`))
		finished = finished || (r.Tool == "installs.finish" && strings.Contains(r.ArgsSummary, `"hold":"unpaid"`) && strings.Contains(r.ArgsSummary, `"state":"done"`))
	}
	if !created || !finished {
		t.Fatalf("audit rows: %+v", installRows(t, h))
	}
	// Another policy request still goes to the agent, and a second hold
	// is no conflict.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "policy", "action": "set", "set": map[string]string{"retain_days": "30"}}); code != http.StatusCreated {
		t.Fatalf("retain_days while held: %d %s", code, raw)
	}
	setHold(t, h, "ended")
	if installHold(t, h) != "ended" {
		t.Fatal("ended not reported")
	}
	setHold(t, h, "")
	if installHold(t, h) != "" || h.g.Hold() != "" {
		t.Fatal("the hold was not cleared")
	}
}

// The hold is saved in the gateway's store: a restart keeps it.
func TestHoldSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	open := func() (*Gateway, func()) {
		s, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		g, err := New(s, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return g, func() { s.Close() }
	}
	g, done := open()
	if _, err := g.QueueInstall(context.Background(), "ops", InstallInput{Kind: "policy", Action: PolicyAction, Set: map[string]string{PolicyHold: HoldEnded}}); err != nil {
		t.Fatal(err)
	}
	done()
	g, done = open()
	if g.Hold() != HoldEnded {
		t.Fatalf("after a restart: %q", g.Hold())
	}
	if _, err := g.QueueInstall(context.Background(), "ops", InstallInput{Kind: "policy", Action: PolicyAction, Set: map[string]string{PolicyHold: ""}}); err != nil {
		t.Fatal(err)
	}
	done()
	g, done = open()
	defer done()
	if g.Hold() != "" {
		t.Fatalf("a cleared hold came back: %q", g.Hold())
	}
}

// held checks a 409 workspace_held answer with text.
func held(t *testing.T, what string, code int, m map[string]any, raw, text string) {
	t.Helper()
	if code != http.StatusConflict || m["reason"] != ReasonWorkspaceHeld || m["error"] != text {
		t.Fatalf("%s while held: %d %s", what, code, raw)
	}
}

// While held, a start, a restart, a wake, an install, a deploy and an
// upgrade are refused through the API, and the tools say the same; a
// stop, reads, logs and a remove are not. A visit starts nothing and reads
// the hold's text. Once the hold is cleared the app starts again.
func TestHoldRefusesStarts(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	setHold(t, h.apiHarness, "unpaid")

	// A running app: a restart is refused, a stop is not.
	code, m, raw := h.control(t, h.operator, h.id, "restart")
	held(t, "restart", code, m, raw, unpaidText)
	if code, _, raw := h.control(t, h.operator, h.id, "stop"); code != http.StatusNoContent {
		t.Fatalf("stop while held: %d %s", code, raw)
	}
	code, m, raw = h.control(t, h.operator, h.id, "start")
	held(t, "start", code, m, raw, unpaidText)
	if a := h.app(t); a.State != "stopped" || !slices.Equal(h.cluster.replicas("app-chat"), []int32{0, 0}) {
		t.Fatalf("after a refused start: %s %v", a.State, h.cluster.replicas("app-chat"))
	}

	// Installs, deploys and upgrades, of apps, templates and building blocks.
	fresh := h.createApp(t, "fresh", "uptime-kuma")
	for name, body := range map[string]map[string]any{
		"building block add":     {"action": "add", "bundle": "gitea"},
		"building block upgrade": {"action": "upgrade", "bundle": "gitea"},
		"app install":            {"kind": "recipe", "action": "add", "app": fresh},
		"app deploy":             {"kind": "recipe", "action": "upgrade", "app": h.id},
		"app publish":            {"kind": "recipe", "action": "publish", "app": fresh},
		"template":               {"kind": "template", "action": "add", "app": fresh},
	} {
		code, m, raw := h.do(t, h.operator, "POST", "/api/installs", body)
		held(t, name, code, m, raw, unpaidText)
	}
	code, m, raw = h.do(t, h.operator, "POST", "/api/apps/"+h.id+"/upgrade", map[string]any{})
	held(t, "upgrade", code, m, raw, unpaidText)

	// Reads and logs go on.
	for _, path := range []string{"/api/apps", "/api/apps/" + h.id, "/api/install", "/api/installs"} {
		if code, _, raw := h.do(t, h.operator, "GET", path, nil); code != http.StatusOK {
			t.Fatalf("GET %s while held: %d %s", path, code, raw)
		}
	}

	// The tools.
	deploy := appsSession(t, h.appsHarness, "apps:deploy")
	for tool, args := range map[string]map[string]any{
		"apps.start":   {"name": "chat"},
		"apps.restart": {"name": "chat"},
		"apps.install": {"recipe": "uptime-kuma", "name": "other"},
	} {
		if text, isErr := callText(t, deploy, tool, args); !isErr || text != unpaidText {
			t.Fatalf("%s while held: %v %q", tool, isErr, text)
		}
	}
	if _, err := h.g.AppByName(ctx, "other"); !isNotFound(err) {
		t.Fatalf("a refused install recorded an app: %v", err)
	}
	if text, isErr := callText(t, deploy, "apps.get", map[string]any{"name": "chat"}); isErr {
		t.Fatalf("apps.get while held: %q", text)
	}

	// A visit to the stopped app reads the hold's text.
	resp, body := h.visit(t, "GET", "chat.example.com", "text/html")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "" ||
		!strings.Contains(body, "This workspace is stopped because the plan is unpaid.") || !strings.Contains(body, "A team admin can update the card in Billing.") ||
		strings.Contains(body, "Starting") || strings.Contains(body, "refresh") || strings.Contains(strings.ToLower(body), "hatchyard") {
		t.Fatalf("browser visit while held: %d %s", resp.StatusCode, body)
	}
	resp, body = h.visit(t, "POST", "chat.example.com", "application/json")
	if resp.StatusCode != http.StatusServiceUnavailable || strings.TrimSpace(body) != unpaidText {
		t.Fatalf("API visit while held: %d %s", resp.StatusCode, body)
	}

	// A remove stays allowed.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "remove", "app": fresh}); code != http.StatusCreated {
		t.Fatalf("remove while held: %d %s", code, raw)
	}
	admin := appsSession(t, h.appsHarness, "apps:admin")
	if text, isErr := callText(t, admin, "apps.stop", map[string]any{"name": "chat"}); !isErr || !strings.Contains(text, "already stopped") {
		t.Fatalf("apps.stop while held: %q", text)
	}

	// Cleared: the app starts again.
	setHold(t, h.apiHarness, "")
	h.cluster.autoReady = true
	if code, _, raw := h.control(t, h.operator, h.id, "start"); code != http.StatusNoContent {
		t.Fatalf("start after the hold: %d %s", code, raw)
	}
	h.waitState(t, "running")
}

// A sleeping app is not woken while held: not by a visit, not through the
// API. The waker says why instead of "starting".
func TestHoldKeepsSleepingAppAsleep(t *testing.T) {
	h := newSleepHarness(t)
	h.g.SleepTick(context.Background())
	h.idle(31 * time.Minute)
	if a := h.app(t); a.State != "sleeping" {
		t.Fatalf("did not sleep: %s", a.State)
	}
	setHold(t, h.apiHarness, "ended")
	resp, body := h.visit(t, "GET", "chat.example.com", "text/html")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "" ||
		!strings.Contains(body, "This team&#39;s plan has ended.") || !strings.Contains(body, "A team admin can choose a plan in Billing.") || strings.Contains(body, "Starting") {
		t.Fatalf("browser visit while held: %d %s", resp.StatusCode, body)
	}
	resp, body = h.visit(t, "GET", "chat.example.com", "")
	if resp.StatusCode != http.StatusServiceUnavailable || strings.TrimSpace(body) != endedText {
		t.Fatalf("plain visit while held: %d %s", resp.StatusCode, body)
	}
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps/"+h.id+"/wake", nil)
	held(t, "wake", code, m, raw, endedText)
	if err := h.g.startWake(context.Background(), h.id, "a test"); RefusalReason(err) != ReasonWorkspaceHeld {
		t.Fatalf("startWake while held: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if a := h.app(t); a.State != "sleeping" || a.Asleep == nil || a.Asleep.Phase != phaseSleeping {
		t.Fatalf("a held app was woken: %s %+v", a.State, a.Asleep)
	}

	// Cleared: a visit wakes it again.
	setHold(t, h.apiHarness, "")
	h.cluster.autoReady = true
	resp, body = h.visit(t, "GET", "chat.example.com", "text/html")
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "Starting chat") {
		t.Fatalf("visit after the hold: %d %s", resp.StatusCode, body)
	}
	h.waitState(t, "running")
}
