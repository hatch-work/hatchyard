package console

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

var allowedScriptRE = regexp.MustCompile(`^<script src="/static/(market|field)\.js\?v=[0-9a-f]{12}" defer></script>`)

// allowedScriptTag is true when every <script in the page is a first-party
// script tag of exactly the form the console emits.
func allowedScriptTag(html string) bool {
	low := strings.ToLower(html)
	for i := 0; ; {
		j := strings.Index(low[i:], "<script")
		if j < 0 {
			return true
		}
		i += j
		if !allowedScriptRE.MatchString(html[i:]) {
			return false
		}
		i += len("<script")
	}
}

func TestAllowedScriptTag(t *testing.T) {
	ok := `<script src="/static/market.js?v=0123456789ab" defer></script>`
	if !allowedScriptTag("<p>x</p>") || !allowedScriptTag(ok+ok) {
		t.Error("rejects a good page")
	}
	for _, bad := range []string{"<script>alert(1)</script>", `<script src="/static/other.js?v=0123456789ab" defer></script>`,
		`<script src="https://example.test/market.js?v=0123456789ab" defer></script>`, ok + "<SCRIPT>x</SCRIPT>"} {
		if allowedScriptTag(bad) {
			t.Errorf("accepts %q", bad)
		}
	}
}

func TestScriptsServed(t *testing.T) {
	e := newEnv(t, "")
	b := e.browser("192.0.2.80")
	for _, n := range []string{"market.js", "field.js"} {
		u := scriptURL(n)
		if !regexp.MustCompile(`^/static/` + regexp.QuoteMeta(n) + `\?v=[0-9a-f]{12}$`).MatchString(u) {
			t.Fatalf("scriptURL(%q) = %q", n, u)
		}
		rec := b.do("GET", u, nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/javascript; charset=utf-8" ||
			rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Errorf("%s: %d %v", u, rec.Code, rec.Header())
		}
		rec = b.do("GET", "/static/"+n, nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("/static/%s: %d %v", n, rec.Code, rec.Header())
		}
	}
	if rec := b.do("GET", "/static/other.js", nil); rec.Code != http.StatusNotFound {
		t.Errorf("other.js: %d", rec.Code)
	}
}

func TestCSPAllowsOnlySelfScripts(t *testing.T) {
	const want = "default-src 'self'; script-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'"
	if csp != want {
		t.Errorf("csp = %q", csp)
	}
	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
		t.Error("csp allows unsafe script")
	}
}
