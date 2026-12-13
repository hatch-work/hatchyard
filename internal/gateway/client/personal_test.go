package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// seen is one request the test gateway got.
type seen struct {
	Method, Path, Body string
}

// shapesGateway answers each "<method> <path>" with its status and body,
// and records what it got. Anything else is 404.
func shapesGateway(t *testing.T, answers map[string]struct {
	status int
	body   string
}) (*client.Client, func() []seen) {
	t.Helper()
	var (
		mu  sync.Mutex
		got []seen
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, seen{r.Method, r.URL.EscapedPath(), string(b)})
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer op" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		a, ok := answers[r.Method+" "+r.URL.EscapedPath()]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))
	t.Cleanup(srv.Close)
	return client.New(srv.URL, "op"), func() []seen {
		mu.Lock()
		defer mu.Unlock()
		return append([]seen(nil), got...)
	}
}

func jsonEqual(t *testing.T, got, want string) bool {
	t.Helper()
	var a, b any
	if err := json.Unmarshal([]byte(got), &a); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

type answer = struct {
	status int
	body   string
}

// The app calls use the shapes (an app's read is gateway.App, App)' exact paths, methods and bodies.
func TestPersonalSignInAppCalls(t *testing.T) {
	app := "/api/apps/" + logsAppID
	c, got := shapesGateway(t, map[string]answer{
		"PATCH " + app: {200, `{"id":"` + logsAppID + `","name":"chat","roles":{"dev@example.com":"admin"}}`},
		"GET " + app: {200, `{"id":"` + logsAppID + `","name":"chat","roles":{"dev@example.com":"admin"},
			"personal_signin":{"available":true,"state":"on","message":""},"signin_url":"https://chat.example.com/oauth/oidc/login"}`},
		"POST " + app + "/personal-signin": {202, `{"id":"` + logsAppID + `","name":"chat"}`},
	})
	ctx := context.Background()

	res, err := c.SetAppRoles(ctx, logsAppID, map[string]string{"dev@example.com": "admin", "con@example.com": "team"})
	if err != nil || res.App.ID != logsAppID || res.App.Roles["dev@example.com"] != "admin" {
		t.Fatalf("roles: %+v %v", res, err)
	}
	if s := got()[0]; s.Method != "PATCH" || s.Path != app || !jsonEqual(t, s.Body, `{"roles":{"dev@example.com":"admin","con@example.com":"team"}}`) {
		t.Fatalf("roles sent: %+v", s)
	}
	if _, err := c.SetAppRoles(ctx, logsAppID, nil); err != nil || !jsonEqual(t, got()[1].Body, `{"roles":{}}`) {
		t.Fatalf("no roles: %v %+v", err, got()[1])
	}

	v, err := c.App(ctx, logsAppID)
	if err != nil || v.PersonalSignin == nil || !v.PersonalSignin.Available || v.PersonalSignin.State != gateway.SigninOn ||
		v.SigninURL != "https://chat.example.com/oauth/oidc/login" || v.Roles["dev@example.com"] != "admin" {
		t.Fatalf("read: %+v %v", v, err)
	}
	if s := got()[2]; s.Method != "GET" || s.Path != app || s.Body != "" {
		t.Fatalf("read sent: %+v", s)
	}

	for i, on := range []bool{true, false} {
		if err := c.SetPersonalSignIn(ctx, logsAppID, on); err != nil {
			t.Fatalf("on=%v: %v", on, err)
		}
		want := `{"on":true}`
		if !on {
			want = `{"on":false}`
		}
		if s := got()[3+i]; s.Method != "POST" || s.Path != app+"/personal-signin" || !jsonEqual(t, s.Body, want) {
			t.Fatalf("on=%v sent: %+v", on, s)
		}
	}
}

// A gateway older than the fields answers without them: nothing is
// available, and nothing fails.
func TestPersonalSignInOlderGatewayReadsNothing(t *testing.T) {
	c, _ := shapesGateway(t, map[string]answer{
		"GET /api/apps/" + logsAppID: {200, `{"id":"` + logsAppID + `","name":"chat"}`},
	})
	v, err := c.App(context.Background(), logsAppID)
	if err != nil || v.PersonalSignin != nil || len(v.Roles) != 0 || v.SigninURL != "" {
		t.Fatalf("old: %+v %v", v, err)
	}
}

// A 409 carries the gateway's plain reason; a 400 on roles too.
func TestPersonalSignInRefusals(t *testing.T) {
	app := "/api/apps/" + logsAppID
	c, _ := shapesGateway(t, map[string]answer{
		"POST " + app + "/personal-signin":        {409, `{"error":"Another change to chat is running. Try again when it is done."}`},
		"PATCH " + app:                            {400, `{"error":"stranger@example.com is not on your team"}`},
		"POST /api/bundles/gitea/personal-signin": {409, `{"error":"Gitea is stopped.","reason":"app_stopped"}`},
	})
	ctx := context.Background()
	err := c.SetPersonalSignIn(ctx, logsAppID, true)
	if client.StatusCode(err) != http.StatusConflict || client.RefusalText(err) != "Another change to chat is running. Try again when it is done." {
		t.Fatalf("409: %v", err)
	}
	_, err = c.SetAppRoles(ctx, logsAppID, map[string]string{"stranger@example.com": "admin"})
	if client.StatusCode(err) != http.StatusBadRequest || client.RefusalText(err) != "stranger@example.com is not on your team" {
		t.Fatalf("400: %v", err)
	}
	err = c.SetBundlePersonalSignIn(ctx, "gitea", true)
	if client.StatusCode(err) != http.StatusConflict || client.RefusalText(err) != "Gitea is stopped." || errors.Is(err, client.ErrNoPersonalSignIn) {
		t.Fatalf("bundle 409: %v", err)
	}
}

// The building block calls use /api/bundles/{name}; 404 or 405 there
// means not available yet.
func TestPersonalSignInBundleCalls(t *testing.T) {
	c, got := shapesGateway(t, map[string]answer{
		"GET /api/bundles/gitea": {200, `{"name":"gitea","revision":3,"roles":{"dev@example.com":"reader"},
			"personal_signin":{"available":true,"state":"failed","message":"Gitea did not start again."}}`},
		"PATCH /api/bundles/gitea":                {200, `{"name":"gitea","roles":{"dev@example.com":"developer"}}`},
		"POST /api/bundles/gitea/personal-signin": {202, `{"name":"gitea"}`},
		"GET /api/bundles/jenkins":                {405, `Method Not Allowed`},
	})
	ctx := context.Background()
	v, err := c.BundleSignIn(ctx, "gitea")
	if err != nil || v.PersonalSignin == nil || v.PersonalSignin.State != gateway.SigninFailed || v.PersonalSignin.Message != "Gitea did not start again." || v.Roles["dev@example.com"] != "reader" {
		t.Fatalf("read: %+v %v", v, err)
	}
	v, err = c.SetBundleRoles(ctx, "gitea", map[string]string{"dev@example.com": "developer"})
	if err != nil || v.Roles["dev@example.com"] != "developer" {
		t.Fatalf("roles: %+v %v", v, err)
	}
	if err := c.SetBundlePersonalSignIn(ctx, "gitea", true); err != nil {
		t.Fatal(err)
	}
	g := got()
	if g[0].Method != "GET" || g[0].Path != "/api/bundles/gitea" ||
		g[1].Method != "PATCH" || g[1].Path != "/api/bundles/gitea" || !jsonEqual(t, g[1].Body, `{"roles":{"dev@example.com":"developer"}}`) ||
		g[2].Method != "POST" || g[2].Path != "/api/bundles/gitea/personal-signin" || !jsonEqual(t, g[2].Body, `{"on":true}`) {
		t.Fatalf("sent: %+v", g)
	}

	// Not there yet: 405 (a gateway with only DELETE on the path) and 404.
	if _, err := c.BundleSignIn(ctx, "jenkins"); !errors.Is(err, client.ErrNoPersonalSignIn) || !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("405: %v", err)
	}
	if _, err := c.SetBundleRoles(ctx, "jenkins", map[string]string{"dev@example.com": "admin"}); !errors.Is(err, client.ErrNoPersonalSignIn) {
		t.Fatalf("404 roles: %v", err)
	}
	if err := c.SetBundlePersonalSignIn(ctx, "jenkins", false); !errors.Is(err, client.ErrNoPersonalSignIn) {
		t.Fatalf("404 post: %v", err)
	}
}
