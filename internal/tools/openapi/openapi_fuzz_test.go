package openapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzGenerate: an API description comes from the app's server. Generate
// must never panic or hang on one, and every tool it makes has the snake
// case name of its operationId, a description of at most 500 characters,
// parameters sent only as path, query or body, a path that starts with "/",
// and an input schema that is a valid JSON object closed to other fields.
func FuzzGenerate(f *testing.F) {
	for _, d := range []string{formDoc, v3Doc, dupDoc,
		`{"swagger":"2.0","info":{"title":"t","version":"1"},"paths":{"/a/{id}":{"get":{"operationId":"getA","parameters":[{"name":"id","in":"path","type":"string"},{"name":"q","in":"query","type":"integer"}],"responses":{"200":{"description":"ok"}}}}}}`,
		`{"openapi":"3.0.3","info":{"title":"t","version":"1"},"paths":{"/a":{"post":{"operationId":"loop","requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}},"responses":{"200":{"description":"ok"}}}}},"components":{"schemas":{"A":{"type":"object","properties":{"b":{"$ref":"#/components/schemas/B"}}},"B":{"type":"array","items":{"$ref":"#/components/schemas/A"}}}}}`,
		`{"openapi":"3.0.3","info":{"title":"t","version":"1"},"paths":{"{host}":{"get":{"operationId":"noSlash","parameters":[{"name":"host","in":"path","required":true,"schema":{"type":"string"}}],"responses":{"200":{"description":"ok"}}}}}}`,
		"openapi: 3.0.3\ninfo: {title: t, version: '1'}\npaths:\n  /x:\n    get:\n      operationId: getX\n      responses: {'200': {description: ok}}\n",
	} {
		for _, id := range []string{"thingUpdate", "getA", "loop", "ok", "dup", "upload", "noSlash", "getX"} {
			if strings.Contains(d, id) {
				f.Add([]byte(d), id)
			}
		}
	}
	if big, err := os.ReadFile(giteaFixture); err == nil {
		f.Add(big, "repoGet,createOrgRepo,repoGetContents")
	}
	f.Fuzz(func(t *testing.T, doc []byte, include string) {
		ids := strings.Split(include, ",")
		ops, err := Generate(doc, ids)
		if err != nil {
			return
		}
		if len(ops) != len(ids) {
			t.Fatalf("%d tools for %d operations", len(ops), len(ids))
		}
		for i, op := range ops {
			if op.ID != ids[i] || op.Name != SnakeCase(op.ID) {
				t.Fatalf("tool %d is %q/%q for %q", i, op.ID, op.Name, ids[i])
			}
			if utf8.RuneCountInString(op.Description) > maxDescription {
				t.Fatalf("description of %d characters", utf8.RuneCountInString(op.Description))
			}
			if !strings.HasPrefix(op.Path, "/") {
				t.Fatalf("operation %q has path %q, which does not start with /", op.ID, op.Path)
			}
			for _, p := range op.Params {
				if p.In != "path" && p.In != "query" && p.In != "body" {
					t.Fatalf("parameter %+v", p)
				}
			}
			var s struct {
				Type       string                     `json:"type"`
				Properties map[string]json.RawMessage `json:"properties"`
				Additional *bool                      `json:"additionalProperties"`
			}
			if err := json.Unmarshal(op.InputSchema, &s); err != nil {
				t.Fatalf("schema %s: %v", op.InputSchema, err)
			}
			if s.Type != "object" || s.Additional == nil || *s.Additional {
				t.Fatalf("schema %s is not a closed object", op.InputSchema)
			}
		}
	})
}

// roundTrip is an http.RoundTripper that answers from the fuzzer's input
// and remembers the request, so Invoke is fuzzed without a listener.
type roundTrip struct {
	status int
	body   []byte
	got    *http.Request
}

func (r *roundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	r.got = req
	return &http.Response{StatusCode: r.status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(r.body)), Request: req}, nil
}

var pathParam = regexp.MustCompile(`\{([a-z_]+)\}`)
var safeTemplate = regexp.MustCompile(`[^a-z_{}/]`)

// FuzzInvoke: whatever an AI passes as arguments, a generated tool's call
// goes to the tool's own host, over the tool's own scheme, under the tool's
// base path, with no "." or ".." path segment the template did not have;
// the secret never comes back in an answer or an error; and a successful
// answer is valid JSON.
func FuzzInvoke(f *testing.F) {
	f.Add("/repos/{owner}/{repo}", []byte(`{"owner":"a","repo":"b"}`), []byte(`{"ok":true}`), uint16(200), "s3cr3t-test-value")
	f.Add("/repos/{owner}/contents/{path}", []byte(`{"owner":"../admin","path":"a/b/c.txt","q":"x y"}`), []byte(`not json s3cr3t-test-value`), uint16(200), "s3cr3t-test-value")
	f.Add("/a/{id}", []byte(`{"id":".."}`), []byte(``), uint16(404), "s3cr3t-test-value")
	f.Add("/a/{id}", []byte(`{"id":42,"body":{"t":"hi"}}`), []byte(`{"echo":"s3cr3t-test-value"}`), uint16(500), "s3cr3t-test-value")
	f.Add("{host}", []byte(`{"host":".evil.example"}`), []byte(`{}`), uint16(200), "s3cr3t-test-value")
	f.Add("/x/{p}", []byte(`{"p":"a/../../b"}`), []byte(`{}`), uint16(200), "s3cr3t-test-value")
	f.Add("/x", []byte(`null`), []byte(`[1,2]`), uint16(201), "s3cr3t-test-value")
	secretChars := regexp.MustCompile(`^[A-Za-z0-9-]{8,}$`)
	f.Fuzz(func(t *testing.T, template string, args, answer []byte, status uint16, secret string) {
		if !secretChars.MatchString(secret) || strings.Contains("[redacted]", secret) {
			secret = "s3cr3t-test-value"
		}
		template = safeTemplate.ReplaceAllString(template, "")
		params := []Param{{"q", "query"}, {"body", "body"}}
		seen := map[string]bool{"q": true, "body": true}
		for _, m := range pathParam.FindAllStringSubmatch(template, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				params = append(params, Param{m[1], "path"})
			}
		}
		code := 100 + int(status)%500
		if code < 200 {
			code += 100
		}
		for _, base := range []string{"https://api.example.test/base", "https://api.example.test"} {
			rt := &roundTrip{status: code, body: answer}
			auth := &Auth{Header: "Authorization", Prefix: "token ", Secret: "s"}
			u := UpstreamFor(Operation{Method: "POST", Path: template, Params: params}, base, auth)
			out, err := Executor{HTTP: &http.Client{Transport: rt}}.Invoke(context.Background(), u, secret, args)
			if err != nil {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error repeats the secret: %v", err)
				}
			} else {
				if bytes.Contains(out, []byte(secret)) {
					t.Fatalf("answer repeats the secret: %s", out)
				}
				if !json.Valid(out) {
					t.Fatalf("answer is not JSON: %q", out)
				}
			}
			if rt.got == nil {
				continue
			}
			want, _ := url.Parse(base)
			got := rt.got.URL
			if got.Scheme != want.Scheme || got.Host != want.Host || got.User != nil {
				t.Fatalf("template %q, args %s: call went to %s, not %s", template, args, got, base)
			}
			if !strings.HasPrefix(got.EscapedPath(), want.EscapedPath()) {
				t.Fatalf("template %q, args %s: path %s is not under %s", template, args, got.EscapedPath(), want.EscapedPath())
			}
			tmplDots := false
			for _, seg := range strings.Split(template, "/") {
				tmplDots = tmplDots || seg == "." || seg == ".."
			}
			if !tmplDots {
				for _, seg := range strings.Split(got.EscapedPath(), "/") {
					if s, _ := url.PathUnescape(seg); s == "." || s == ".." {
						t.Fatalf("template %q, args %s: path %s has a %q segment", template, args, got.EscapedPath(), s)
					}
				}
			}
		}
	})
}
