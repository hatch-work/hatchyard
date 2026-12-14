package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// seen is one request the test server got.
type seen struct {
	method, path, header string
	body                 map[string]any
}

// envHeldAnswer is an environment saved for a change that waits.
const envHeldAnswer = `{"app":"app1","saved_version":4,"released_version":3,"change":{"change":9,"state":"waiting_approval","state_words":"waiting for approval"}}`

func actingServer(t *testing.T, answer string) (*Client, func() []seen) {
	t.Helper()
	var (
		mu  sync.Mutex
		got []seen
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(b, &body)
		mu.Lock()
		got = append(got, seen{r.Method, r.URL.Path, r.Header.Get(gateway.ActingHeader), body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if answer == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		if strings.HasSuffix(r.URL.Path, "/env") || strings.Contains(r.URL.Path, "/env/") {
			// An environment answer says its change as an object
			// (AppEnv.Change).
			io.WriteString(w, envHeldAnswer)
			return
		}
		io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "k"), func() []seen {
		mu.Lock()
		defer mu.Unlock()
		return append([]seen(nil), got...)
	}
}

// With an Acting on the context, the routes that take it send it (in the
// body, or the header without one) and read the change fields back;
// without one, and on other routes, nothing is sent.
func TestActing(t *testing.T) {
	c, got := actingServer(t, `{"change":7,"state":"waiting_approval","state_words":"waiting for approval","done":false,"value":"x"}`)
	a := &Acting{Who: gateway.ChangeActing{Member: "12", Email: "dev@example.test", Role: "developer"}}
	ctx := WithActing(context.Background(), a)
	if err := c.PutAppCredential(ctx, "app1", "db.password", []byte("s3cret")); err != nil {
		t.Fatal(err)
	}
	if h := a.Held(); !h.Waiting() || h.Change != 7 || h.StateWords != "waiting for approval" {
		t.Fatalf("held %+v", h)
	}
	if err := c.DeleteApp(ctx, "app1"); err != nil {
		t.Fatal(err)
	}
	env, err := c.PatchAppEnv(ctx, "app1", "web", gateway.EnvPatch{})
	if err != nil {
		t.Fatal(err)
	}
	if h := a.Held(); !h.Waiting() || h.Change != 9 || h.Path != "/api/apps/app1/env" || env.Change == nil || env.Change.Change != 9 {
		t.Fatalf("env held %+v, answer %+v", h, env.Change)
	}
	if err := c.RestartApp(ctx, "app1"); err != nil {
		t.Fatal(err)
	}
	if err := c.PutAppCredential(WithoutActing(ctx), "app1", "db.password", []byte("s3cret")); err != nil {
		t.Fatal(err)
	}
	s := got()
	if len(s) != 5 {
		t.Fatalf("%d requests", len(s))
	}
	acting, _ := s[0].body["acting"].(map[string]any)
	if acting["member"] != "12" || acting["role"] != "developer" || s[0].body["value"] != "s3cret" || s[0].header != "" {
		t.Errorf("secret put %+v", s[0])
	}
	if s[1].method != "DELETE" || !strings.Contains(s[1].header, `"member":"12"`) {
		t.Errorf("delete %+v", s[1])
	}
	if s[2].body["acting"] == nil {
		t.Errorf("env patch %+v", s[2])
	}
	for i, q := range s[3:] {
		if q.body["acting"] != nil || q.header != "" {
			t.Errorf("request %d sent acting: %+v", i+3, q)
		}
	}
}

// An answer with no change fields (an older gateway, or nothing held)
// leaves Held empty: not waiting.
func TestActingNotHeld(t *testing.T) {
	c, _ := actingServer(t, "")
	a := &Acting{Who: gateway.ChangeActing{Member: "12", Role: "admin"}}
	if err := c.PutAppCredential(WithActing(context.Background(), a), "app1", "x.y", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if a.Held().Waiting() {
		t.Fatalf("held %+v", a.Held())
	}
}

// An Acting sent only on request (a gateway whose release is not known)
// goes without acting first; a 428 acting_required answer is retried once
// with it. A route that carries acting in a header sends it at once: an
// older gateway ignores a header it does not know.
func TestActingOnRequest(t *testing.T) {
	var (
		mu  sync.Mutex
		got []seen
	)
	require := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(b, &body)
		mu.Lock()
		got = append(got, seen{r.Method, r.URL.Path, r.Header.Get(gateway.ActingHeader), body})
		mu.Unlock()
		_, has := body["acting"]
		if require && !has && r.Header.Get(gateway.ActingHeader) == "" {
			w.WriteHeader(http.StatusPreconditionRequired)
			io.WriteString(w, `{"error":"acting_required","message":"say for whom"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"saved_version":2,"change":{"change":3,"state":"waiting_approval"}}`)
	}))
	defer srv.Close()
	c := New(srv.URL, "k")
	a := &Acting{Who: gateway.ChangeActing{Member: "12", Role: "developer"}, OnRequest: true}
	ctx := WithActing(context.Background(), a)
	if _, err := c.PatchAppEnv(ctx, "app1", "web", gateway.EnvPatch{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(got) != 2 || got[0].body["acting"] != nil || got[1].body["acting"] == nil {
		t.Fatalf("calls %+v", got)
	}
	got = nil
	mu.Unlock()
	if !a.Held().Waiting() || a.Held().Change != 3 {
		t.Fatalf("held %+v", a.Held())
	}
	// An older gateway answers without asking: one call, no acting.
	require = false
	if _, err := c.PatchAppEnv(ctx, "app1", "web", gateway.EnvPatch{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(got) != 1 || got[0].body["acting"] != nil {
		t.Fatalf("older gateway: %+v", got)
	}
	got = nil
	mu.Unlock()
	// The header goes at once.
	require = true
	if err := c.DeleteApp(ctx, "app1"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(got) != 1 || got[0].header == "" {
		t.Fatalf("delete: %+v", got)
	}
	got = nil
	mu.Unlock()
	// Without an Acting, a 428 is the caller's error, not retried.
	_, err := c.PatchAppEnv(context.Background(), "app1", "web", gateway.EnvPatch{})
	if !ActingRequired(err) || len(got) != 1 {
		t.Fatalf("no acting: %v, %d calls", err, len(got))
	}
	// The console's own work says so, in the header, as AsOperator does;
	// a person's Acting on the context is dropped, and a route that takes
	// no acting gets none.
	mu.Lock()
	got = nil
	mu.Unlock()
	own := WithOperator(ctx)
	if _, err := c.PatchAppEnv(own, "app1", "web", gateway.EnvPatch{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].header != `{"operator":true}` || got[0].body["acting"] != nil {
		t.Fatalf("operator: %+v", got)
	}
	if ActingRoute("POST", "/api/apps/app1/restart") || !ActingRoute("PATCH", "/api/apps/app1/env?component=web") {
		t.Fatal("acting routes")
	}
	if ActingFrom(own) != nil || operatorIn(WithoutActing(own)) {
		t.Fatal("WithOperator kept the person, or WithoutActing kept the operator")
	}
}

// DeleteAppActing sends the person in the header and answers the change a
// held forget waits for: 0 when made, an error for a 202 with none.
func TestDeleteAppActingHeld(t *testing.T) {
	var answer string
	var header string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Get(gateway.ActingHeader)
		if answer == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, answer)
	}))
	defer srv.Close()
	c := New(srv.URL, "k")
	who := gateway.ChangeActing{Member: "12", Role: "developer"}
	if n, err := c.DeleteAppActing(context.Background(), "app1", who); err != nil || n != 0 || !strings.Contains(header, `"member":"12"`) {
		t.Fatalf("made: %d %v %q", n, err, header)
	}
	answer = `{"change":12,"state":"waiting_approval","done":false}`
	if n, err := c.DeleteAppActing(context.Background(), "app1", who); err != nil || n != 12 {
		t.Fatalf("held: %d %v", n, err)
	}
	answer = `{"message":"x"}`
	if _, err := c.DeleteAppActing(context.Background(), "app1", who); err == nil {
		t.Fatal("a 202 without its change passed")
	}
}
