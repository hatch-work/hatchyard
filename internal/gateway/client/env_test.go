package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// envCall is one request the fake gateway saw.
type envCall struct {
	method, path, rawPath, component string
	body                             map[string]json.RawMessage
}

// envGateway answers every request with status and answer, and records it.
func envGateway(t *testing.T, status int, answer string) (*client.Client, *envCall) {
	t.Helper()
	got := &envCall{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*got = envCall{method: r.Method, path: r.URL.Path, rawPath: r.URL.EscapedPath(), component: r.URL.Query().Get("component")}
		if b, _ := io.ReadAll(r.Body); len(b) > 0 {
			if err := json.Unmarshal(b, &got.body); err != nil {
				t.Errorf("body: %v", err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	return client.New(srv.URL, "op"), got
}

const envAnswer = `{"app":"a/b","component":"web","vars":[{"name":"SITE_TITLE","secret":false,"value":"Hi","has_value":true,"set_by":"ana"},{"name":"STRIPE_SECRET_KEY","secret":true,"has_value":true}],"reserved":["DATABASE_URL"],"saved_version":8,"written_version":8,"restarted_version":7,"read_ok":true,"state":"ok"}`

// Each environment method calls its route with the app and component
// escaped, sends its body, and reads the answer.
func TestClientEnvRoutes(t *testing.T) {
	ctx := context.Background()
	const app, comp = "a/b", "web site&x"
	check := func(name string, got *envCall, method, rawPath string) {
		t.Helper()
		if got.method != method || got.rawPath != rawPath || got.component != comp {
			t.Fatalf("%s: %s %s component %q", name, got.method, got.rawPath, got.component)
		}
	}

	c, got := envGateway(t, http.StatusOK, envAnswer)
	env, err := c.AppEnv(ctx, app, comp)
	check("read", got, http.MethodGet, "/api/apps/a%2Fb/env")
	if err != nil || env.SavedVersion != 8 || env.RestartedVersion != 7 || len(env.Vars) != 2 || env.Vars[0].Value != "Hi" ||
		!env.Vars[1].Secret || env.Vars[1].Value != "" || env.Reserved[0] != "DATABASE_URL" || env.State != gateway.EnvStateOK {
		t.Fatalf("read: %+v %v", env, err)
	}

	val, yes := "v", true
	p := gateway.EnvPatch{BaseVersion: 8, Set: map[string]gateway.EnvChange{"API_TOKEN": {Value: &val, Secret: &yes}, "NOTE": {Secret: new(bool)}},
		Remove: []string{"OLD"}, Note: "n", RequestedBy: "ana@example.com"}
	if _, err := c.PatchAppEnv(ctx, app, comp, p); err != nil {
		t.Fatal(err)
	}
	check("patch", got, http.MethodPatch, "/api/apps/a%2Fb/env")
	if string(got.body["base_version"]) != "8" || string(got.body["remove"]) != `["OLD"]` || string(got.body["requested_by"]) != `"ana@example.com"` {
		t.Fatalf("patch body: %s", got.body)
	}
	var set map[string]map[string]json.RawMessage
	if err := json.Unmarshal(got.body["set"], &set); err != nil || string(set["API_TOKEN"]["value"]) != `"v"` || string(set["API_TOKEN"]["secret"]) != "true" ||
		set["NOTE"]["value"] != nil || string(set["NOTE"]["secret"]) != "false" {
		t.Fatalf("patch set: %s %v", got.body["set"], err)
	}

	if _, err := c.UseAppEnvVersion(ctx, app, comp, 5, "ana@example.com"); err != nil {
		t.Fatal(err)
	}
	check("use", got, http.MethodPost, "/api/apps/a%2Fb/env/use")
	if string(got.body["version"]) != "5" || string(got.body["requested_by"]) != `"ana@example.com"` {
		t.Fatalf("use body: %s", got.body)
	}

	if err := c.WireAppEnv(ctx, app, comp, "ana@example.com"); err != nil {
		t.Fatal(err)
	}
	check("wire", got, http.MethodPost, "/api/apps/a%2Fb/env/wire")
	if string(got.body["requested_by"]) != `"ana@example.com"` {
		t.Fatalf("wire body: %s", got.body)
	}

	c, got = envGateway(t, http.StatusOK, `[{"version":8,"created_by":"ana","note":"n","added":["A"],"changed":["B"],"removed":["C"]},{"version":7}]`)
	vs, err := c.AppEnvVersions(ctx, app, comp)
	check("versions", got, http.MethodGet, "/api/apps/a%2Fb/env/versions")
	if err != nil || len(vs) != 2 || vs[0].Version != 8 || vs[0].Added[0] != "A" || vs[0].Changed[0] != "B" || vs[0].Removed[0] != "C" {
		t.Fatalf("versions: %+v %v", vs, err)
	}
}

// PutTeamSettings and GetTeamSettings use /api/team-settings with the
// whole settings.
func TestClientTeamSettings(t *testing.T) {
	ctx := context.Background()
	c, got := envGateway(t, http.StatusOK, `{"version":3,"content_hash":"ab","settings":{"ai_secret_values":true}}`)
	out, err := c.PutTeamSettings(ctx, gateway.TeamSettings{Version: 3, ContentHash: "ab", Settings: map[string]bool{gateway.TeamSettingAISecretValues: true}})
	if err != nil || got.method != http.MethodPut || got.path != "/api/team-settings" || string(got.body["version"]) != "3" ||
		string(got.body["content_hash"]) != `"ab"` || string(got.body["settings"]) != `{"ai_secret_values":true}` || !out.Settings[gateway.TeamSettingAISecretValues] {
		t.Fatalf("put: %+v %v %s", out, err, got.body)
	}
	out, err = c.GetTeamSettings(ctx)
	if err != nil || got.method != http.MethodGet || got.path != "/api/team-settings" || out.Version != 3 {
		t.Fatalf("get: %+v %v", out, err)
	}
}

// A stale answer carries the version the gateway has; it is a conflict
// too. Another 409, and a 409 with no version, are not stale.
func TestClientStaleHave(t *testing.T) {
	ctx := context.Background()
	c, _ := envGateway(t, http.StatusConflict, `{"error":"stale","have":9}`)
	_, err := c.PatchAppEnv(ctx, "a", "web", gateway.EnvPatch{BaseVersion: 5})
	if have, ok := client.StaleHave(err); !ok || have != 9 || !errors.Is(err, client.ErrConflict) || client.StatusCode(err) != http.StatusConflict {
		t.Fatalf("stale: %d %v %v", have, ok, err)
	}
	if _, err := c.PutTeamSettings(ctx, gateway.TeamSettings{Version: 1}); err == nil {
		t.Fatal("team settings: no error")
	} else if have, ok := client.StaleHave(err); !ok || have != 9 {
		t.Fatalf("team settings stale: %d %v", have, ok)
	}
	for _, body := range []string{`{"error":"stale"}`, `{"error":"busy","reason":"busy"}`, `not json`} {
		c, _ := envGateway(t, http.StatusConflict, body)
		_, err := c.AppEnv(ctx, "a", "web")
		if _, ok := client.StaleHave(err); ok || !errors.Is(err, client.ErrConflict) {
			t.Fatalf("%s: %v", body, err)
		}
	}
	if _, ok := client.StaleHave(errors.New("x")); ok {
		t.Fatal("plain error is stale")
	}
}

// A refusal's sentence is the error's text, with its status.
func TestClientEnvRefusal(t *testing.T) {
	const msg = "STRIPE_SECRET_KEY is a secret; turning it plain needs a new value."
	c, _ := envGateway(t, http.StatusBadRequest, `{"error":"`+msg+`"}`)
	_, err := c.PatchAppEnv(context.Background(), "a", "web", gateway.EnvPatch{})
	if err == nil || err.Error() != msg || client.StatusCode(err) != http.StatusBadRequest {
		t.Fatalf("refusal: %v", err)
	}
	c, _ = envGateway(t, http.StatusNotFound, `{"error":"no such route"}`)
	if _, err := c.GetTeamSettings(context.Background()); !errors.Is(err, client.ErrNotFound) || !strings.Contains(err.Error(), "no such route") {
		t.Fatalf("404: %v", err)
	}
}
