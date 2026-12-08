package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// mcpSeeds are JSON-RPC bodies an MCP client sends, and some it should not.
var mcpSeeds = []string{
	`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`,
	`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
	`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"fake.echo","arguments":{"a":1,"token":"x"}}}`,
	`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"fake.upper","arguments":"x"}}`,
	`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope.tool","arguments":null}}`,
	`{"jsonrpc":"2.0","id":"s","method":"tools/call","params":{"name":"fake.echo","arguments":[1,2,{"x":"hy_abcdefghijklmnopqrstuvwxyz0123456789"}]}}`,
	`[{"jsonrpc":"2.0","id":1,"method":"tools/list"},{"jsonrpc":"2.0","id":2,"method":"ping"}]`,
	`{"jsonrpc":"2.0","id":6,"method":"resources/list"}`,
	`{"jsonrpc":"2.0","id":7,"method":"tools/call"}`,
	`{"jsonrpc":"2.0","id":null,"result":{}}`,
	`{"jsonrpc":"1.0","id":8,"method":"ping"}`,
	`{"id":9}`, `[]`, `{}`, `null`, `"x"`, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"fake.echo","arguments":{}}`,
}

// newFuzzGateway is newTestGateway for a fuzz target, with a call limit no
// fuzzer reaches, so every input is parsed rather than refused for rate.
func newFuzzGateway(f *testing.F) (*Gateway, string) {
	s, err := store.Open(filepath.Join(f.TempDir(), "gateway.db"))
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { s.Close() })
	g, err := New(s, Options{CallsPerMinute: 1 << 30})
	if err != nil {
		f.Fatal(err)
	}
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, fakeBundle()); err != nil {
		f.Fatal(err)
	}
	key, _, err := g.CreateKey(ctx, "fuzzer", []string{"fake:read"})
	if err != nil {
		f.Fatal(err)
	}
	return g, key
}

// FuzzMCPRequest posts any body to /mcp with a valid key. The gateway must
// never fail with a 500 (a panic caught by recovery), every JSON answer must
// be valid JSON, and no answer may contain the caller's key.
func FuzzMCPRequest(f *testing.F) {
	for _, s := range mcpSeeds {
		f.Add([]byte(s))
	}
	g, key := newFuzzGateway(f)
	h := g.Handler()
	f.Fuzz(func(t *testing.T, body []byte) {
		req := httptest.NewRequest(http.MethodPost, "http://gateway.test/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.RemoteAddr = "127.0.0.1:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		res := rec.Result()
		out := rec.Body.Bytes()
		if res.StatusCode >= 500 {
			t.Fatalf("status %d for %q: %s", res.StatusCode, body, out)
		}
		if bytes.Contains(out, []byte(key)) {
			t.Fatalf("the answer contains the caller's key: %s", out)
		}
		ct := res.Header.Get("Content-Type")
		switch {
		case strings.HasPrefix(ct, "application/json"):
			if len(bytes.TrimSpace(out)) > 0 && !json.Valid(out) {
				t.Fatalf("invalid JSON answer for %q: %s", body, out)
			}
		case strings.HasPrefix(ct, "text/event-stream"):
			sc := bufio.NewScanner(bytes.NewReader(out))
			sc.Buffer(nil, 4<<20)
			for sc.Scan() {
				if d, ok := strings.CutPrefix(sc.Text(), "data:"); ok && !json.Valid([]byte(d)) {
					t.Fatalf("invalid JSON event for %q: %s", body, d)
				}
			}
		}
	})
}

// FuzzSummarize: the audit summary of any arguments is at most
// maxSummaryBytes plus the cut mark, valid UTF-8, valid JSON when not cut,
// keeps no string that looks like a token, and keeps no value under a
// secret-named key.
func FuzzSummarize(f *testing.F) {
	for _, s := range mcpSeeds {
		f.Add([]byte(s))
	}
	f.Add([]byte(`{"token":"abc","Password":"p","api_key":"k","ok":"hy_abcdefghijklmnopqrstuvwxyz0123456789ABCDEF","nested":{"inner_token":"zzz"}}`))
	f.Add([]byte(`{"text":"` + strings.Repeat("é", 3000) + `"}`))
	f.Add([]byte(`["` + strings.Repeat("ab", 150) + `","` + strings.Repeat("ab", 150) + `"]`))
	many := make([]string, 30)
	for i := range many {
		many[i] = strings.Repeat("é", 200)
	}
	manyJSON, _ := json.Marshal(many)
	f.Add(manyJSON)
	const cut = "…[cut]"
	f.Fuzz(func(t *testing.T, args []byte) {
		s := Summarize(args)
		if len(s) > maxSummaryBytes+len(cut) {
			t.Fatalf("summary is %d bytes", len(s))
		}
		if !utf8.ValidString(s) {
			t.Fatalf("summary is not UTF-8: %q", s)
		}
		if s == "" || s == "[invalid json]" || strings.HasSuffix(s, cut) {
			return
		}
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatalf("summary %q is not JSON: %v", s, err)
		}
		var walk func(v any, key string)
		walk = func(v any, key string) {
			switch x := v.(type) {
			case map[string]any:
				for k, c := range x {
					walk(c, k)
				}
			case []any:
				for _, c := range x {
					walk(c, key)
				}
			case string:
				if x == "[redacted]" {
					return
				}
				if secretKey(key) || secretValuePattern.MatchString(x) {
					t.Fatalf("summary keeps %q under %q: %s", x, key, s)
				}
			default:
				if v != nil && secretKey(key) {
					t.Fatalf("summary keeps %v under %q", v, key)
				}
			}
		}
		walk(v, "")
	})
}

// FuzzTrimBearer: a token is returned only from a "Bearer <token>" header,
// and it never has surrounding space.
func FuzzTrimBearer(f *testing.F) {
	for _, s := range []string{"Bearer hy_x", "bearer hy_x", "Bearer   hy_x ", "Bearerhy_x", "Basic abc", "hy_x", "", " Bearer  ", "BEARER a b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, h string) {
		tok := trimBearer(h)
		if tok == "" {
			return
		}
		if tok != strings.TrimSpace(tok) {
			t.Fatalf("trimBearer(%q) = %q has surrounding space", h, tok)
		}
		scheme, _, _ := strings.Cut(strings.TrimSpace(h), " ")
		if !strings.EqualFold(scheme, "Bearer") || !strings.HasSuffix(strings.TrimSpace(h), tok) {
			t.Fatalf("trimBearer(%q) = %q", h, tok)
		}
	})
}
