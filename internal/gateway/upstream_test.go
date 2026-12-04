package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type recorded struct {
	method, path, query, auth, body string
}

func upstreamServer(t *testing.T, status int, reply string, rec *recorded) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*rec = recorded{method: r.Method, path: r.URL.EscapedPath(), query: r.URL.RawQuery, auth: r.Header.Get("Authorization"), body: string(b)}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func gatewayWithSecrets(t *testing.T) *Gateway {
	t.Helper()
	g := newTestGateway(t)
	sec, err := NewSecrets(g.store, testKey(3))
	if err != nil {
		t.Fatal(err)
	}
	g.secrets = sec
	return g
}

func TestHTTPExecutorTemplatesPathQueryBodyAndAuth(t *testing.T) {
	var rec recorded
	srv := upstreamServer(t, 200, `{"id": 7}`, &rec)
	g := gatewayWithSecrets(t)
	ctx := context.Background()
	if err := g.secrets.Put(ctx, "gitea", "api-token", []byte("tok-secret")); err != nil {
		t.Fatal(err)
	}
	up := json.RawMessage(`{"kind":"http","method":"POST","url":"` + srv.URL + `/repos/{owner}/{repo}/pulls","query":{"state":"{state}"},"body":"args","auth":{"header":"Authorization","prefix":"token ","secret":"api-token"}}`)
	tl := Tool{Name: "gitea.pr_create", Description: "d", Upstream: up}
	if err := g.RegisterBundle(ctx, Bundle{Name: "gitea", Tools: []Tool{tl}, Scopes: map[string][]string{"write": {"gitea.pr_create"}}}); err != nil {
		t.Fatal(err)
	}
	out, err := g.Execute(ctx, tl, json.RawMessage(`{"owner":"acme","repo":"site a","state":"open","title":"Hi","n":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if rec.method != "POST" || rec.path != "/repos/acme/site%20a/pulls" || rec.query != "state=open" || rec.auth != "token tok-secret" {
		t.Fatalf("request = %+v", rec)
	}
	var body map[string]any
	json.Unmarshal([]byte(rec.body), &body)
	if _, used := body["owner"]; used || body["title"] != "Hi" || body["n"] != float64(2) {
		t.Fatalf("body = %s (path and query args must not repeat in the body)", rec.body)
	}
	var res struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(out, &res); err != nil || res.Status != 200 || string(res.Body) != `{"id":7}` {
		t.Fatalf("result = %s, %v", out, err)
	}
}

func TestHTTPExecutorMissingArgAndNoneBody(t *testing.T) {
	var rec recorded
	srv := upstreamServer(t, 200, `ok`, &rec)
	g := newTestGateway(t)
	tl := Tool{Name: "x.get", Description: "d", Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"` + srv.URL + `/items/{id}","body":"none"}`)}
	_, err := g.Execute(context.Background(), tl, json.RawMessage(`{"other":1}`))
	if err == nil || !strings.Contains(err.Error(), `argument "id" is required`) {
		t.Fatalf("missing arg error = %v", err)
	}
	out, err := g.Execute(context.Background(), tl, json.RawMessage(`{"id":"42"}`))
	if err != nil || rec.body != "" || rec.path != "/items/42" {
		t.Fatalf("none body: %v rec=%+v", err, rec)
	}
	if !strings.Contains(string(out), `"body":"ok"`) {
		t.Fatalf("non-JSON reply must be a string: %s", out)
	}
}

func TestHTTPExecutorErrorsHideSecretsAndMapTimeouts(t *testing.T) {
	var rec recorded
	srv := upstreamServer(t, 500, `{"message":"bad token tok-secret"}`, &rec)
	g := gatewayWithSecrets(t)
	ctx := context.Background()
	g.secrets.Put(ctx, "x", "t", []byte("tok-secret"))
	tl := Tool{Name: "x.fail", Description: "d", Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"` + srv.URL + `/","auth":{"header":"X-Token","secret":"t"}}`)}
	g.RegisterBundle(ctx, Bundle{Name: "x", Tools: []Tool{tl}, Scopes: map[string][]string{"read": {"x.fail"}}})
	_, err := g.Execute(ctx, tl, json.RawMessage(`{}`))
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.Status != 500 || strings.Contains(ue.Body, "tok-secret") || !strings.Contains(ue.Body, "bad token") {
		t.Fatalf("error = %v", err)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	tl2 := Tool{Name: "x.slow", Description: "d", Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"` + slow.URL + `/"}`)}
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err = g.Execute(short, tl2, json.RawMessage(`{}`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout error = %v", err)
	}

	missing := Tool{Name: "x.nosecret", Description: "d", Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"` + srv.URL + `/","auth":{"header":"X","secret":"absent"}}`)}
	if _, err := g.Execute(ctx, missing, json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), `secret "absent"`) {
		t.Fatalf("missing secret error = %v", err)
	}
}

type fakeExec struct{ got string }

func (f *fakeExec) Kind() string { return "openapi" }
func (f *fakeExec) Invoke(ctx context.Context, up json.RawMessage, secret string, args json.RawMessage) (json.RawMessage, error) {
	f.got = secret + "|" + string(args)
	return json.RawMessage(`"done"`), nil
}

func TestExecuteDispatchesByKindAndHandler(t *testing.T) {
	g := gatewayWithSecrets(t)
	ctx := context.Background()
	g.secrets.Put(ctx, "gitea", "api-token", []byte("S"))
	fe := &fakeExec{}
	g.RegisterExecutor(fe)
	tl := Tool{Name: "gitea.a", Description: "d", Upstream: json.RawMessage(`{"kind":"openapi","auth":{"secret":"api-token"}}`)}
	g.RegisterBundle(ctx, Bundle{Name: "gitea", Tools: []Tool{tl}, Scopes: map[string][]string{"read": {"gitea.a"}}})
	out, err := g.Execute(ctx, tl, json.RawMessage(`{"q":1}`))
	if err != nil || string(out) != `"done"` || fe.got != `S|{"q":1}` {
		t.Fatalf("dispatch: %s %v got=%q", out, err, fe.got)
	}
	unknown := Tool{Name: "gitea.b", Description: "d", Upstream: json.RawMessage(`{"kind":"carrier-pigeon"}`)}
	if _, err := g.Execute(ctx, unknown, json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), `no executor for upstream kind "carrier-pigeon"`) {
		t.Fatalf("unknown kind error = %v", err)
	}
	handled := Tool{Name: "fake.echo", Description: "d", Handler: func(_ HandlerContext, a json.RawMessage) (json.RawMessage, error) { return a, nil }}
	out, err = g.Execute(ctx, handled, json.RawMessage(`{"h":true}`))
	if err != nil || string(out) != `{"h":true}` {
		t.Fatalf("handler: %s %v", out, err)
	}
}

// An argument the schema lists but does not require may be left out; its
// placeholder in the body becomes empty instead of refusing the call. Seen
// live with jenkins.build_start and its optional APP.
func TestHTTPExecutorOptionalArgBecomesEmpty(t *testing.T) {
	var rec recorded
	srv := upstreamServer(t, 200, `ok`, &rec)
	g := newTestGateway(t)
	tl := Tool{Name: "x.start", Description: "d",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"SHA":{"type":"string"},"APP":{"type":"string"}},"required":["SHA"]}`),
		Upstream:    json.RawMessage(`{"kind":"http","method":"POST","url":"` + srv.URL + `/start","body":"{\"sha\":\"{SHA}\",\"app\":\"{APP}\"}"}`)}
	if _, err := g.Execute(context.Background(), tl, json.RawMessage(`{"SHA":"abc"}`)); err != nil {
		t.Fatalf("optional APP left out: %v", err)
	}
	if rec.body != `{"sha":"abc","app":""}` {
		t.Fatalf("body = %q", rec.body)
	}
	if _, err := g.Execute(context.Background(), tl, json.RawMessage(`{"APP":"site"}`)); err == nil || !strings.Contains(err.Error(), `argument "SHA" is required`) {
		t.Fatalf("required SHA left out: err = %v", err)
	}
}
