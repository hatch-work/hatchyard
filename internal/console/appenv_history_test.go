package console

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// setEnvVersions puts a history on the fake, newest first.
func (g *fakeGateway) setEnvVersions(app, component string, vs []gateway.EnvVersion) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.env.versions[app+" "+component] = vs
}

// The history shows who, when, the note and the names changed, escaped;
// Use this version is offered for every version but the saved one, and
// saves it again as a new version.
func TestEnvHistoryAndUse(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	at := f.e.clock.Now().Add(-2 * time.Hour)
	f.g.setEnvVersions(id, "web", []gateway.EnvVersion{
		{Version: 3, CreatedAt: at, CreatedBy: "console:boss@example.test", Changed: []string{"SITE_TITLE"}},
		{Version: 2, CreatedAt: at.Add(-time.Hour), CreatedBy: "mcp:claude", Note: "<i>from the AI</i>", Added: []string{"STRIPE_SECRET_KEY"}, Removed: []string{"OLD_ONE"}},
	})
	page := f.admin.do("GET", path, nil).Body.String()
	assertCustomerPage(t, "history", page, "History", "Version 3", "saved now", "Changed SITE_TITLE.", "Version 2", "an AI", "Added STRIPE_SECRET_KEY.", "Removed OLD_ONE.")
	if !strings.Contains(page, "&lt;i&gt;from the AI&lt;/i&gt;") || strings.Contains(page, "<i>from the AI</i>") {
		t.Error("the note is not escaped")
	}
	if n := strings.Count(page, `name="version"`); n != 1 || !strings.Contains(page, `name="version" value="2"`) {
		t.Fatalf("Use this version offered %d times", n)
	}
	rec := f.admin.do("POST", path+"/use", url.Values{"csrf": {f.admin.csrf(path)}, "component": {"web"}, "version": {"2"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != path+"?done=used" {
		t.Fatalf("use: %d %s", rec.Code, rec.Body.String())
	}
	f.g.mu.Lock()
	uses := slices.Clone(f.g.env.uses)
	f.g.mu.Unlock()
	if !slices.Equal(uses, []string{id + " web 2"}) {
		t.Fatalf("uses %v", uses)
	}
	assertCustomerPage(t, "used", f.admin.do("GET", path+"?done=used", nil).Body.String(), envUsedText)
	if n := f.auditCount("app_env_used", "stack "+gwInstallID+" app "+id+" component web version 2 saved as 4"); n != 1 {
		t.Fatalf("%d audit rows", n)
	}
}

// A contributor sees the history but cannot use a version, on a gateway
// from before acting (TestActingEnvRoles has a newer one).
func TestEnvUseRefusesContributor(t *testing.T) {
	f := newAppTeam(t)
	gatewayAt(t, f, "v0.3.22")
	id, path := envApp(t, f)
	f.g.setEnvVersions(id, "web", []gateway.EnvVersion{{Version: 3}, {Version: 2}})
	page := f.con.do("GET", path, nil).Body.String()
	if !strings.Contains(page, "Version 2") || strings.Contains(page, "Use this version") {
		t.Fatal("a contributor's history is wrong")
	}
	rec := f.con.do("POST", path+"/use", url.Values{"csrf": {f.con.csrf(path)}, "component": {"web"}, "version": {"2"}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("use: %d", rec.Code)
	}
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	if len(f.g.env.uses) != 0 {
		t.Fatal("a contributor used a version")
	}
}

// ?names= adds new rows for the names that may be added, secret by the
// model's words, and leaves out the rest with a line.
func TestEnvNamesPrefill(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	page := f.admin.do("GET", path+"?names="+url.QueryEscape("OPENAI_API_KEY,PUBLIC_URL,9bad,DATABASE_URL,SITE_TITLE,HATCHYARD_X,PUBLIC_URL,http_proxy,database_url, "), nil).Body.String()
	for _, want := range []string{`name="name.3" type="text"`, `value="OPENAI_API_KEY"`, `name="secret.3" value="on" checked`,
		`value="PUBLIC_URL"`, `value="http_proxy"`, `name="rows" value="7"`, "Some names weren&#39;t added because they can&#39;t be used here."} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if strings.Contains(page, `name="secret.4" value="on" checked`) {
		t.Error("PUBLIC_URL is secret")
	}
	for _, bad := range []string{`value="9bad"`, `value="DATABASE_URL"`, `value="database_url"`, `value="HATCHYARD_X"`} {
		if strings.Contains(page, bad) {
			t.Errorf("the page took %s", bad)
		}
	}
	if strings.Count(page, `value="PUBLIC_URL"`) != 1 {
		t.Error("a name asked twice is two rows")
	}
	// A contributor gets no rows to fill on a gateway from before acting.
	gatewayAt(t, f, "v0.3.22")
	if con := f.con.do("GET", path+"?names=OPENAI_API_KEY", nil).Body.String(); strings.Contains(con, "OPENAI_API_KEY") {
		t.Error("a contributor's page has the names")
	}
}

// The paste box is never posted: it has no name, it is hidden without the
// script, and the script reads its rules from the page.
func TestEnvPasteStaysInTheBrowser(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	page := f.admin.do("GET", path, nil).Body.String()
	box := between(page, `<details class="env-paste"`, "</details>")
	if !strings.Contains(box, "data-env-paste hidden") || !strings.Contains(box, "<textarea") || strings.Contains(between(box, "<textarea", ">"), "name=") {
		t.Fatalf("paste box: %s", box)
	}
	if !strings.Contains(page, "<noscript>") {
		t.Error("no note for a browser without the script")
	}
	js, err := scriptFS.ReadFile("static/env.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"data-env-words"`, `"data-env-max-vars"`, "parseDotenv", "textContent"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("env.js lacks %s", want)
		}
	}
	// The words are the model's, never a list of the script's own ("password"
	// is also an input's type, so it is not one to look for).
	for _, w := range gateway.SecretKeyWords {
		if w != "password" && strings.Contains(string(js), `"`+w+`"`) {
			t.Errorf("env.js types the secret word %q itself", w)
		}
	}
	if strings.Contains(string(js), "innerHTML") {
		t.Error("env.js writes HTML")
	}
}

// parseDotenv, run with Node when it is installed: export, comments, blank
// lines, quotes, = inside values, CRLF, and values over several lines left
// out whole.
func TestEnvParseDotenvWithNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	js, err := scriptFS.ReadFile("static/env.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	from, to := strings.Index(src, "  function parseDotenv"), strings.Index(src, "  // rowNamed")
	if from < 0 || to < from {
		t.Fatal("parseDotenv not found")
	}
	// A byte order mark at the start (a file saved by some editors) is not
	// part of the first name.
	in := "\xef\xbb\xbfBOM=first\r\n# a comment\r\nexport A=1\r\n\r\nB = \"x=y # kept\" \nC='single'\nD=plain # note\nE=\"two\nMIIB==\nlines\"\nF=\"a\\nb\"\nG=\nno equals\nH=\"q\\\"d\"\nI=a=b=c\n"
	harness := src[from:to] + "\nprocess.stdout.write(JSON.stringify(parseDotenv(" + jsString(in) + ")));\n"
	file := filepath.Join(t.TempDir(), "parse.js")
	if err := os.WriteFile(file, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, file).Output()
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Rows []struct {
			Name, Value string
		}
		Skipped []string
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := map[string]string{"BOM": "first", "A": "1", "B": "x=y # kept", "C": "single", "D": "plain", "G": "", "H": `q"d`, "I": "a=b=c"}
	if len(got.Rows) != len(want) {
		t.Fatalf("rows %+v", got.Rows)
	}
	for _, r := range got.Rows {
		if v, ok := want[r.Name]; !ok || v != r.Value {
			t.Errorf("%s = %q", r.Name, r.Value)
		}
	}
	if !slices.Equal(got.Skipped, []string{"E", "F", "line 13"}) {
		t.Errorf("skipped %v", got.Skipped)
	}
}

// jsString is s as a JavaScript string literal.
func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
