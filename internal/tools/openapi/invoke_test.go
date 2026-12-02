package openapi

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

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

const testSecret = "s3cr3t-test"

var _ model.Executor = Executor{}

func TestExecutorSatisfiesGateway(t *testing.T) {
	if (Executor{}).Kind() != "openapi" {
		t.Fatal("kind")
	}
}

func up(base, method, path string, params []Param, auth *Auth) json.RawMessage {
	return UpstreamFor(Operation{Method: method, Path: path, Params: params}, base, auth)
}

func TestUpstreamForShape(t *testing.T) {
	raw := up("http://x", "GET", "/a/{b}", []Param{{"b", "path"}}, &Auth{"Authorization", "token ", "tok"})
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["kind"] != "openapi" || m["base_url"] != "http://x" || m["method"] != "GET" || m["path"] != "/a/{b}" {
		t.Fatal(string(raw))
	}
	a := m["auth"].(map[string]any)
	if a["header"] != "Authorization" || a["prefix"] != "token " || a["secret"] != "tok" {
		t.Fatal(string(raw))
	}
	p := m["params"].([]any)[0].(map[string]any)
	if p["name"] != "b" || p["in"] != "path" {
		t.Fatal(string(raw))
	}
	if strings.Contains(string(up("http://x", "GET", "/", nil, nil)), "auth") {
		t.Fatal("auth should be omitted")
	}
}

func TestInvokePathEscaping(t *testing.T) {
	var raw string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw = r.URL.EscapedPath()
		io.WriteString(w, `{"ok":true}`)
	}))
	defer s.Close()
	u := up(s.URL, "GET", "/repos/{owner}/x", []Param{{"owner", "path"}}, nil)
	if _, err := (Executor{}).Invoke(context.Background(), u, "", json.RawMessage(`{"owner":"../admin"}`)); err != nil {
		t.Fatal(err)
	}
	if raw != "/repos/..%2Fadmin/x" {
		t.Fatalf("got %q", raw)
	}
}

func TestInvokeNumberPathParam(t *testing.T) {
	var raw string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw = r.URL.EscapedPath()
		io.WriteString(w, `{}`)
	}))
	defer s.Close()
	u := up(s.URL, "GET", "/i/{n}", []Param{{"n", "path"}}, nil)
	if _, err := (Executor{}).Invoke(context.Background(), u, "", json.RawMessage(`{"n":42}`)); err != nil {
		t.Fatal(err)
	}
	if raw != "/i/42" {
		t.Fatal(raw)
	}
}

func TestInvokeQueryAndBody(t *testing.T) {
	var gotQ, gotBody, ct, method string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQ = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody, ct, method = string(b), r.Header.Get("Content-Type"), r.Method
		io.WriteString(w, "{\n \"id\": 1\n}")
	}))
	defer s.Close()
	u := up(s.URL, "POST", "/x", []Param{{"q", "query"}, {"page", "query"}, {"opt", "query"}, {"body", "body"}}, nil)
	out, err := (Executor{}).Invoke(context.Background(), u, "", json.RawMessage(`{"q":"a b","page":2,"body":{"t":"hi"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if gotQ != "page=2&q=a+b" || method != "POST" || ct != "application/json" || gotBody != `{"t":"hi"}` {
		t.Fatal(gotQ, method, ct, gotBody)
	}
	if string(out) != `{"id":1}` {
		t.Fatal(string(out))
	}
}

func TestInvokeNoBodyNoContentType(t *testing.T) {
	var ct string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ct = r.Header.Get("Content-Type")
		io.WriteString(w, "plain text")
	}))
	defer s.Close()
	out, err := (Executor{}).Invoke(context.Background(), up(s.URL, "GET", "/", nil, nil), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ct != "" || string(out) != `"plain text"` {
		t.Fatal(ct, string(out))
	}
}

func TestInvokeAuthHeader(t *testing.T) {
	var h string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h = r.Header.Get("Authorization")
		io.WriteString(w, `1`)
	}))
	defer s.Close()
	u := up(s.URL, "GET", "/", nil, &Auth{Header: "Authorization", Prefix: "token ", Secret: "name"})
	if _, err := (Executor{}).Invoke(context.Background(), u, testSecret, nil); err != nil {
		t.Fatal(err)
	}
	if h != "token "+testSecret {
		t.Fatal(h)
	}
}

func TestInvokeNoAuth(t *testing.T) {
	var n int
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n = len(r.Header.Values("Authorization"))
		io.WriteString(w, `1`)
	}))
	defer s.Close()
	if _, err := (Executor{}).Invoke(context.Background(), up(s.URL, "GET", "/", nil, nil), "", nil); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("auth header sent")
	}
}

func TestInvokeNon2xx(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		io.WriteString(w, testSecret+strings.Repeat("é", 2048))
	}))
	defer s.Close()
	u := up(s.URL, "GET", "/", nil, &Auth{Header: "Authorization", Secret: "n"})
	_, err := (Executor{}).Invoke(context.Background(), u, testSecret, nil)
	var ue *model.UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("got %v", err)
	}
	if ue.Status != 404 || len([]rune(ue.Body)) > 500 || strings.Contains(ue.Body, testSecret) || strings.Contains(err.Error(), testSecret) {
		t.Fatal(ue.Status, len(ue.Body))
	}
	if !strings.Contains(ue.Body, "[redacted]") {
		t.Fatal("expected redaction marker")
	}
}

func TestInvokeTimeout(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := (Executor{}).Invoke(ctx, up(s.URL, "GET", "/", nil, nil), "", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestInvokeLargeResponse(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, strings.Repeat("a", 2<<20))
	}))
	defer s.Close()
	out, err := (Executor{}).Invoke(context.Background(), up(s.URL, "GET", "/", nil, nil), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var r struct {
		Truncated bool   `json:"truncated"`
		Body      string `json:"body"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	if !r.Truncated || len(r.Body) != MaxResponse {
		t.Fatal(r.Truncated, len(r.Body))
	}
}

func TestInvokeRejectsUnknownArg(t *testing.T) {
	_, err := (Executor{}).Invoke(context.Background(), up("http://127.0.0.1:1", "GET", "/", nil, nil), "", json.RawMessage(`{"x":1}`))
	if err == nil || !strings.Contains(err.Error(), `unknown argument "x"`) {
		t.Fatal(err)
	}
}

func TestInvokeMissingPathParam(t *testing.T) {
	u := up("http://127.0.0.1:1", "GET", "/r/{owner}", []Param{{"owner", "path"}}, nil)
	_, err := (Executor{}).Invoke(context.Background(), u, "", json.RawMessage(`{}`))
	if err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatal(err)
	}
}

func TestInvokeRedirectDropsAuthCrossHost(t *testing.T) {
	var got []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"), r.Header.Get("X-Api-Key"))
		io.WriteString(w, `1`)
	}))
	defer other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/", http.StatusFound)
	}))
	defer s.Close()
	for _, hdr := range []string{"Authorization", "X-Api-Key"} {
		got = nil
		u := up(s.URL, "GET", "/", nil, &Auth{Header: hdr, Secret: "n"})
		if _, err := (Executor{}).Invoke(context.Background(), u, testSecret, nil); err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0] != "" || got[1] != "" {
			t.Fatalf("%s leaked: %q", hdr, got)
		}
	}
}
