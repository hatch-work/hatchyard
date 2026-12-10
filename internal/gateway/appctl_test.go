package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// control sends POST /api/apps/{id}/<verb> with key.
func (h *sleepHarness) control(t *testing.T, key, id, verb string) (int, map[string]any, string) {
	t.Helper()
	return h.do(t, key, "POST", "/api/apps/"+id+"/"+verb, nil)
}

// auditRows are the audit rows of tool, as "<key> <status>".
func (h *sleepHarness) auditRows(t *testing.T, tool string) []string {
	t.Helper()
	calls, err := h.g.Calls(context.Background(), CallFilter{Tool: tool, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range calls {
		out = append(out, c.KeyName+" "+string(c.Status))
	}
	slices.Sort(out)
	return out
}

// A stop scales the app to 0 and puts its addresses on the waker, which
// answers that it is stopped and never starts it; a start brings it back
// to running the way a wake does.
func TestStopAndStartApp(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	if code, _, raw := h.control(t, h.operator, h.id, "stop"); code != http.StatusNoContent {
		t.Fatalf("stop: %d %s", code, raw)
	}
	a := h.app(t)
	if a.State != "stopped" || a.Stopped == nil || a.Asleep != nil || a.Stopped.By != "ops" ||
		a.Stopped.Replicas["Deployment/chat"] != 1 || a.Stopped.Replicas["StatefulSet/chat-d-cache"] != 1 {
		t.Fatalf("after stop: %s %+v", a.State, a.Stopped)
	}
	if got := h.cluster.replicas("app-chat"); !slices.Equal(got, []int32{0, 0}) {
		t.Fatalf("workloads after stop: %v", got)
	}
	if got := h.cluster.wakerHosts(); !slices.Equal(got, []string{"chat.example.com"}) {
		t.Fatalf("waker %v", got)
	}
	_, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+h.id, nil)
	if m["state"] != "stopped" || m["stopped_at"] == nil {
		t.Fatalf("answer: %s", raw)
	}

	// A visit is answered and starts nothing.
	resp, body := h.visit(t, "GET", "chat.example.com", "text/html")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "" ||
		!strings.Contains(body, "This app is stopped.") || !strings.Contains(body, "A team admin can start it.") ||
		strings.Contains(strings.ToLower(body), "hatchyard") || strings.Contains(body, "refresh") {
		t.Fatalf("browser visit: %d %q %s", resp.StatusCode, resp.Header.Get("Retry-After"), body)
	}
	resp, body = h.visit(t, "POST", "chat.example.com", "application/json")
	if resp.StatusCode != http.StatusServiceUnavailable || strings.TrimSpace(body) != StoppedPageText || resp.Header.Get("Retry-After") != "" {
		t.Fatalf("API visit: %d %s", resp.StatusCode, body)
	}
	time.Sleep(20 * time.Millisecond)
	if a := h.app(t); a.State != "stopped" || !slices.Equal(h.cluster.replicas("app-chat"), []int32{0, 0}) {
		t.Fatalf("a visit started a stopped app: %s", a.State)
	}
	// A wake through the API does not start it either.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps/"+h.id+"/wake", nil); code != http.StatusConflict {
		t.Fatalf("wake of a stopped app: %d %s", code, raw)
	}

	// The sleeper leaves it alone, and a workload started behind its back
	// goes back to 0, its replicas kept for the start.
	h.g.SleepTick(ctx)
	h.idle(40 * time.Minute)
	h.cluster.mu.Lock()
	h.cluster.workloads["app-chat"] = append(h.cluster.workloads["app-chat"], Workload{Kind: "Deployment", Name: "chat-extra", Replicas: 2})
	h.cluster.mu.Unlock()
	h.g.SleepTick(ctx)
	if a := h.app(t); a.State != "stopped" || a.Asleep != nil || a.Stopped.Replicas["Deployment/chat-extra"] != 2 {
		t.Fatalf("after idle ticks: %s %+v %+v", a.State, a.Asleep, a.Stopped)
	}
	if got := h.cluster.replicas("app-chat"); !slices.Equal(got, []int32{0, 0, 0}) {
		t.Fatalf("workloads after reconcile: %v", got)
	}

	// A second stop, and a restart, are refused: it is not running.
	for _, verb := range []string{"stop", "restart"} {
		if code, m, raw := h.control(t, h.operator, h.id, verb); code != http.StatusConflict || m["reason"] != ReasonNotRunning {
			t.Fatalf("%s of a stopped app: %d %s", verb, code, raw)
		}
	}

	// Start: back to its replicas, then running, and the waker lets go.
	h.cluster.autoReady = true
	if code, _, raw := h.control(t, h.operator, h.id, "start"); code != http.StatusNoContent {
		t.Fatalf("start: %d %s", code, raw)
	}
	a = h.waitState(t, "running")
	h.waitWakerEmpty(t)
	if a.Stopped != nil || a.Asleep != nil || !slices.Equal(h.cluster.replicas("app-chat"), []int32{1, 1, 2}) {
		t.Fatalf("after start: %+v %+v %v", a.Stopped, a.Asleep, h.cluster.replicas("app-chat"))
	}
	// A start of a running app does nothing, and is not audited.
	if code, _, raw := h.control(t, h.operator, h.id, "start"); code != http.StatusNoContent {
		t.Fatalf("second start: %d %s", code, raw)
	}
	if got := h.auditRows(t, "apps.stop"); !slices.Equal(got, []string{"ops ok", "ops refused"}) {
		t.Fatalf("stop rows %v", got)
	}
	if got := h.auditRows(t, "apps.start"); !slices.Equal(got, []string{"ops ok"}) {
		t.Fatalf("start rows %v", got)
	}
}

// A sleeping app may be stopped: its replicas come from its sleep record.
// It may not be restarted.
func TestStopASleepingApp(t *testing.T) {
	h := newSleepHarness(t)
	h.g.SleepTick(context.Background())
	h.idle(31 * time.Minute)
	if a := h.app(t); a.State != "sleeping" {
		t.Fatalf("did not sleep: %s", a.State)
	}
	if code, m, raw := h.control(t, h.operator, h.id, "restart"); code != http.StatusConflict || m["reason"] != ReasonNotRunning || !strings.Contains(raw, "asleep") {
		t.Fatalf("restart of a sleeping app: %d %s", code, raw)
	}
	if code, _, raw := h.control(t, h.operator, h.id, "stop"); code != http.StatusNoContent {
		t.Fatalf("stop: %d %s", code, raw)
	}
	a := h.app(t)
	if a.State != "stopped" || a.Asleep != nil || a.Stopped.Replicas["Deployment/chat"] != 1 || a.Stopped.Replicas["StatefulSet/chat-d-cache"] != 1 {
		t.Fatalf("after stop: %s %+v", a.State, a.Stopped)
	}
	if resp, _ := h.visit(t, "GET", "chat.example.com", "text/html"); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("visit: %d", resp.StatusCode)
	}
	if a := h.app(t); a.State != "stopped" {
		t.Fatalf("a visit woke a stopped app: %s", a.State)
	}
}

// A restart replaces the pods of each Deployment and Rollout that runs;
// the app stays running.
func TestRestartApp(t *testing.T) {
	h := newSleepHarness(t)
	h.cluster.mu.Lock()
	h.cluster.workloads["app-chat"] = append(h.cluster.workloads["app-chat"],
		Workload{Kind: "Rollout", Name: "chat-web", Replicas: 1, Ready: true},
		Workload{Kind: "Deployment", Name: "chat-off", Replicas: 0, Ready: true})
	h.cluster.mu.Unlock()
	if code, _, raw := h.control(t, h.operator, h.id, "restart"); code != http.StatusNoContent {
		t.Fatalf("restart: %d %s", code, raw)
	}
	if want := []string{"app-chat/Deployment/chat", "app-chat/Rollout/chat-web"}; !slices.Equal(h.cluster.restarts, want) {
		t.Fatalf("restarts %v, want %v", h.cluster.restarts, want)
	}
	if a := h.app(t); a.State != "running" || a.Stopped != nil {
		t.Fatalf("after restart: %s", a.State)
	}
	if got := h.auditRows(t, "apps.restart"); !slices.Equal(got, []string{"ops ok"}) {
		t.Fatalf("restart rows %v", got)
	}
}

// The routes are for operator keys, know only apps that exist, and refuse
// with a reason: not running, busy, in use (with the apps that use it).
func TestAppControlRefusals(t *testing.T) {
	h := newSleepHarness(t)
	for _, verb := range []string{"restart", "stop", "start"} {
		if code, _, raw := h.control(t, h.reader, h.id, verb); code != http.StatusForbidden {
			t.Fatalf("%s by a reader: %d %s", verb, code, raw)
		}
		if code, _, raw := h.control(t, h.operator, "0123456789abcdef0123456789abcdef", verb); code != http.StatusNotFound {
			t.Fatalf("%s of an unknown app: %d %s", verb, code, raw)
		}
		if code, _, raw := h.control(t, h.operator, "not-an-id", verb); code != http.StatusNotFound {
			t.Fatalf("%s of a bad id: %d %s", verb, code, raw)
		}
	}
	// Not installed yet: nothing to stop, restart or start.
	fresh := h.createApp(t, "fresh", "uptime-kuma")
	for verb, reason := range map[string]string{"stop": ReasonNotRunning, "restart": ReasonNotRunning, "start": ReasonNotStopped} {
		if code, m, raw := h.control(t, h.operator, fresh, verb); code != http.StatusConflict || m["reason"] != reason {
			t.Fatalf("%s of a new app: %d %s", verb, code, raw)
		}
	}

	// Another app takes a value from docs: docs cannot stop while it runs.
	docs := h.createApp(t, "docs", "anythingllm")
	code, m, raw := h.createWired(t, "news", "listmonk", map[string]string{"to": "settings.admin_password", "from": docs, "value": "api_token"})
	if code != http.StatusCreated {
		t.Fatalf("news: %d %s", code, raw)
	}
	news := m["id"].(string)
	h.report(t, docs, "running", "docs.example.com")
	h.report(t, news, "running", "news.example.com")
	code, m, raw = h.control(t, h.operator, docs, "stop")
	if code != http.StatusConflict || m["reason"] != ReasonBlockInUse || !strings.Contains(raw, "in use by news") {
		t.Fatalf("stop of an app in use: %d %s", code, raw)
	}
	if used, _ := m["used_by"].([]any); len(used) != 1 || used[0] != "news" {
		t.Fatalf("used_by: %s", raw)
	}
	if a, _, _ := h.g.store.GetApp(docs); a.State != "running" {
		t.Fatalf("a refused stop changed the app: %s", a.State)
	}
	// Once news is stopped, docs may stop too.
	if code, _, raw := h.control(t, h.operator, news, "stop"); code != http.StatusNoContent {
		t.Fatalf("stop news: %d %s", code, raw)
	}
	if code, _, raw := h.control(t, h.operator, docs, "stop"); code != http.StatusNoContent {
		t.Fatalf("stop docs: %d %s", code, raw)
	}

	// A request working on the app: try again once it is done.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "remove", "app": h.id}); code >= 300 {
		t.Fatalf("queue: %d %s", code, raw)
	}
	for _, verb := range []string{"stop", "restart"} {
		if code, m, raw := h.control(t, h.operator, h.id, verb); code != http.StatusConflict || m["reason"] != ReasonBusy {
			t.Fatalf("%s while busy: %d %s", verb, code, raw)
		}
	}
}

// Without the sleep machinery (IP mode, a gateway outside the cluster)
// apps cannot be controlled, and the refusal says so.
func TestAppControlOff(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "running", "placed": true}); code != http.StatusOK {
		t.Fatalf("report: %d %s", code, raw)
	}
	for _, verb := range []string{"stop", "restart"} {
		if code, _, raw := h.do(t, h.operator, "POST", "/api/apps/"+id+"/"+verb, nil); code != http.StatusConflict || !strings.Contains(raw, "not available") {
			t.Fatalf("%s: %d %s", verb, code, raw)
		}
	}
}

// A stopped app: no app problem or wake note, its own tools answer that
// it is stopped, no request but a remove is queued for it, and a remove
// ends the stop.
func TestStoppedAppElsewhere(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	h.g.noteWakeTimeout(h.id, map[string]int32{"Deployment/chat": 1}, "Deployment/chat")
	if code, _, raw := h.control(t, h.operator, h.id, "stop"); code != http.StatusNoContent {
		t.Fatalf("stop: %d %s", code, raw)
	}
	found, _ := h.g.findAppProblems(ctx, h.clock.Now(), nil)
	for _, f := range found {
		if f.app == h.id {
			t.Fatalf("a problem for a stopped app: %+v", f)
		}
	}
	h.g.health.mu.Lock()
	_, noted := h.g.health.wakes[h.id]
	h.g.health.mu.Unlock()
	if noted {
		t.Fatal("the wake note of a stopped app was kept")
	}

	// Its own tools.
	tool := Tool{Name: AppToolBundle("chat") + ".models_list", Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"http://chat.app-chat.svc:8080/api/models"}`)}
	if _, err := h.g.Execute(ctx, tool, nil); err == nil || err.Error() != "chat is stopped" {
		t.Fatalf("a stopped app's tool: %v", err)
	}

	for _, action := range []string{"add", "upgrade"} {
		if code, m, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": action, "app": h.id}); code != http.StatusConflict || m["reason"] != ReasonAppStopped || !strings.Contains(raw, "Start it first") {
			t.Fatalf("%s of a stopped app: %d %s", action, code, raw)
		}
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "remove", "app": h.id}); code >= 300 {
		t.Fatalf("remove: %d %s", code, raw)
	}
	h.report(t, h.id, "removing")
	if a := h.app(t); a.Stopped != nil || a.State != "removing" {
		t.Fatalf("after the agent's report: %s %+v", a.State, a.Stopped)
	}
	h.g.SleepTick(ctx)
	if got := h.cluster.wakerHosts(); len(got) != 0 {
		t.Fatalf("the waker kept a removed app: %v", got)
	}
}

// A stopped app's room stays counted, so its start always fits.
func TestStoppedAppKeepsItsRoom(t *testing.T) {
	h := newSleepHarness(t)
	pending := func() roomNeed {
		apps, err := h.g.store.ListApps()
		if err != nil {
			t.Fatal(err)
		}
		tally, err := h.g.newTally(&ServerRoom{Placed: map[string]bool{}, Shared: map[string]bool{}})
		if err != nil {
			t.Fatal(err)
		}
		tally.addPending(apps)
		return tally.need
	}
	if n := pending(); n.memB != 0 {
		t.Fatalf("a running app counted as pending: %+v", n)
	}
	if code, _, raw := h.control(t, h.operator, h.id, "stop"); code != http.StatusNoContent {
		t.Fatalf("stop: %d %s", code, raw)
	}
	need := pending()
	if need.memB <= 0 || need.cpuM <= 0 {
		t.Fatalf("a stopped app's room is not counted: %+v", need)
	}
	// Room for a 128 MiB uptime-kuma, but not beside the stopped app.
	freeMi := need.memB/mi + 100
	h.g.SetRoomCluster(roomOf(64000, (freeMi*100+84)/85, 0, 0))
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "status", "recipe": "uptime-kuma", "size": "small"})
	if code != http.StatusConflict || !strings.Contains(raw, noRoomStart+"status") {
		t.Fatalf("an app took a stopped app's room: %d %s", code, raw)
	}
}

// apps.restart, apps.stop and apps.start take a name, need the deploy
// scope, and are audited with the key's name.
func TestAppControlTools(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	read := appsSession(t, h.appsHarness, "apps:read")
	list, err := read.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(list); strings.Contains(got, "apps.stop") || strings.Contains(got, "apps.restart") || strings.Contains(got, "apps.start") {
		t.Fatalf("read sees %q", got)
	}
	if text, isErr := callText(t, read, "apps.stop", map[string]any{"name": "chat"}); !isErr || !strings.Contains(text, "no grant") {
		t.Fatalf("read stops: %q", text)
	}
	deploy := appsSession(t, h.appsHarness, "apps:deploy")
	list, err = deploy.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"apps.restart", "apps.stop", "apps.start"} {
		if !strings.Contains(toolNames(list), name) {
			t.Fatalf("deploy does not see %s: %s", name, toolNames(list))
		}
	}
	if text, isErr := callText(t, deploy, "apps.stop", map[string]any{"name": "chat", "purge": true}); !isErr || !strings.Contains(text, "only argument") {
		t.Fatalf("an unknown argument: %q", text)
	}
	if text, isErr := callText(t, deploy, "apps.restart", map[string]any{"name": "chat"}); isErr || !strings.Contains(text, "restart has started") {
		t.Fatalf("restart: %q", text)
	}
	text, isErr := callText(t, deploy, "apps.stop", map[string]any{"name": "chat"})
	if isErr || !strings.Contains(text, `"state":"stopped"`) {
		t.Fatalf("stop: %q", text)
	}
	if text, isErr := callText(t, deploy, "apps.stop", map[string]any{"name": "chat"}); !isErr || !strings.Contains(text, "already stopped") {
		t.Fatalf("second stop: %q", text)
	}
	h.cluster.autoReady = true
	if text, isErr := callText(t, deploy, "apps.start", map[string]any{"name": "chat"}); isErr || !strings.Contains(text, "starting") {
		t.Fatalf("start: %q", text)
	}
	h.waitState(t, "running")
	if text, isErr := callText(t, deploy, "apps.start", map[string]any{"name": "nope"}); !isErr || !strings.Contains(text, "no app named nope") {
		t.Fatalf("unknown app: %q", text)
	}
	key := "ai-apps-deploy"
	for tool, want := range map[string][]string{"apps.restart": {key + " ok"}, "apps.stop": {key + " ok", key + " refused"}, "apps.start": {key + " ok"}} {
		var rows []string
		for _, r := range h.auditRows(t, tool) {
			// The MCP server records each call too, under the same name:
			// a refused one as a handler error.
			if strings.HasPrefix(r, key) && !strings.HasSuffix(r, " handler_error") {
				rows = append(rows, r)
			}
		}
		rows = slices.Compact(rows)
		if !slices.Equal(rows, want) {
			t.Errorf("%s rows %v, want %v", tool, rows, want)
		}
	}
}

// Installer work on a stopped app keeps it stopped at 0: an upgrade (its
// deploy would start the app and wait for it) is refused with
// app_stopped; a domain change is kept and refused only when it is
// deployed; while a restore runs, the gateway leaves the workloads it
// started alone, and puts them back to 0 after.
func TestStoppedAppInstallerWork(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	if code, _, raw := h.control(t, h.operator, h.id, "stop"); code != http.StatusNoContent {
		t.Fatalf("stop: %d %s", code, raw)
	}

	// Upgrade.
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps/"+h.id+"/upgrade", map[string]any{})
	if code != http.StatusConflict || m["reason"] != ReasonAppStopped || !strings.Contains(raw, "chat is stopped. Start it first, then upgrade it.") {
		t.Fatalf("upgrade: %d %s", code, raw)
	}

	// Domain change: kept for the next deploy, which waits for a start.
	code, m, raw = h.do(t, h.operator, "PUT", "/api/apps/"+h.id+"/extra-hosts", map[string]any{"extra_hosts": []string{"chat.acme.org"}})
	if code != http.StatusOK || m["state"] != "stopped" {
		t.Fatalf("domains: %d %s", code, raw)
	}
	if code, m, _ := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "add", "app": h.id}); code != http.StatusConflict || m["reason"] != ReasonAppStopped {
		t.Fatalf("deploy of the domains: %d %v", code, m)
	}
	if a := h.app(t); a.State != "stopped" || !slices.Equal(h.cluster.replicas("app-chat"), []int32{0, 0}) {
		t.Fatalf("after the domain change: %s %v", a.State, h.cluster.replicas("app-chat"))
	}

	// Restore: the agent starts the app's database for it.
	restore := map[string]any{"kind": "backup", "action": "restore", "set": map[string]string{"item": "app:" + h.id + "/cache", "snapshot": strings.Repeat("d", 64)}}
	code, m, raw = h.do(t, h.operator, "POST", "/api/installs", restore)
	if code >= 300 {
		t.Fatalf("restore: %d %s", code, raw)
	}
	reqID := m["id"].(string)
	if err := h.cluster.Scale(ctx, "app-chat", h.id, "StatefulSet", "chat-d-cache", 1); err != nil {
		t.Fatal(err)
	}
	h.g.SleepTick(ctx)
	if got := h.cluster.replicas("app-chat"); !slices.Equal(got, []int32{0, 1}) {
		t.Fatalf("the gateway stopped a restore's database: %v", got)
	}
	if a := h.app(t); a.State != "stopped" {
		t.Fatalf("during the restore: %s", a.State)
	}
	if r, ok, err := h.g.NextInstall(ctx, "hatchyard-agent", 0); err != nil || !ok || r.ID != reqID {
		t.Fatalf("hand out: %v %v %v", r.ID, ok, err)
	}
	if _, err := h.g.ReportInstall(ctx, "hatchyard-agent", reqID, InstallUpdate{State: "done"}); err != nil {
		t.Fatal(err)
	}
	h.g.SleepTick(ctx)
	if got := h.cluster.replicas("app-chat"); !slices.Equal(got, []int32{0, 0}) {
		t.Fatalf("after the restore: %v", got)
	}
}
