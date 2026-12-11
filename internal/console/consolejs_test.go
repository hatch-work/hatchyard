package console

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// withoutConsoleJS is body without the console.js tag every signed-in
// page has in its head, for the checks that a page has no other script.
func withoutConsoleJS(body string) string {
	return strings.ReplaceAll(body, `<script src="`+scriptURL("console.js")+`" defer></script>`, "")
}

// Every signed-in page loads console.js once, in the head; signed-out
// pages load none of it.
func TestConsoleJSOnSignedInPages(t *testing.T) {
	f := newAppTeam(t)
	f.g.apps = []gateway.App{{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}}}
	tag := `<script src="` + scriptURL("console.js") + `" defer></script>`
	for _, p := range []string{"/installs/" + f.adminIn, "/installs/" + f.adminIn + "/apps", "/installs/" + f.adminIn + "/apps/" + hex32("1"),
		"/installs/" + f.adminIn + "/keys", "/account", "/team", "/credentials", "/workspaces", "/search?q=crm"} {
		rec := f.admin.do("GET", p, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: %d", p, rec.Code)
			continue
		}
		body := rec.Body.String()
		if n := strings.Count(body, "console.js"); n != 1 || !strings.Contains(between(body, "<head>", "</head>"), tag) {
			t.Errorf("%s loads console.js %d times, or not in the head", p, n)
		}
	}
	anon := f.e.browser("192.0.2.199")
	for _, p := range []string{"/", "/signin"} {
		if body := anon.do("GET", p, nil).Body.String(); strings.Contains(body, "console.js") {
			t.Errorf("signed out, %s loads console.js", p)
		}
	}
}

// The topbar's menus are <details>, so they work without a script, and
// console.js closes them on a click outside and on Escape.
func TestTopbarMenusClose(t *testing.T) {
	f := newAppTeam(t)
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	top := between(body, `<header class="topbar">`, "</header>")
	for _, want := range []string{`<details class="switcher">`, `<details class="profile">`} {
		if !strings.Contains(top, want) {
			t.Errorf("the topbar lacks %s", want)
		}
	}
	js, err := scriptFS.ReadFile("static/console.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"details.profile", "details.switcher", `"Escape"`, `addEventListener("click"`, `addEventListener("keydown"`, ".open = false", "data-shape", "location.reload()"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("console.js lacks %s", want)
		}
	}
}
