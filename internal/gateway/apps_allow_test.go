package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hatch-work/hatchyard/internal/subnets"
)

// patchAllow sends PATCH /api/apps/{id} with body and returns the code,
// the note, the app and the raw answer.
func (h appsHarness) patchAllow(t *testing.T, key, id string, body map[string]any) (int, string, App, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("PATCH", h.srv.URL+"/api/apps/"+id, strings.NewReader(string(b)))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		raw.WriteString(string(buf[:n]))
		if err != nil {
			break
		}
	}
	var a AppPatched
	_ = json.Unmarshal([]byte(raw.String()), &a)
	return resp.StatusCode, a.Note, a.App, raw.String()
}

func TestAppAllowAnswersAnyoneByDefault(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	_, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil)
	if m["allow_mode"] != "anyone" || !strings.Contains(raw, `"allow_from":[]`) {
		t.Fatalf("a new app: %s", raw)
	}
}

func TestSetAppAllowSavesAndDeploys(t *testing.T) {
	h := newAppsHarness(t)
	id := h.installed(t)

	// Restricting starts locked: networks, nothing listed.
	code, note, a, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_mode": "networks"})
	if code != http.StatusOK || a.AllowMode != AllowNetworks || len(a.AllowFrom) != 0 || !strings.Contains(note, "about a minute") {
		t.Fatalf("locked: %d %q %s", code, note, raw)
	}
	reqs, _ := h.g.store.OpenInstallRequests()
	if len(reqs) != 1 || reqs[0].Kind != "recipe" || reqs[0].Action != "upgrade" || reqs[0].App != id || !strings.Contains(reqs[0].RequestedBy, "who can reach it") {
		t.Fatalf("deploy queued: %+v", reqs)
	}
	// The agent takes it; then a list.
	h.take(t, reqs[0].ID)
	if _, err := h.g.ReportInstall(context.Background(), AgentKeyName, reqs[0].ID, InstallUpdate{State: "done"}); err != nil {
		t.Fatal(err)
	}
	code, _, a, raw = h.patchAllow(t, h.operator, id, map[string]any{"allow_from": []map[string]string{
		{"cidr": "203.0.113.7/24", "label": "Head office"}, {"cidr": "198.51.100.10"},
	}})
	want := []AllowEntry{{CIDR: "203.0.113.0/24", Label: "Head office"}, {CIDR: "198.51.100.10/32"}}
	if code != http.StatusOK || a.AllowMode != AllowNetworks || !slices.Equal(a.AllowFrom, want) {
		t.Fatalf("list: %d %s", code, raw)
	}
	got, _ := h.g.GetApp(context.Background(), id)
	if !got.Allows("203.0.113.200") || got.Allows("192.0.2.1") {
		t.Fatalf("the saved list: %+v", got.AllowFrom)
	}

	// Refused lists change nothing.
	for _, body := range []map[string]any{
		{"allow_from": []map[string]string{{"cidr": "0.0.0.0/0"}}},
		{"allow_from": []map[string]string{{"cidr": "::/0"}}},
		{"allow_from": []map[string]string{{"cidr": "not a network"}}},
		{"allow_mode": "anyone", "allow_from": []map[string]string{{"cidr": "203.0.113.0/24"}}},
		{"allow_mode": "sometimes"},
	} {
		if code, _, _, raw := h.patchAllow(t, h.operator, id, body); code != http.StatusBadRequest {
			t.Errorf("%v: %d %s", body, code, raw)
		}
	}
	if got, _ := h.g.GetApp(context.Background(), id); !slices.Equal(got.AllowFrom, want) {
		t.Fatalf("a refused list changed the record: %+v", got.AllowFrom)
	}
	// A reader may not change it.
	if code, _, _, _ := h.patchAllow(t, h.reader, id, map[string]any{"allow_mode": "anyone"}); code != http.StatusForbidden {
		t.Fatalf("a reader changed it: %d", code)
	}

	// History: each change, with the list before and after.
	calls := h.audited(t, "apps.allow_from")
	var ok []Call
	for _, c := range calls {
		if c.Status == StatusOK {
			ok = append(ok, c)
		}
	}
	if len(ok) != 2 {
		t.Fatalf("history: %+v", calls)
	}
	joined := ok[0].ArgsSummary + ok[1].ArgsSummary
	if !strings.Contains(joined, "203.0.113.0/24 (Head office)") || !strings.Contains(joined, `"was_mode":"anyone"`) {
		t.Fatalf("history rows: %s", joined)
	}
}

// A change that cannot be deployed is not kept.
func TestSetAppAllowUndoneWhenTheDeployIsRefused(t *testing.T) {
	h := newAppsHarness(t)
	id := h.installed(t)
	// Another request for the app is open, so the deploy cannot queue.
	if _, err := h.g.QueueInstall(context.Background(), "ops", InstallInput{Kind: "recipe", Action: "upgrade", App: id}); err != nil {
		t.Fatal(err)
	}
	code, _, _, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_mode": "networks"})
	if code != http.StatusConflict || !strings.Contains(raw, "already waiting or running") {
		t.Fatalf("with a request open: %d %s", code, raw)
	}
	if got, _ := h.g.GetApp(context.Background(), id); got.AllowMode != AllowAnyone {
		t.Fatalf("the refused change was kept: %q", got.AllowMode)
	}
}

func TestSetAppAllowOnAnAppNotInstalled(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	code, note, a, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_from": []map[string]string{{"cidr": "2001:db8::/48", "label": "Office v6"}}})
	if code != http.StatusOK || a.AllowMode != AllowNetworks || !strings.Contains(note, "when the app is installed") {
		t.Fatalf("new app: %d %q %s", code, note, raw)
	}
	if reqs, _ := h.g.store.OpenInstallRequests(); len(reqs) != 0 {
		t.Fatalf("a deploy was queued for an app not installed: %+v", reqs)
	}
	// The same list again changes nothing and queues nothing.
	if code, note, _, _ := h.patchAllow(t, h.operator, id, map[string]any{"allow_from": []map[string]string{{"cidr": "2001:db8::/48", "label": "Office v6"}}}); code != http.StatusOK || note != "Nothing changed." {
		t.Fatalf("same list: %d %q", code, note)
	}
}

// The Docker edition refuses a list that names one of the server's own
// ranges, in plain words; elsewhere the same list is kept.
func TestSetAppAllowRefusesServerRanges(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	list := map[string]any{"allow_from": []map[string]string{{"cidr": "203.0.113.0/24"}, {"cidr": "172.18.0.0/16", "label": "Docker"}}}
	h.g.SetServerSources(subnets.ServerSources())
	code, _, _, raw := h.patchAllow(t, h.operator, id, list)
	if code != http.StatusBadRequest || !strings.Contains(raw, "172.18.0.0/16 overlaps 172.16.0.0/12, a range inside this server") {
		t.Fatalf("server range: %d %s", code, raw)
	}
	if a, _ := h.g.GetApp(context.Background(), id); a.AllowMode == AllowNetworks {
		t.Fatalf("saved: %+v", a)
	}
	h.g.SetServerSources(nil)
	if code, _, _, raw := h.patchAllow(t, h.operator, id, list); code != http.StatusOK {
		t.Fatalf("without the Docker edition: %d %s", code, raw)
	}
}

// apps.allow_from: anyone with apps:read reads it; only apps:admin (team
// admins) changes it.
func TestAllowFromTool(t *testing.T) {
	h := newAppsHarness(t)
	h.installed(t)
	read := appsSession(t, h, "apps:read")
	text, isErr := callText(t, read, "apps.allow_from", map[string]any{"name": "status"})
	if isErr || !strings.Contains(text, `"allow_mode":"anyone"`) {
		t.Fatalf("read: %q", text)
	}
	for _, cs := range []*mcp.ClientSession{read, appsSession(t, h, "apps:deploy")} {
		text, isErr := callText(t, cs, "apps.allow_from", map[string]any{"name": "status", "mode": "networks"})
		if !isErr || !strings.Contains(text, "only a team admin") {
			t.Fatalf("a key without apps:admin changed it: %q", text)
		}
	}
	if a, _ := h.g.AppByName(context.Background(), "status"); a.AllowMode != AllowAnyone {
		t.Fatalf("a refused key changed it: %q", a.AllowMode)
	}
	admin := appsSession(t, h, "apps:admin")
	text, isErr = callText(t, admin, "apps.allow_from", map[string]any{"name": "status", "mode": "networks"})
	if isErr || !strings.Contains(text, "Nobody can reach it yet. Add the networks that may.") {
		t.Fatalf("admin locks it: %q", text)
	}
	if text, isErr := callText(t, admin, "apps.allow_from", map[string]any{"name": "status", "mode": "networks", "allow_from": []map[string]string{{"cidr": "0.0.0.0/0"}}}); !isErr || !strings.Contains(text, "every network") {
		t.Fatalf("admin lists everyone: %q", text)
	}
	if text, isErr := callText(t, admin, "apps.allow_from", map[string]any{"name": "status", "networks": []string{"x"}}); !isErr || !strings.Contains(text, "arguments") {
		t.Fatalf("an unknown argument: %q", text)
	}
	var rows []string
	for _, c := range h.audited(t, "apps.allow_from") {
		rows = append(rows, c.KeyName+" "+string(c.Status))
	}
	if !slices.Contains(rows, "ai-apps-admin ok") {
		t.Fatalf("history: %v", rows)
	}
}

// bindOpenAI stores the value chat's recipe needs, so it can be deployed.
func (h *sleepHarness) bindOpenAI(t *testing.T) {
	t.Helper()
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+h.id+"/secrets/openai.key", map[string]string{"value": openAIValue}); code != http.StatusNoContent {
		t.Fatalf("bind: %d %s", code, raw)
	}
}

// A sleeping app's addresses reach the waker, which has no Traefik
// middleware: it checks the list itself, and a refused visit never wakes
// the app.
func TestWakerRefusesOutsideNetworksAndDoesNotWake(t *testing.T) {
	h := newSleepHarness(t)
	h.bindOpenAI(t)
	ctx := context.Background()
	h.g.SleepTick(ctx)
	h.idle(31 * time.Minute)
	if a := h.app(t); a.State != "sleeping" {
		t.Fatalf("not asleep: %s", a.State)
	}
	// The change queues a deploy; the test does not run it.
	if _, err := h.g.SetAppAllow(ctx, "ops", h.id, "networks", []AllowEntry{{CIDR: "203.0.113.0/24"}}); err != nil {
		t.Fatal(err)
	}
	visit := func(xff, accept string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", h.srv.URL+"/", nil)
		req.Host = "chat.example.com"
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		req.Header.Set("Accept", accept)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			b.WriteString(string(buf[:n]))
			if err != nil {
				break
			}
		}
		resp.Body.Close()
		return resp, b.String()
	}
	// A client outside: 403 with the plain sentence, for a browser and not.
	// A forged first X-Forwarded-For entry does not help: the last one is
	// the address Traefik saw.
	for _, xff := range []string{"192.0.2.10", "203.0.113.5, 192.0.2.10", ""} {
		resp, body := visit(xff, "text/html")
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "only available from approved networks") || strings.Contains(body, "192.0.2.10") || strings.Contains(body, "203.0.113") {
			t.Fatalf("outside (%q): %d %s", xff, resp.StatusCode, body)
		}
		resp, body = visit(xff, "application/json")
		if resp.StatusCode != http.StatusForbidden || strings.TrimSpace(body) != RefusedPageText {
			t.Fatalf("outside, not a browser (%q): %d %s", xff, resp.StatusCode, body)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if got := h.cluster.replicas("app-chat"); !slices.Equal(got, []int32{0, 0}) {
		t.Fatalf("a refused visit woke the app: %v", got)
	}
	if a := h.app(t); a.Asleep == nil || a.Asleep.Phase != "sleeping" {
		t.Fatalf("a refused visit started a wake: %+v", a.Asleep)
	}
	// A client inside wakes it as before.
	resp, body := visit("203.0.113.5", "text/html")
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "Starting chat") {
		t.Fatalf("inside: %d %s", resp.StatusCode, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Equal(h.cluster.replicas("app-chat"), []int32{1, 1}) {
		if time.Now().After(deadline) {
			t.Fatalf("an allowed visit did not wake the app: %v", h.cluster.replicas("app-chat"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Locked (networks, nothing listed): the waker refuses everyone.
func TestWakerLockedRefusesEveryone(t *testing.T) {
	h := newSleepHarness(t)
	h.bindOpenAI(t)
	ctx := context.Background()
	if _, err := h.g.SetAppAllow(ctx, "ops", h.id, "networks", nil); err != nil {
		t.Fatal(err)
	}
	h.g.refreshWakerTable()
	for _, xff := range []string{"203.0.113.5", "127.0.0.1", "::1", ""} {
		req, _ := http.NewRequest("GET", h.srv.URL+"/", nil)
		req.Host = "chat.example.com"
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("locked, from %q: %d", xff, resp.StatusCode)
		}
	}
}

// setApp changes app id's record, as the agent's reports would.
func (h appsHarness) setApp(t *testing.T, id string, f func(a *App)) {
	t.Helper()
	if _, err := h.g.store.UpdateApp(id, func(a *App) error { f(a); return nil }); err != nil {
		t.Fatal(err)
	}
}

// A stopped app's start deploys what was saved before the stop, so a
// change while it is stopped is refused, not kept.
func TestSetAppAllowRefusedWhileStopped(t *testing.T) {
	h := newAppsHarness(t)
	id := h.installed(t)
	h.setApp(t, id, func(a *App) { a.State = "stopped" })
	code, _, _, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_mode": "networks"})
	if code != http.StatusConflict || !strings.Contains(raw, "Start the app first, then change who can reach it.") {
		t.Fatalf("stopped: %d %s", code, raw)
	}
	if got, _ := h.g.GetApp(context.Background(), id); got.AllowMode != AllowAnyone || got.DeployPending {
		t.Fatalf("a refused change was kept: %+v", got)
	}
	if reqs, _ := h.g.store.OpenInstallRequests(); len(reqs) != 0 {
		t.Fatalf("queued: %+v", reqs)
	}
}

// A template app with no finished plan to run again: refused, nothing saved.
func TestSetAppAllowRefusedWithoutATemplatePlan(t *testing.T) {
	h, _ := templateHarness(t)
	ta, err := h.g.createTemplateApp(context.Background(), "console", AppInput{Name: "acme", Template: "website", CreatedBy: "console"})
	if err != nil {
		t.Fatal(err)
	}
	id := ta.ID
	h.setApp(t, id, func(a *App) { a.State, a.Placed = "running", true })
	code, _, _, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_from": []map[string]string{{"cidr": "203.0.113.0/24"}}})
	if code != http.StatusConflict || !strings.Contains(raw, "This app can't be updated right now. Try again after its current setup finishes, or set it up again.") {
		t.Fatalf("no plan: %d %s", code, raw)
	}
	if got, _ := h.g.GetApp(context.Background(), id); got.AllowMode != AllowAnyone || len(got.AllowFrom) != 0 {
		t.Fatalf("saved without a deploy: %+v", got.AllowFrom)
	}
	if n := len(h.audited(t, "apps.allow_from")); n != 0 {
		t.Fatalf("recorded a change that was not made: %d", n)
	}
}

// networks without allow_from keeps the list; only [] clears it.
func TestSetAppAllowNetworksKeepsTheList(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	list := []map[string]string{{"cidr": "203.0.113.0/24", "label": "Head office"}}
	if code, _, _, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_from": list}); code != http.StatusOK {
		t.Fatalf("list: %d %s", code, raw)
	}
	code, _, a, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_mode": "networks"})
	if code != http.StatusOK || len(a.AllowFrom) != 1 || !strings.Contains(raw, `"applies":"unchanged"`) {
		t.Fatalf("networks alone: %d %s", code, raw)
	}
	// Spelled differently, it is still the same mode and keeps the list.
	if code, _, a, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_mode": " Networks "}); code != http.StatusOK || len(a.AllowFrom) != 1 {
		t.Fatalf("Networks alone: %d %s", code, raw)
	}
	if code, _, a, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_mode": "networks", "allow_from": []string{}}); code != http.StatusOK || len(a.AllowFrom) != 0 || a.AllowMode != AllowNetworks {
		t.Fatalf("an empty list: %d %s", code, raw)
	}
	// The tool too.
	if code, _, _, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_from": list}); code != http.StatusOK {
		t.Fatalf("list again: %d %s", code, raw)
	}
	admin := appsSession(t, h, "apps:admin")
	if text, isErr := callText(t, admin, "apps.allow_from", map[string]any{"name": "status", "mode": "networks"}); isErr || !strings.Contains(text, "203.0.113.0/24") {
		t.Fatalf("tool, networks alone: %q", text)
	}
}

// Ranges wider than /8 (IPv4) or /16 (IPv6) are refused.
func TestSetAppAllowRefusesWideRanges(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	for _, cidr := range []string{"0.0.0.0/1", "128.0.0.0/1", "10.0.0.0/7", "2000::/3", "2001::/15"} {
		code, _, _, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_from": []map[string]string{{"cidr": cidr}}})
		if code != http.StatusBadRequest || !strings.Contains(raw, "too wide") {
			t.Errorf("%s: %d %s", cidr, code, raw)
		}
	}
	for _, cidr := range []string{"10.0.0.0/8", "2001:db8::/16"} {
		if code, _, _, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_from": []map[string]string{{"cidr": cidr}}}); code != http.StatusOK {
			t.Errorf("%s: %d %s", cidr, code, raw)
		}
	}
}

// A PATCH with both sleep and who can reach it checks both first: a bad
// sleep leaves the list as it was.
func TestPatchAppChecksBothFirst(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	code, _, _, raw := h.patchAllow(t, h.operator, id, map[string]any{"sleep": "soon", "allow_from": []map[string]string{{"cidr": "203.0.113.0/24"}}})
	if code != http.StatusBadRequest {
		t.Fatalf("bad sleep: %d %s", code, raw)
	}
	if got, _ := h.g.GetApp(context.Background(), id); got.AllowMode != AllowAnyone {
		t.Fatalf("half applied: %+v", got)
	}
	code, _, _, raw = h.patchAllow(t, h.operator, id, map[string]any{"sleep": "never", "allow_from": []map[string]string{{"cidr": "0.0.0.0/0"}}})
	if code != http.StatusBadRequest {
		t.Fatalf("bad list: %d %s", code, raw)
	}
	if got, _ := h.g.GetApp(context.Background(), id); got.SleepOverride != "" {
		t.Fatalf("half applied: sleep %q", got.SleepOverride)
	}
}

// In IP mode visitors come through the self-hoster's proxy: the change is
// refused, and every read says so.
func TestSetAppAllowRefusedInIPMode(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	h.g.opts.Domain, h.g.opts.IP = "", "203.0.113.10"
	code, _, _, raw := h.patchAllow(t, h.operator, id, map[string]any{"allow_mode": "networks"})
	if code != http.StatusConflict || !strings.Contains(raw, "without a domain") {
		t.Fatalf("ip mode: %d %s", code, raw)
	}
	if _, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil); m["allow_fixed"] != true {
		t.Fatalf("read: %s", raw)
	}
	if _, _, raw := h.do(t, h.operator, "GET", "/api/apps", nil); !strings.Contains(raw, `"allow_fixed":true`) {
		t.Fatalf("list: %s", raw)
	}
}
