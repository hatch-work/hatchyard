package console

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var allowedScriptRE = regexp.MustCompile(`^<script src="/static/(market|field|console)\.js\?v=[0-9a-f]{12}" defer></script>`)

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
	for _, n := range []string{"market.js", "field.js", "console.js"} {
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

// Only a request for the hash of the bytes served is cached for a year; a
// wrong or missing ?v= still gets the current bytes, but must revalidate, so
// an overlapping deploy cannot pin old bytes under a new address.
func TestVersionedFilesCacheOnlyOnCurrentHash(t *testing.T) {
	e := newEnv(t, "")
	b := e.browser("192.0.2.81")
	type file struct{ path, hash string }
	files := []file{{"/static/app.css", e.srv.cssHash}}
	for n, h := range scriptHashes {
		files = append(files, file{"/static/" + n, h})
	}
	if len(files) != 4 {
		t.Fatalf("%d versioned files", len(files))
	}
	for _, f := range files {
		for _, c := range []struct{ query, want string }{
			{"?v=" + f.hash, "public, max-age=31536000, immutable"},
			{"?v=000000000000", "no-cache"},
			{"?v=", "no-cache"},
			{"", "no-cache"},
		} {
			rec := b.do("GET", f.path+c.query, nil)
			if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
				t.Errorf("%s%s: %d, %d bytes", f.path, c.query, rec.Code, rec.Body.Len())
			}
			if got := rec.Header().Get("Cache-Control"); got != c.want {
				t.Errorf("%s%s: Cache-Control %q, want %q", f.path, c.query, got, c.want)
			}
		}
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

// jsLiterals returns the string literals of a script: "…", '…' and `…`,
// skipping // and /* */ comments. It knows nothing of regular expression
// literals, so the scripts do not use them.
func jsLiterals(src string) []string {
	var out []string
	for i := 0; i < len(src); i++ {
		switch c := src[i]; {
		case c == '/' && strings.HasPrefix(src[i:], "//"):
			j := strings.IndexByte(src[i:], '\n')
			if j < 0 {
				return out
			}
			i += j
		case c == '/' && strings.HasPrefix(src[i:], "/*"):
			j := strings.Index(src[i+2:], "*/")
			if j < 0 {
				return out
			}
			i += j + 3
		case c == '"' || c == '\'' || c == '`':
			var b strings.Builder
			j := i + 1
			for ; j < len(src) && src[j] != c; j++ {
				if src[j] == '\\' && j+1 < len(src) {
					j++
				}
				b.WriteByte(src[j])
			}
			out = append(out, b.String())
			i = j
		}
	}
	return out
}

// marketJSFault is the first rule the script src breaks, or "".
func marketJSFault(src string) string {
	for _, bad := range []string{"eval(", "Function(", "new Function", "innerHTML", "outerHTML", "insertAdjacentHTML",
		"createContextualFragment", "setHTMLUnsafe", "parseHTMLUnsafe", "document.write", "srcdoc", "://", "javascript:",
		"setTimeout(\"", "setTimeout('", "setTimeout(`", "setInterval(\"", "setInterval('", "setInterval(`"} {
		if strings.Contains(src, bad) {
			return "uses " + bad
		}
	}
	for _, s := range jsLiterals(src) {
		t := strings.TrimSpace(s)
		if (strings.HasPrefix(t, "/") || strings.HasPrefix(t, "\\") || strings.Contains(strings.ToLower(t), "http")) &&
			(t != "/marketplace" && !strings.HasPrefix(t, "/marketplace?")) {
			return "has the address " + strconv.Quote(s)
		}
	}
	return ""
}

// The scripts swap only server-rendered HTML, through DOMParser, and fetch
// only the marketplace on this origin.
func TestMarketJSRules(t *testing.T) {
	for _, n := range []string{"market.js", "field.js", "console.js"} {
		b, err := scriptFS.ReadFile("static/" + n)
		if err != nil {
			t.Fatal(err)
		}
		if f := marketJSFault(string(b)); f != "" {
			t.Errorf("%s %s", n, f)
		}
	}
	for _, bad := range []string{`x.innerHTML = s`, `x.outerHTML = s`, `x.insertAdjacentHTML("beforeend", s)`, `eval(s)`,
		`new Function(s)`, `document.write(s)`, `fetch("http://example.test/")`, `fetch("//example.test/")`,
		`fetch('/admin')`, "fetch(`/api`)", `const u = "/marketplacex"`, `setTimeout("go()", 1)`,
		"setInterval(`go()`, 1)", `Function("return 1")()`, `r.createContextualFragment(s)`, `el.setHTMLUnsafe(s)`,
		`Document.parseHTMLUnsafe(s)`} {
		if marketJSFault(bad) == "" {
			t.Errorf("accepts %s", bad)
		}
	}
	for _, good := range []string{`fetch("/marketplace?" + p)`, `if (u.pathname !== "/marketplace") return`,
		"// a comment that isn't a string\nconst a = \"x\"", `/* it's fine */ const b = 'y'`,
		`setTimeout(function () { go(); }, 60)`, `setInterval(tick, 1000)`} {
		if f := marketJSFault(good); f != "" {
			t.Errorf("rejects %s: %s", good, f)
		}
	}
}

// The marketplace page loads market.js and has a polite live region for the
// result count.
func TestMarketPageLoadsScript(t *testing.T) {
	e := fakeEnv(t, fakeEntries(10))
	body := e.browser("192.0.2.81").do("GET", "/marketplace", nil).Body.String()
	if !strings.Contains(body, `<script src="`+scriptURL("market.js")+`" defer></script>`) {
		t.Error("the page does not load market.js")
	}
	if !strings.Contains(body, `<p class="sr-only" aria-live="polite" data-live></p>`) {
		t.Error("the page has no live region")
	}
	for _, hook := range []string{`<form class="mkt-sbox" method="get" action="/marketplace" role="search" data-search>`, `id="mkt-q"`, "data-rail", "data-grid"} {
		if !strings.Contains(body, hook) {
			t.Errorf("the page has no %s", hook)
		}
	}
	if !allowedScriptTag(body) {
		t.Error("the page has a script tag other than the first-party scripts")
	}
}

// The living background is the marketplace front page's alone: field.js and
// its canvas appear on /marketplace, signed in and signed out, and on no
// other page the console serves.
func TestFieldOnlyOnFront(t *testing.T) {
	w := newSweepWorld(t)
	tag := `<script src="` + scriptURL("field.js") + `" defer></script>`
	const canvas = `<canvas class="mkt-field" aria-hidden="true"></canvas>`
	anon := w.e.browser("192.0.2.82")
	pages := 0
	for _, p := range registeredRoutes(w.e.srv) {
		method, path := w.fill(p)
		if method != "GET" {
			continue
		}
		for who, b := range map[string]*browser{"signed in": w.a, "signed out": anon} {
			body := b.do("GET", path, nil).Body.String()
			front := p == "GET /marketplace"
			if got := strings.Contains(body, tag); got != front {
				t.Errorf("%s %s: loads field.js = %v, want %v", who, p, got, front)
			}
			if got := strings.Contains(body, canvas); got != front {
				t.Errorf("%s %s: has the field's canvas = %v, want %v", who, p, got, front)
			}
			if strings.Contains(body, "<canvas") && !front {
				t.Errorf("%s %s: has a canvas", who, p)
			}
			pages++
		}
	}
	if pages < 60 {
		t.Fatalf("only %d pages checked", pages)
	}
	for _, q := range []string{"/marketplace?q=photos", "/marketplace?section=everything"} {
		if body := anon.do("GET", q, nil).Body.String(); !strings.Contains(body, tag) || !strings.Contains(body, canvas) {
			t.Errorf("%s has no field", q)
		}
	}
	if body := anon.do("GET", "/marketplace?partial=grid", nil).Body.String(); strings.Contains(body, "<canvas") || strings.Contains(body, "field.js") {
		t.Error("the grid partial carries the field")
	}
}
