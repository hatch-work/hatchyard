package console

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// A refused save draws the form again from what was posted: names, plain
// values and Secret boxes stay, a secret's value never does, and the page
// says to type those again. This holds for a refusal before the gateway
// is asked, for the step-up and for the gateway's own refusal.
func TestEnvRefusedSaveKeepsRows(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	typed := url.Values{"value.0": {"Changed title"}, "name.3": {"DATABASE_URL"}, "value.3": {"postgres://db.example.test/app"},
		"name.4": {"NEW_PLAIN"}, "value.4": {"keep me"}, "name.5": {"OPENAI_API_KEY"}, "value.5": {"sk-typed-secret"}, "secret.5": {"on"}}
	check := func(what string, r *httpResult, code int, sentence string) {
		t.Helper()
		if r.code != code || !strings.Contains(r.body, sentence) {
			t.Fatalf("%s: %d", what, r.code)
		}
		for _, want := range []string{`value="Changed title"`, `value="keep me"`, `value="NEW_PLAIN"`, `value="OPENAI_API_KEY"`, `name="base" value="3"`} {
			if !strings.Contains(r.body, want) {
				t.Errorf("%s: the page lost %s", what, want)
			}
		}
		if strings.Contains(r.body, "sk-typed-secret") {
			t.Errorf("%s: a secret value is on the page", what)
		}
		assertCustomerPage(t, what, r.body, envRetypeText)
	}
	// Refused before the gateway: a name the plan sets, from a pasted file.
	r := envPost(f.admin, path, typed)
	check("early", r, http.StatusBadRequest, "DATABASE_URL is set by Hatchyard for this app")
	if !strings.Contains(r.body, `value="postgres://db.example.test/app"`) {
		t.Error("early: the plain value of the refused row is lost")
	}
	typed.Del("name.3")
	typed.Del("value.3")
	// The gateway's refusal.
	f.g.mu.Lock()
	f.g.env.refuseSave = "NEW_PLAIN can't be used by this app."
	f.g.mu.Unlock()
	check("gateway", envPost(f.admin, path, typed), http.StatusBadRequest, "NEW_PLAIN can&#39;t be used by this app.")
	f.g.mu.Lock()
	f.g.env.refuseSave = ""
	f.g.mu.Unlock()
	// The step-up.
	f.e.clock.Advance(2 * time.Hour)
	check("step-up", envPost(f.admin, path, typed), http.StatusForbidden, "Confirm it&#39;s you to change secret values.")
}

// A component holding close to the most one save may set, in plain
// values full of characters URL encoding triples, still saves: the form
// is under its route's cap and only the change is sent.
func TestEnvLargePlainValuesSave(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	chunk := strings.Repeat("a&b=c%/", gateway.EnvMaxValueBytes/7-8)
	n := gateway.EnvMaxSetBytes/len(chunk) - 1
	env := gateway.AppEnv{App: id, Component: "web", SavedVersion: 3, WrittenVersion: 3, RestartedVersion: 3, ReadOK: true, State: gateway.EnvStateOK}
	form := url.Values{"csrf": {f.admin.csrf(path)}, "component": {"web"}, "base": {"3"}, "rows": {strconv.Itoa(n)}}
	total := 0
	for i := range n {
		name := "BIG_" + strconv.Itoa(i)
		env.Vars = append(env.Vars, gateway.EnvVar{Name: name, Value: chunk, HasValue: true})
		form.Set("was."+strconv.Itoa(i), name)
		form.Set("value."+strconv.Itoa(i), chunk)
		total += len(chunk)
	}
	form.Set("value.0", "small now")
	f.g.setEnv(env, nil)
	if total < gateway.EnvMaxSetBytes*3/4 || len(form.Encode()) <= maxFormBytes {
		t.Fatalf("the test holds %d bytes, its form %d", total, len(form.Encode()))
	}
	if body := len(form.Encode()); int64(body) > bodyLimit(path) {
		t.Fatalf("a %d-byte form is over the cap %d", body, bodyLimit(path))
	}
	rec := f.admin.do("POST", path, form)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, between(rec.Body.String(), "<main", "</main>"))
	}
	if p := f.g.envPatches(); len(p) != 1 || len(p[0].Patch.Set) != 1 || p[0].Patch.Set["BIG_0"].Value == nil {
		t.Fatalf("patches %+v", p)
	}
}

// Every body cap names its route; any other route gets maxFormBytes.
func TestBodyLimitByRoute(t *testing.T) {
	for path, want := range map[string]int64{
		"/installs/abc/apps/" + hex32("e") + "/env":     envFormBytes,
		"/installs/abc/apps/" + hex32("e") + "/env/use": maxFormBytes,
		"/installs//apps/x/env":                         maxFormBytes,
		avatarPhotoPath:                                 maxAvatarUploadBytes,
		peoplePath:                                      maxPeopleBody,
		"/team/settings":                                maxFormBytes,
	} {
		if got := bodyLimit(path); got != want {
			t.Errorf("%s: %d, want %d", path, got, want)
		}
	}
	if envFormBytes < 3*gateway.EnvMaxSetBytes {
		t.Error("the Environment's cap is under one full save, URL encoded")
	}
}

// A gateway older than the Environment: the page and a save say so.
func TestEnvOldGateway(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	f.g.mu.Lock()
	f.g.env.noEnv = true
	f.g.mu.Unlock()
	assertCustomerPage(t, "old", f.admin.do("GET", path, nil).Body.String(), oldGatewayText)
	r := envPost(f.admin, path, url.Values{"value.0": {"x"}})
	if r.code != http.StatusNotImplemented {
		t.Fatalf("save: %d", r.code)
	}
	assertCustomerPage(t, "old save", r.body, oldGatewayText)
	if n := len(f.g.envPatches()); n != 0 {
		t.Fatalf("%d patches", n)
	}
}

// A refused Restart now stays on the Environment page with the reason; a
// contributor's forged one changes nothing.
func TestEnvRestartNowRefused(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	app := "/installs/" + f.adminIn + "/apps/" + id
	f.g.mu.Lock()
	f.g.controlRefuse = controlRefusal{status: http.StatusConflict, reason: reasonBusy}
	f.g.mu.Unlock()
	rec := f.admin.do("POST", app+"/restart", url.Values{"csrf": {f.admin.csrf(path)}, "from": {"env"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Environment of") {
		t.Fatalf("refused restart: %d", rec.Code)
	}
	assertCustomerPage(t, "busy", rec.Body.String(), "shop is busy with another change. Try again in a minute.")
	con := f.con.do("POST", app+"/restart", url.Values{"csrf": {f.con.csrf(path)}, "from": {"env"}})
	if con.Code != http.StatusForbidden && con.Code != http.StatusNotFound {
		t.Fatalf("contributor restart: %d", con.Code)
	}
}

// Another team's member reaches neither the Environment nor a setup's
// way to it.
func TestEnvOtherTeamRefused(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	tid := addTemplateInstallRow(t, f.e, f.adminID, f.adminIn, id)
	outsider, _ := f.e.signedInBrowser("outsider@example.test", "192.0.2.119")
	for _, p := range []string{path, path + "?names=API_TOKEN", "/installs/" + f.adminIn + "/templates/" + tid + "/env"} {
		if rec := outsider.do("GET", p, nil); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "SITE_TITLE") {
			t.Errorf("GET %s: %d", p, rec.Code)
		}
	}
}

// The page's script checks a new name with the gateway's rules and
// sentences, read from the form: run with Node, it gives what
// gateway.EnvNameProblem gives.
func TestEnvScriptNameCheckWithNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	js, err := scriptFS.ReadFile("static/env.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	from, to := strings.Index(src, "  function words"), strings.Index(src, "  // checkRow")
	if from < 0 || to < from {
		t.Fatal("nameProblem not found")
	}
	reserved := append([]string{"DATABASE_URL"}, gateway.EnvReservedNames...)
	attrs := map[string]string{
		"data-env-name-texts": envNameTextsJSON, "data-env-shown-len": strconv.Itoa(gateway.EnvShownNameLen),
		"data-env-pattern": gateway.EnvNamePattern, "data-env-max-name": strconv.Itoa(gateway.EnvMaxNameLen),
		"data-env-reserved": strings.Join(reserved, " "), "data-env-prefixes": strings.Join(gateway.EnvReservedPrefixes, " "),
	}
	names := []string{"", "OK_NAME", "api_key", "1BAD", "BAD-NAME", "DATABASE_URL", "HATCHYARD_X", strings.Repeat("A", gateway.EnvMaxNameLen+1),
		"lower_" + strings.Repeat("x", 50), "http_proxy", "database_url", "path", "hatchyard_x", "Kubernetes_Port"}
	a, _ := json.Marshal(attrs)
	n, _ := json.Marshal(names)
	harness := src[from:to] + "\nvar attrs = " + string(a) + ";\nvar form = {getAttribute: function (k) { return attrs[k]; }};\n" +
		"process.stdout.write(JSON.stringify(" + string(n) + ".map(function (x) { return nameProblem(form, x); })));\n"
	file := filepath.Join(t.TempDir(), "names.js")
	if err := os.WriteFile(file, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, file).Output()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for i, name := range names {
		if want := gateway.EnvNameProblem(name, reserved); got[i] != want {
			t.Errorf("%q: the script says %q, the gateway %q", name, got[i], want)
		}
	}
}

// An app made through another connection to the workspace shows its names
// and states, not its plain values, and offers no form.
func TestEnvOtherConnectionShowsNoValues(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	if _, err := f.e.store.db.Exec(`UPDATE stack_apps SET key_sha256 = ? WHERE app_id = ?`, strings.Repeat("0", 64), id); err != nil {
		t.Fatal(err)
	}
	page := f.admin.do("GET", path, nil).Body.String()
	assertCustomerPage(t, "other connection", page, "SITE_TITLE", envNotOursText)
	if strings.Contains(page, "&lt;b&gt;Hi") || strings.Contains(page, `class="form env-form"`) {
		t.Fatal("another connection's app shows a value or a form")
	}
}

// keptForm is the Environment form as the page in body would post it:
// every input with a name and its value (ticked boxes only), with change
// laid over it.
func keptForm(t *testing.T, body string, change url.Values) url.Values {
	t.Helper()
	form := url.Values{}
	tag := regexp.MustCompile(`<input [^>]*>`)
	attr := func(in, name string) (string, bool) {
		m := regexp.MustCompile(` ` + name + `="([^"]*)"`).FindStringSubmatch(in)
		if m == nil {
			return "", false
		}
		return html.UnescapeString(m[1]), true
	}
	for _, in := range tag.FindAllString(between(body, `class="form env-form"`, "</form>"), -1) {
		name, ok := attr(in, "name")
		if !ok || strings.Contains(in, " disabled") {
			continue
		}
		if strings.Contains(in, `type="checkbox"`) && !strings.Contains(in, " checked") {
			continue
		}
		v, _ := attr(in, "value")
		form.Set(name, v)
	}
	if form.Get("csrf") == "" {
		t.Fatal("no form on the page")
	}
	for k, v := range change {
		form[k] = v
	}
	return form
}

// A and B change different rows from the same page: B's save is stale,
// and saving B's page again as drawn does not undo A's change.
func TestEnvStaleKeepsOthersChanges(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	f.g.mu.Lock()
	env := f.g.env.envs[id+" web"]
	env.Vars = append(env.Vars, gateway.EnvVar{Name: "PUBLIC_URL", Value: "https://old.example.com", HasValue: true})
	f.g.mu.Unlock()
	if r := envPost(f.dev, path, url.Values{"rows": {"7"}, "was.3": {"PUBLIC_URL"}, "value.3": {"https://old.example.com"}, "value.0": {"Set by A"}}); r.code != http.StatusSeeOther {
		t.Fatalf("A: %d %s", r.code, r.body)
	}
	r := envPost(f.admin, path, url.Values{"rows": {"7"}, "was.3": {"PUBLIC_URL"}, "value.3": {"https://new.example.com"}, "name.4": {"B_NEW"}, "value.4": {"b"}})
	if r.code != http.StatusConflict || strings.Contains(r.body, "https://new.example.com") || !strings.Contains(r.body, `value="Set by A"`) {
		t.Fatalf("B stale: %d", r.code)
	}
	again := envPost2(f.admin, path, keptForm(t, r.body, nil))
	if again.Code != http.StatusSeeOther {
		t.Fatalf("B again: %d %s", again.Code, between(again.Body.String(), "<main", "</main>"))
	}
	p := f.g.envPatches()
	last := p[len(p)-1].Patch
	if _, touched := last.Set["SITE_TITLE"]; touched || len(last.Set) != 1 || last.Set["B_NEW"].Value == nil {
		t.Fatalf("B's second save: %+v", last)
	}
}

// A teammate removes a secret while another page is open: the stale page
// doesn't bring it back, as a row or at the next save.
func TestEnvStaleDoesNotBringBackRemoved(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	if r := envPost(f.dev, path, url.Values{"remove.1": {"on"}}); r.code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", r.code, r.body)
	}
	r := envPost(f.admin, path, url.Values{"value.0": {"Other title"}})
	form := between(r.body, `class="form env-form"`, "</form>")
	if r.code != http.StatusConflict || strings.Contains(form, "STRIPE_SECRET_KEY") {
		t.Fatalf("stale: %d, the form still lists the removed secret: %v", r.code, strings.Contains(form, "STRIPE_SECRET_KEY"))
	}
	again := envPost2(f.admin, path, keptForm(t, r.body, url.Values{"value.0": {"Other title"}}))
	if again.Code != http.StatusSeeOther {
		t.Fatalf("again: %d", again.Code)
	}
	p := f.g.envPatches()
	if last := p[len(p)-1].Patch; len(last.Set) != 1 || last.Set["SITE_TITLE"].Value == nil {
		t.Fatalf("second save: %+v", last)
	}
}

// A refused save with the version unchanged keeps a secret being made
// plain as a secret, with no value kept.
func TestEnvKeptSecretMadePlainKeepsNoValue(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	r := envPost(f.admin, path, url.Values{"secret.1": nil, "value.1": {"plain-attempt-value"}, "name.3": {"9BAD"}})
	if r.code != http.StatusBadRequest || strings.Contains(r.body, "plain-attempt-value") || !strings.Contains(r.body, `<input type="hidden" name="was.1" value="STRIPE_SECRET_KEY">`) {
		t.Fatalf("refused: %d", r.code)
	}
	assertCustomerPage(t, "kept", r.body, envRetypeText)
}

// envPost2 posts form to path as b.
func envPost2(b *browser, path string, form url.Values) *httptest.ResponseRecorder {
	return b.do("POST", path, form)
}
