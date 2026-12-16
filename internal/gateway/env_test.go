package gateway

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// envSecretValue is a secret value no answer, record or log may hold.
const envSecretValue = "sk_live_env-secret-value-0123456789"

// envHarness is the website install acme (built part web) with the env
// tools, and a client with the console's operator key.
type envHarness struct {
	appsHarness
	f  *fakeForge
	id string
	c  envAPI
}

func newEnvHarness(t *testing.T) envHarness {
	t.Helper()
	h, f, _ := siteHarness(t)
	if err := h.g.RegisterBundle(context.Background(), EnvBundle(h.g)); err != nil {
		t.Fatal(err)
	}
	a, err := h.g.AppByName(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	return envHarness{appsHarness: h, f: f, id: a.ID, c: envAPI{url: h.srv.URL, key: h.operator}}
}

func strp(s string) *string { return &s }
func boolp(b bool) *bool    { return &b }

// agentWrites plays the agent once: every pending component is written
// with the saved version's values, as the agent's narrow write does.
func (h envHarness) agentWrites(t *testing.T, readOK bool) map[string]string {
	t.Helper()
	ac := h.api(h.agent)
	ctx := context.Background()
	work, err := ac.EnvWork(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	for _, it := range work.Items {
		if it.SavedVersion == it.WrittenVersion {
			continue
		}
		v, err := ac.AppEnvValues(ctx, it.App, it.Component, it.SavedVersion)
		if err != nil {
			t.Fatal(err)
		}
		key, _ := hex.DecodeString(work.MACKey)
		if model.EnvMAC(key, v.Vars) != v.MAC {
			t.Fatal("the values do not match their mac")
		}
		got = v.Vars
		if err := ac.ReportAppEnv(ctx, it.App, model.EnvReport{Component: it.Component, WrittenVersion: v.Version, MAC: v.MAC, ReadOK: readOK}); err != nil {
			t.Fatal(err)
		}
	}
	return got
}

// A save is a new version; plain values are shown, secret ones never;
// names with secret words are secret by default; a save from an older
// version is refused as stale with the version there is.
func TestEnvSaveReadAndStale(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	env, err := h.c.AppEnv(ctx, h.id, "")
	if err != nil || env.Component != "web" || env.SavedVersion != 0 || len(env.Vars) != 0 || env.State != model.EnvStateOK {
		t.Fatalf("empty: %+v %v", env, err)
	}
	env, err = h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{BaseVersion: 0, Set: map[string]model.EnvChange{
		"SITE_TITLE":        {Value: strp("Acme")},
		"STRIPE_SECRET_KEY": {Value: strp(envSecretValue)},
		"LATER_TOKEN":       {},
	}, RequestedBy: "console:ana@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(env)
	noValue(t, "the save's answer", string(raw), envSecretValue)
	if env.SavedVersion != 1 || len(env.Vars) != 3 || env.State != model.EnvStateWriting {
		t.Fatalf("saved: %s", raw)
	}
	byName := map[string]model.EnvVar{}
	for _, v := range env.Vars {
		byName[v.Name] = v
	}
	if v := byName["SITE_TITLE"]; v.Secret || v.Value != "Acme" || !v.HasValue || v.SetBy != "console:ana@example.com" {
		t.Fatalf("plain: %+v", v)
	}
	if v := byName["STRIPE_SECRET_KEY"]; !v.Secret || v.Value != "" || !v.HasValue {
		t.Fatalf("secret: %+v", v)
	}
	if v := byName["LATER_TOKEN"]; !v.Secret || v.HasValue {
		t.Fatalf("named secret: %+v", v)
	}

	_, err = h.c.PatchAppEnv(ctx, h.id, "web", model.EnvPatch{BaseVersion: 0, Set: map[string]model.EnvChange{"A": {Value: strp("1")}}})
	if have, stale := staleHave(err); !stale || have != 1 {
		t.Fatalf("stale: %v", err)
	}

	// A secret with no value keeps its old one; turning it plain needs one.
	if _, err := h.c.PatchAppEnv(ctx, h.id, "web", model.EnvPatch{BaseVersion: 1, Set: map[string]model.EnvChange{"STRIPE_SECRET_KEY": {Secret: boolp(false)}}}); err == nil ||
		!strings.Contains(err.Error(), "STRIPE_SECRET_KEY is secret; to make it plain, give its value too") {
		t.Fatalf("secret to plain: %v", err)
	}
	env, err = h.c.PatchAppEnv(ctx, h.id, "web", model.EnvPatch{BaseVersion: 1, Set: map[string]model.EnvChange{"SITE_TITLE": {Value: strp("Acme Inc")}}, Remove: []string{"LATER_TOKEN"}, Note: "rename"})
	if err != nil || env.SavedVersion != 2 || len(env.Vars) != 2 {
		t.Fatalf("second save: %+v %v", env, err)
	}
	if vals := h.agentWrites(t, true); vals["STRIPE_SECRET_KEY"] != envSecretValue || vals["SITE_TITLE"] != "Acme Inc" || len(vals) != 2 {
		t.Fatalf("the agent got %d values", len(vals))
	}
	versions, err := h.c.AppEnvVersions(ctx, h.id, "web")
	if err != nil || len(versions) != 2 || versions[0].Version != 2 || versions[0].Note != "rename" ||
		strings.Join(versions[0].Changed, ",") != "SITE_TITLE" || strings.Join(versions[0].Removed, ",") != "LATER_TOKEN" ||
		strings.Join(versions[1].Added, ",") != "LATER_TOKEN,SITE_TITLE,STRIPE_SECRET_KEY" {
		t.Fatalf("versions: %+v %v", versions, err)
	}

	// Using version 1 again is version 3, with version 1's set.
	env, err = h.c.UseAppEnvVersion(ctx, h.id, "web", 1, "console:ana@example.com")
	if err != nil || env.SavedVersion != 3 || len(env.Vars) != 3 {
		t.Fatalf("use: %+v %v", env, err)
	}
	if vals := h.agentWrites(t, true); vals["SITE_TITLE"] != "Acme" {
		t.Fatalf("used: %v", vals["SITE_TITLE"])
	}

	// Nothing a person or the audit can read holds the secret value.
	for _, c := range h.audited(t, EnvSetTool) {
		noValue(t, "an audit row", c.ArgsSummary, envSecretValue, "Acme Inc")
	}
	calls := h.audited(t, EnvSetTool)
	if len(calls) != 3 || !strings.Contains(calls[len(calls)-1].ArgsSummary, "STRIPE_SECRET_KEY") {
		t.Fatalf("audited %d", len(calls))
	}
}

// Names: the shared rules, Hatchyard's own names, and the names the
// template's plan wires into <component>-env, each refused with a
// sentence naming the variable.
func TestEnvNameAndValueRules(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	for name, want := range map[string]string{
		"path":          "path is set by Hatchyard",
		"hatchyard_x":   "starts with HATCHYARD_",
		"1ABC":          "can't be a name",
		"PATH":          "PATH is set by Hatchyard",
		"HATCHYARD_X":   "starts with HATCHYARD_",
		"KUBERNETES_SH": "starts with KUBERNETES_",
	} {
		_, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{name: {Value: strp("v")}}})
		if err == nil || envStatus(err) != http.StatusBadRequest || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, c := range []struct {
		value string
		want  string
	}{{strings.Repeat("x", model.EnvMaxValueBytes+1), "BIG's value is too long"}, {"a\x00b", "BIG's value holds characters"}} {
		_, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{"BIG": {Value: strp(c.value)}}})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("value: %v", err)
		}
	}
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{"PLAIN": {}}}); err == nil || !strings.Contains(err.Error(), "Give PLAIN a value") {
		t.Fatalf("plain with no value: %v", err)
	}
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Remove: []string{"NOPE"}}); err == nil || !strings.Contains(err.Error(), "NOPE isn't set") {
		t.Fatalf("remove missing: %v", err)
	}
	if _, err := h.c.PatchAppEnv(ctx, h.id, "api", model.EnvPatch{Set: map[string]model.EnvChange{"A": {Value: strp("1")}}}); err == nil || !strings.Contains(err.Error(), "no built part called") {
		t.Fatalf("unknown part: %v", err)
	}

	// The plan's own names: web-app-postgres wires DATABASE_URL into its
	// built part's Secret.
	tmpl, err := h.g.template("web-app-postgres")
	if err != nil {
		t.Fatal(err)
	}
	comp := tmpl.BuiltComponents()[0].Name
	tg, err := h.g.envAppTarget(App{ID: strings.Repeat("e", 32), Name: "shop", Template: "web-app-postgres", State: "running"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if tg.component != comp || !strings.Contains(strings.Join(tg.reserved, " "), "DATABASE_URL") || !strings.Contains(strings.Join(tg.reserved, " "), "PATH") {
		t.Fatalf("reserved: %s %v", tg.component, tg.reserved)
	}
	if p := model.EnvNameProblem("DATABASE_URL", tg.reserved); !strings.Contains(p, "DATABASE_URL is set by Hatchyard") {
		t.Fatalf("problem %q", p)
	}
}

// A version's sealed set opens only for its own app, component and
// version: a row copied to another app or version does not open.
func TestEnvSealedBlobIsBound(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{"API_TOKEN": {Value: strp(envSecretValue)}}}); err != nil {
		t.Fatal(err)
	}
	v, err := h.g.store.GetEnvVersion(h.id, "web", 1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(v.Sealed), envSecretValue) || strings.Contains(v.NamesJSON, envSecretValue) {
		t.Fatal("the value is stored in clear")
	}
	if _, _, err := h.g.openEnv(v); err != nil {
		t.Fatalf("own row: %v", err)
	}
	moved := v
	moved.App = strings.Repeat("f", 32)
	if _, _, err := h.g.openEnv(moved); err == nil {
		t.Fatal("a blob moved to another app opened")
	}
	moved = v
	moved.Version = 2
	if _, _, err := h.g.openEnv(moved); err == nil {
		t.Fatal("a blob moved to another version opened")
	}
	moved = v
	moved.Component = "api"
	if _, _, err := h.g.openEnv(moved); err == nil {
		t.Fatal("a blob moved to another part opened")
	}
}

// The mac is keyed: another master key gives another mac for the same
// set, and order does not matter.
func TestEnvMACIsKeyed(t *testing.T) {
	set := map[string]string{"A": "1", "B": "2"}
	g1, g2 := gatewayWithSecrets(t), newTestGateway(t)
	sec, err := NewSecrets(g2.store, testKey(9))
	if err != nil {
		t.Fatal(err)
	}
	m1 := model.EnvMAC(g1.secrets.envMACKey, set)
	if m1 == model.EnvMAC(sec.envMACKey, set) {
		t.Fatal("two master keys gave the same mac")
	}
	if m1 != model.EnvMAC(g1.secrets.envMACKey, map[string]string{"B": "2", "A": "1"}) {
		t.Fatal("the mac depends on order")
	}
	if m1 == model.EnvMAC(g1.secrets.envMACKey, map[string]string{"A": "12", "B": ""}) {
		t.Fatal("moving bytes between values keeps the mac")
	}
}

// The audit and the tool-call records of env.set keep names and flags,
// never a value, plain or secret: observers read them.
func TestEnvSetRedaction(t *testing.T) {
	args := json.RawMessage(`{"app":"acme","base_version":0,"set":{` +
		`"DATABASE_URL":{"value":"postgres://db/x","secret":true},` +
		`"SITE_TITLE":{"value":"Acme","secret":false},` +
		`"SOMETHING":{"value":"maybe-secret"},` +
		`"LATER_TOKEN":{}},"remove":["OLD"]}`)
	got := SummarizeCall(EnvSetTool, args)
	for _, v := range []string{"postgres://db/x", "maybe-secret", "Acme"} {
		if strings.Contains(got, v) {
			t.Fatalf("%s kept: %s", v, got)
		}
	}
	for _, want := range []string{`"DATABASE_URL":{"kind":"secret","value":"[redacted]"}`, `"SITE_TITLE":{"kind":"plain","value":"[redacted]"}`, `"LATER_TOKEN":{}`, `"OLD"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary lacks %s: %s", want, got)
		}
	}
	for _, w := range []string{"dsn", "private", "credential"} {
		if !secretKey("my_"+w) || !model.IsSecretName("MY_"+strings.ToUpper(w)) {
			t.Fatalf("%s is not a secret word", w)
		}
	}
}

// Over MCP: with the team setting off (the default), a secret value is
// refused with the team's sentence, a secret's name alone and plain
// values are taken; turned on, secret values are taken and never shown
// or recorded. env:read lists but cannot set.
func TestEnvMCPSecretValues(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	reader := appsSession(t, h.appsHarness, "env:read")
	if text, isErr := callText(t, reader, EnvSetTool, map[string]any{"app": "acme", "base_version": 0, "set": map[string]any{"A": map[string]any{"value": "1"}}}); !isErr || !strings.Contains(text, "no grant") {
		t.Fatalf("read sets: %s", text)
	}
	ai := appsSession(t, h.appsHarness, "env:write")
	text, isErr := callText(t, ai, EnvSetTool, map[string]any{"app": "acme", "base_version": 0, "set": map[string]any{"OPENAI_API_KEY": map[string]any{"value": envSecretValue}}})
	if !isErr || text != EnvAISecretRefusal {
		t.Fatalf("secret value with the setting off: %q", text)
	}
	text, isErr = callText(t, ai, EnvSetTool, map[string]any{"app": "acme", "base_version": 0, "set": map[string]any{"OPENAI_API_KEY": map[string]any{}, "SITE_TITLE": map[string]any{"value": "Acme"}}})
	if isErr || !strings.Contains(text, "Saved as version 1") || !strings.Contains(text, "apps.restart") {
		t.Fatalf("name only: %s", text)
	}
	text, _ = callText(t, ai, EnvListTool, map[string]any{"app": "acme"})
	if !strings.Contains(text, `"name":"OPENAI_API_KEY","secret":true,"has_value":false`) || !strings.Contains(text, `"value":"Acme"`) || !strings.Contains(text, `"set_by":"mcp:`) {
		t.Fatalf("list: %s", text)
	}

	if _, err := h.c.PutTeamSettings(ctx, model.TeamSettings{Version: 1, ContentHash: "h1", Settings: map[string]bool{model.TeamSettingAISecretValues: true}}); err != nil {
		t.Fatal(err)
	}
	text, isErr = callText(t, ai, EnvSetTool, map[string]any{"app": "acme", "base_version": 1, "set": map[string]any{"OPENAI_API_KEY": map[string]any{"value": envSecretValue}}})
	if isErr {
		t.Fatalf("secret value with the setting on: %s", text)
	}
	noValue(t, "env.set's answer", text, envSecretValue)
	text, _ = callText(t, ai, EnvListTool, map[string]any{"app": "acme"})
	noValue(t, "env.list", text, envSecretValue)
	calls, err := h.g.Calls(ctx, CallFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		noValue(t, "a tool-call record", c.ArgsSummary+c.Error, envSecretValue)
	}
}

// The team's settings: defaults (deny) until the console sends them; a
// version only goes up; the same version and content is a no-op; other
// content at the same version or an older one is stale; unknown keys and
// non-operator keys are refused.
func TestTeamSettingsVersioning(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	s, err := h.c.GetTeamSettings(ctx)
	if err != nil || s.Version != 0 || s.Settings[model.TeamSettingAISecretValues] {
		t.Fatalf("defaults: %+v %v", s, err)
	}
	on := map[string]bool{model.TeamSettingAISecretValues: true}
	if s, err = h.c.PutTeamSettings(ctx, model.TeamSettings{Version: 2, ContentHash: "h2", Settings: on}); err != nil || s.Version != 2 || !s.Settings[model.TeamSettingAISecretValues] {
		t.Fatalf("put: %+v %v", s, err)
	}
	before := len(h.audited(t, teamSettingsAudit))
	if s, err = h.c.PutTeamSettings(ctx, model.TeamSettings{Version: 2, ContentHash: "h2", Settings: on}); err != nil || s.Version != 2 {
		t.Fatalf("same again: %+v %v", s, err)
	}
	if after := len(h.audited(t, teamSettingsAudit)); after != before {
		t.Fatal("the same settings were saved again")
	}
	for _, v := range []model.TeamSettings{{Version: 2, ContentHash: "other", Settings: map[string]bool{}}, {Version: 1, ContentHash: "h1", Settings: on}} {
		_, err := h.c.PutTeamSettings(ctx, v)
		if have, stale := staleHave(err); !stale || have != 2 {
			t.Fatalf("stale %d: %v", v.Version, err)
		}
	}
	if _, err := h.c.PutTeamSettings(ctx, model.TeamSettings{Version: 3, ContentHash: "h3", Settings: map[string]bool{"anything": true}}); envStatus(err) != http.StatusBadRequest {
		t.Fatalf("unknown key: %v", err)
	}
	if s, err = h.c.PutTeamSettings(ctx, model.TeamSettings{Version: 3, ContentHash: "h3", Settings: map[string]bool{}}); err != nil || s.Settings[model.TeamSettingAISecretValues] {
		t.Fatalf("back to the default: %+v %v", s, err)
	}
	observer, _, err := h.g.CreateKey(ctx, "console-overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := h.do(t, observer, "PUT", "/api/team-settings", map[string]any{"version": 4, "content_hash": "x", "settings": map[string]bool{}}); code != http.StatusForbidden {
		t.Fatalf("observer put: %d", code)
	}
	if code, _, _ := h.do(t, observer, "GET", "/api/team-settings", nil); code != http.StatusForbidden {
		t.Fatalf("observer get: %d", code)
	}
}

// An observer key reads names, never a value; the agent's routes refuse
// every key but the agent's.
func TestEnvKeysAndRoutes(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{"SITE_TITLE": {Value: strp("plain-but-private")}}}); err != nil {
		t.Fatal(err)
	}
	observer, _, err := h.g.CreateKey(ctx, "console-overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	code, _, raw := h.do(t, observer, "GET", "/api/apps/"+h.id+"/env", nil)
	if code != http.StatusOK || !strings.Contains(raw, "SITE_TITLE") || strings.Contains(raw, "plain-but-private") {
		t.Fatalf("observer read: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, observer, "PATCH", "/api/apps/"+h.id+"/env", map[string]any{"base_version": 1}); code != http.StatusForbidden {
		t.Fatalf("observer patch: %d", code)
	}
	for _, p := range []string{"/api/env/work", "/api/apps/" + h.id + "/env/values?component=web&version=1"} {
		if code, _, raw := h.do(t, h.operator, "GET", p, nil); code != http.StatusForbidden || strings.Contains(raw, "plain-but-private") {
			t.Fatalf("operator on %s: %d %s", p, code, raw)
		}
	}
}

// commitsOf is the fake forge's commits so far, and the deploy file.
func (h envHarness) commitsOf(file string) (int, string) {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	return h.f.commits, string(h.f.files["yard/site"][file])
}

// A save never commits to the deploy files, from the console or an AI:
// a new install loads the Secret already (optional), and the app takes
// the values at its next restart. A restart records the version it used.
func TestEnvSaveNeverCommits(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	const file = "deploy/rollout.yaml"
	before, content := h.commitsOf(file)
	if !regexp.MustCompile(`name: web-vars\n\s+optional: true\n`).MatchString(content) {
		t.Fatalf("a new install's deploy file: %s", content)
	}
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{"SITE_TITLE": {Value: strp("Acme")}}}); err != nil {
		t.Fatal(err)
	}
	ai := appsSession(t, h.appsHarness, "env:write")
	if text, isErr := callText(t, ai, EnvSetTool, map[string]any{"app": "acme", "base_version": 1, "set": map[string]any{"REGION": map[string]any{"value": "eu"}}}); isErr {
		t.Fatal(text)
	}
	if _, err := h.c.UseAppEnvVersion(ctx, h.id, "", 1, "console:ana@example.com"); err != nil {
		t.Fatal(err)
	}
	h.agentWrites(t, true)
	after, content2 := h.commitsOf(file)
	if after != before || content2 != content {
		t.Fatalf("a save committed %d times", after-before)
	}
	env, _ := h.c.AppEnv(ctx, h.id, "")
	if env.State != model.EnvStateOK || !env.ReadOK || env.WrittenVersion != 3 {
		t.Fatalf("state: %+v", env)
	}
	h.g.noteRestart(ctx, App{ID: h.id}, h.g.envWrittenNow(ctx, App{ID: h.id}))
	if env, _ := h.c.AppEnv(ctx, h.id, ""); env.RestartedVersion != 3 {
		t.Fatalf("restarted %d", env.RestartedVersion)
	}
}

// An older install's deploy file has no line for the Secret: its
// environment reads "not read" with what to do, and the line is added
// only when a person asks, optional true, and only once.
func TestEnvWireOnlyOnRequest(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	const file = "deploy/rollout.yaml"
	old := "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\nmetadata:\n  name: acme\nspec:\n  template:\n    spec:\n      containers:\n        # the site\n        - name: web\n          image: x\n          envFrom:\n            - secretRef:\n                name: web-env\n                optional: true\n"
	h.f.mu.Lock()
	h.f.files["yard/site"][file] = []byte(old)
	h.f.mu.Unlock()
	before, _ := h.commitsOf(file)
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{"SITE_TITLE": {Value: strp("Acme")}}}); err != nil {
		t.Fatal(err)
	}
	h.agentWrites(t, false)
	env, _ := h.c.AppEnv(ctx, h.id, "")
	if env.State != model.EnvStateNotRead || env.ReadOK || !strings.Contains(env.Problem, EnvWireNotice) {
		t.Fatalf("not read: %+v", env)
	}
	if n, _ := h.commitsOf(file); n != before {
		t.Fatal("the save committed")
	}
	var out struct {
		Changed bool   `json:"changed"`
		Message string `json:"message"`
	}
	if err := h.c.call(http.MethodPost, envAPIPath(h.id, "", "/wire"), map[string]any{"requested_by": "console:ana@example.com"}, &out); err != nil {
		t.Fatal(err)
	}
	n, wired := h.commitsOf(file)
	if !out.Changed || !strings.Contains(out.Message, EnvWireNotice) || n != before+1 {
		t.Fatalf("wire: %+v, %d commits", out, n-before)
	}
	want := strings.Replace(old, "          envFrom:\n", "          envFrom:\n            - secretRef:\n                name: web-vars\n                optional: true\n", 1)
	if wired != want {
		t.Fatalf("wired file:\n%s\nwant:\n%s", wired, want)
	}
	if err := h.c.call(http.MethodPost, envAPIPath(h.id, "", "/wire"), map[string]any{}, &out); err != nil || out.Changed {
		t.Fatalf("again: %+v %v", out, err)
	}
	if n2, _ := h.commitsOf(file); n2 != n {
		t.Fatal("a wired file was committed again")
	}
	if calls := h.audited(t, envWireAudit); len(calls) != 1 {
		t.Fatalf("wire audited %d", len(calls))
	}
	// Wired, the pods are on their way to loading it.
	if env, _ := h.c.AppEnv(ctx, h.id, ""); env.State != model.EnvStateWriting {
		t.Fatalf("after the wire: %s", env.State)
	}
}

// env.use refuses a version with a name that is reserved now.
func TestEnvUseChecksReservedNames(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{"SITE_TITLE": {Value: strp("Acme")}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{BaseVersion: 1, Set: map[string]model.EnvChange{"REGION": {Value: strp("eu")}}}); err != nil {
		t.Fatal(err)
	}
	// Version 3 holds a name that is reserved now (as one the template's
	// plan took after it was saved): it is saved as such directly.
	tg, err := h.g.envTargetOf(ctx, h.id, "")
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]envEntry{"PATH": {Value: "/x", HasValue: true}}
	names := envNames{Vars: map[string]envName{"PATH": {Value: "/x", HasValue: true}}}
	if _, err := h.g.saveEnv(asOperator(ctx), envChanger{key: "ops", by: "ops"}, tg, 2, set, names, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{BaseVersion: 3, Remove: []string{"PATH"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.c.UseAppEnvVersion(ctx, h.id, "", 3, "console:ana@example.com"); envStatus(err) != http.StatusBadRequest ||
		!strings.Contains(err.Error(), "Version 3 can't be used again") || !strings.Contains(err.Error(), "PATH is set by Hatchyard") {
		t.Fatalf("reserved: %v", err)
	}
	if _, err := h.c.UseAppEnvVersion(ctx, h.id, "", 1, "console:ana@example.com"); err != nil {
		t.Fatalf("a clean version: %v", err)
	}
}

// A change may set or remove at most EnvMaxVars names; a name removed
// twice counts once.
func TestEnvChangeSizeLimits(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	many := make([]string, model.EnvMaxVars+1)
	for i := range many {
		many[i] = fmt.Sprintf("N_%d", i)
	}
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Remove: many}); envStatus(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("too many removes: %v", err)
	}
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{"A": {Value: strp("1")}}}); err != nil {
		t.Fatal(err)
	}
	env, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{BaseVersion: 1, Set: map[string]model.EnvChange{"B": {Value: strp("2")}}, Remove: []string{"A", "A"}})
	if err != nil || len(env.Vars) != 1 {
		t.Fatalf("twice: %+v %v", env, err)
	}
}

// sites.publish warns, and never refuses, when a change takes the line
// away from a part with variables.
func TestPublishWarnsWhenTheSettingsLineGoes(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{"SITE_TITLE": {Value: strp("Acme")}}}); err != nil {
		t.Fatal(err)
	}
	bare := "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\nmetadata:\n  name: acme\nspec:\n  template:\n    spec:\n" +
		"      securityContext: { runAsNonRoot: true, seccompProfile: { type: RuntimeDefault } }\n" +
		"      containers:\n        - name: web\n          image: x\n" +
		"          securityContext: { allowPrivilegeEscalation: false, capabilities: { drop: [ALL] } }\n"
	pub := publisher(t, h.appsHarness)
	ans, text, isErr := publish(t, pub, map[string]any{"name": "acme", "files": map[string]any{"deploy/rollout.yaml": bare}})
	if isErr || len(ans.Warnings) != 1 || !strings.Contains(ans.Warnings[0], "web-vars") || !strings.Contains(ans.Message, "Add it under Environment") {
		t.Fatalf("publish: %s", text)
	}
	// With the line kept, no warning.
	wired, _, _, err := wireEnvFrom([]byte(bare), "web", "web-vars")
	if err != nil {
		t.Fatal(err)
	}
	ans, text, _ = publish(t, pub, map[string]any{"name": "acme", "files": map[string]any{"deploy/rollout.yaml": string(wired)}})
	if len(ans.Warnings) != 0 {
		t.Fatalf("kept line warned: %s", text)
	}
}

// envVarOf is the variable name in env.
func envVarOf(t *testing.T, env model.AppEnv, name string) model.EnvVar {
	t.Helper()
	for _, v := range env.Vars {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("%s is not in %+v", name, env.Vars)
	return model.EnvVar{}
}

// The console's flag rules: a flag sent is honoured, true or false; a new
// name with no flag takes its name's default; an existing one keeps its
// flag; secret to plain needs the value in the same change.
func TestEnvSecretFlagFromTheConsole(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	env, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{
		"API_KEY":     {Value: strp("public-key"), Secret: boolp(false)},
		"SITE_TITLE":  {Value: strp("Acme"), Secret: boolp(true)},
		"DB_PASSWORD": {Value: strp("p")},
		"REGION":      {Value: strp("eu")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if v := envVarOf(t, env, "API_KEY"); v.Secret || v.Value != "public-key" {
		t.Fatalf("secret false: %+v", v)
	}
	if v := envVarOf(t, env, "SITE_TITLE"); !v.Secret || v.Value != "" {
		t.Fatalf("secret true: %+v", v)
	}
	if !envVarOf(t, env, "DB_PASSWORD").Secret || envVarOf(t, env, "REGION").Secret {
		t.Fatal("a new name's default")
	}
	// No flag on existing names: kept, also against the name's default.
	env, err = h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{BaseVersion: 1, Set: map[string]model.EnvChange{
		"API_KEY": {Value: strp("public-key-2")}, "SITE_TITLE": {Value: strp("Acme 2")}}})
	if err != nil {
		t.Fatal(err)
	}
	if v := envVarOf(t, env, "API_KEY"); v.Secret || v.Value != "public-key-2" {
		t.Fatalf("kept plain: %+v", v)
	}
	if !envVarOf(t, env, "SITE_TITLE").Secret {
		t.Fatal("kept secret")
	}
	// Secret to plain: refused without a value, taken with one.
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{BaseVersion: 2, Set: map[string]model.EnvChange{"SITE_TITLE": {Secret: boolp(false)}}}); envStatus(err) != http.StatusBadRequest {
		t.Fatalf("to plain without a value: %v", err)
	}
	env, err = h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{BaseVersion: 2, Set: map[string]model.EnvChange{"SITE_TITLE": {Value: strp("Acme 3"), Secret: boolp(false)}}})
	if err != nil || envVarOf(t, env, "SITE_TITLE").Value != "Acme 3" {
		t.Fatalf("to plain with a value: %v", err)
	}
}

// Over MCP with the team setting off, no secret value gets in by a flag:
// a value for a secret-sounding name marked plain, a new value for an
// existing secret, and an existing secret turned plain are refused with
// the team's sentence. With the setting on, the console's rules apply.
func TestEnvMCPSecretFlagRules(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{"SITE_TITLE": {Value: strp("Acme"), Secret: boolp(true)}}}); err != nil {
		t.Fatal(err)
	}
	ai := appsSession(t, h.appsHarness, "env:write")
	set := func(set map[string]any) (string, bool) {
		return callText(t, ai, EnvSetTool, map[string]any{"app": "acme", "base_version": 1, "set": set})
	}
	for what, s := range map[string]map[string]any{
		"secret name marked plain":   {"OPENAI_API_KEY": map[string]any{"value": envSecretValue, "secret": false}},
		"existing secret, new value": {"SITE_TITLE": map[string]any{"value": envSecretValue}},
		"existing secret made plain": {"SITE_TITLE": map[string]any{"value": "Acme", "secret": false}},
		"existing secret, flag only": {"SITE_TITLE": map[string]any{"secret": false}},
		"plain name marked secret":   {"REGION": map[string]any{"value": envSecretValue, "secret": true}},
	} {
		if text, isErr := set(s); !isErr || text != EnvAISecretRefusal {
			t.Fatalf("%s: %s", what, text)
		}
	}
	if text, isErr := set(map[string]any{"REGION": map[string]any{"value": "eu"}}); isErr {
		t.Fatalf("a plain value: %s", text)
	}
	if _, err := h.c.PutTeamSettings(ctx, model.TeamSettings{Version: 1, ContentHash: "h1", Settings: map[string]bool{model.TeamSettingAISecretValues: true}}); err != nil {
		t.Fatal(err)
	}
	text, isErr := callText(t, ai, EnvSetTool, map[string]any{"app": "acme", "base_version": 2, "set": map[string]any{
		"API_KEY": map[string]any{"value": "public-key", "secret": false}, "SITE_TITLE": map[string]any{"value": "Acme 2", "secret": false}}})
	if isErr || !strings.Contains(text, `"name":"API_KEY","secret":false,"value":"public-key"`) || !strings.Contains(text, `"name":"SITE_TITLE","secret":false,"value":"Acme 2"`) {
		t.Fatalf("setting on: %s", text)
	}
}

// The set's size counts the whole saved set after the change, not one
// request; a request that writes a whole set at JSON's longest escape is
// not cut by the body cap.
func TestEnvSetSizeIsTheWholeSet(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	// \x01 is written \u0001: six bytes of body for each byte of value.
	big := strings.Repeat("\x01", model.EnvMaxValueBytes)
	first := map[string]model.EnvChange{}
	n := model.EnvMaxSetBytes/model.EnvMaxValueBytes - 1
	for i := range n {
		first[fmt.Sprintf("PART_%d", i)] = model.EnvChange{Value: strp(big), Secret: boolp(false)}
	}
	env, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: first})
	if err != nil || env.SavedVersion != 1 || len(env.Vars) != n {
		t.Fatalf("a near-full set in one request: %v", err)
	}
	more := map[string]model.EnvChange{"MORE_A": {Value: strp(big)}, "MORE_B": {Value: strp(big)}}
	_, err = h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{BaseVersion: 1, Set: more})
	if envStatus(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "together") {
		t.Fatalf("the set past its size over two saves: %v", err)
	}
	if model.EnvMaxPatchBody < 6*model.EnvMaxSetBytes || model.EnvMaxPatchBody <= MaxRequestBody {
		t.Fatalf("the PATCH body cap %d is too small", model.EnvMaxPatchBody)
	}
}

// The deploy-file edit inserts the entry into the container named for
// the component, in every workload, and leaves every other byte; another
// container is never taken for it, not even the only one.
func TestWireEnvFromEdits(t *testing.T) {
	two := "kind: Service\nmetadata:\n  name: s\n---\n# mine\nkind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n        - name: side\n          image: a   # keep\n        - name: web\n          image: b\n"
	out, found, changed, err := wireEnvFrom([]byte(two), "web", "web-vars")
	if err != nil || !found || !changed {
		t.Fatalf("%v %v %v", found, changed, err)
	}
	want := strings.Replace(two, "        - name: web\n", "        - name: web\n          envFrom:\n            - secretRef:\n                name: web-vars\n                optional: true\n", 1)
	if string(out) != want {
		t.Fatalf("edited:\n%s\nwant:\n%s", out, want)
	}
	if _, loads := componentLoads(out, "web", "web-vars"); !loads {
		t.Fatalf("not loading: %s", out)
	}
	if _, _, again, _ := wireEnvFrom(out, "web", "web-vars"); again {
		t.Fatal("a wired file changed again")
	}
	if _, found, _, _ := wireEnvFrom([]byte("kind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n        - name: site\n"), "web", "web-vars"); found {
		t.Fatal("took the only container though it is not the component's")
	}
	if _, _, _, err := wireEnvFrom([]byte("kind: [\n"), "web", "web-vars"); err == nil {
		t.Fatal("bad YAML was taken")
	}
	if _, _, _, err := wireEnvFrom([]byte("kind: Deployment\nspec:\n  template:\n    spec:\n      containers: [{name: web, image: x}]\n"), "web", "web-vars"); err == nil {
		t.Fatal("a one-line container was edited")
	}
	// No newline at the end, and the name not the first key.
	out, _, changed, err = wireEnvFrom([]byte("kind: Rollout\nspec:\n  template:\n    spec:\n      containers:\n      -   image: x\n          name: web"), "web", "web-vars")
	if err != nil || !changed {
		t.Fatalf("no newline: %v", err)
	}
	if _, loads := componentLoads(out, "web", "web-vars"); !loads {
		t.Fatalf("no newline: %s", out)
	}
}
