package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/buildargs"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// The jenkins pipeline's build args: only with the changes:report grant,
// only while the commit's change is building, and picked as the built-in
// builder picks them: a declared plain setting with its value, a declared
// secret named in the log only, an undeclared one not at all.
func TestBuildSettingsForPipeline(t *testing.T) {
	h := newEnvHarness(t)
	ctx := context.Background()
	for _, b := range []Bundle{ChangesBundle(h.g), ScansBundle(h.g)} {
		if err := h.g.RegisterBundle(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	a, err := h.g.GetApp(ctx, h.id)
	if err != nil {
		t.Fatal(err)
	}
	repo := h.g.changeAppRepo(a)
	if repo == "" {
		t.Fatal("the app has no repository")
	}
	value := "https://api.example.com/v1?a=1 $HOME `id` \"q\"\nnext"
	if _, err := h.c.PatchAppEnv(ctx, h.id, "", model.EnvPatch{Set: map[string]model.EnvChange{
		"API_URL":           {Value: strp(value)},
		"NOT_DECLARED":      {Value: strp("not-declared-value")},
		"STRIPE_SECRET_KEY": {Value: strp(envSecretValue)},
	}}); err != nil {
		t.Fatal(err)
	}
	ci, _, err := h.g.CreateKey(ctx, "ci", []string{model.ChangesReportGrant})
	if err != nil {
		t.Fatal(err)
	}
	reporter, _, err := h.g.CreateKey(ctx, "ci-scans", []string{"scans:report"})
	if err != nil {
		t.Fatal(err)
	}
	first, second := strings.Repeat("5", 40), strings.Repeat("6", 40)
	dockerfile := "FROM node:22 AS build\nARG API_URL STRIPE_SECRET_KEY\nRUN npm run build\nFROM nginx\n# ARG NOT_DECLARED\n"
	body := func(commit string) map[string]any {
		return map[string]any{"repo": repo, "commit": commit, "component": "", "dockerfile": dockerfile}
	}

	// No change yet: a 409 the pipeline asks again after.
	code, ans, raw := h.do(t, ci, "POST", BuildSettingsPath, body(first))
	if code != http.StatusConflict || ans["reason"] != ReasonNoChangeYet {
		t.Fatalf("before the change: %d %s", code, raw)
	}

	ch, err := h.g.OpenCodeChange(ctx, CodePush{Repo: repo, Commit: first, Ref: "refs/heads/main", PusherLogin: templates.GiteaAdmin, Push: true})
	if err != nil {
		t.Fatal(err)
	}
	if ch.State != model.ChangeBuilding {
		t.Fatalf("the change is %s, not building", ch.State)
	}

	// Keys without the grant, the operator's included, get nothing.
	for _, key := range []string{reporter, h.operator} {
		if code, _, raw := h.do(t, key, "POST", BuildSettingsPath, body(first)); code != http.StatusForbidden || strings.Contains(raw, "api.example.com") {
			t.Fatalf("a key without changes:report: %d %s", code, raw)
		}
	}
	if code, _, _ := h.do(t, "hy_not-a-key", "POST", BuildSettingsPath, body(first)); code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", code)
	}

	code, _, raw = h.do(t, ci, "POST", BuildSettingsPath, body(first))
	if code != http.StatusOK {
		t.Fatalf("building: %d %s", code, raw)
	}
	var got BuildSettingsAnswer
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Args) != 1 || got.Args[0] != (BuildArg{Name: "API_URL", Value: value}) {
		t.Fatalf("args %+v", got.Args)
	}
	wantLog := []string{buildargs.GivenWords([]string{"API_URL"}), buildargs.SecretWords("STRIPE_SECRET_KEY")}
	if strings.Join(got.Log, "\n") != strings.Join(wantLog, "\n") {
		t.Fatalf("log %q", got.Log)
	}
	noValue(t, "the pipeline's build settings", raw, envSecretValue)
	if strings.Contains(raw, "not-declared-value") {
		t.Fatal("an undeclared setting was sent")
	}

	// Bad requests.
	for name, b := range map[string]map[string]any{
		"repo":       {"repo": "../x", "commit": first},
		"commit":     {"repo": repo, "commit": "main"},
		"component":  {"repo": repo, "commit": first, "component": "Web!"},
		"dockerfile": {"repo": repo, "commit": first, "dockerfile": strings.Repeat("#", maxBuildDockerfile+1)},
	} {
		if code, _, raw := h.do(t, ci, "POST", BuildSettingsPath, b); code != http.StatusBadRequest {
			t.Fatalf("bad %s: %d %s", name, code, raw)
		}
	}

	// A newer push replaces the change: its build gets no settings and is
	// told why.
	if _, err := h.g.OpenCodeChange(ctx, CodePush{Repo: repo, Commit: second, Ref: "refs/heads/main", PusherLogin: templates.GiteaAdmin, Push: true}); err != nil {
		t.Fatal(err)
	}
	code, ans, raw = h.do(t, ci, "POST", BuildSettingsPath, body(first))
	if code != http.StatusConflict || ans["reason"] != ReasonReplaced || strings.Contains(raw, "api.example.com") {
		t.Fatalf("replaced: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, ci, "POST", BuildSettingsPath, body(second)); code != http.StatusOK {
		t.Fatalf("the newer commit: %d %s", code, raw)
	}
}
