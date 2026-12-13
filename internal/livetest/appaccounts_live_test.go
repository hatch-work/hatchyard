//go:build live

package livetest

// TestLiveAppAccounts is layer 4 of the tests for per-member app accounts
// (personal sign-in: "Sign in with Hatchyard" inside an app; design: app
// accounts, "How it is tested"). It runs against a real server and a real
// console, with the real apps, and signs people in the way a browser does
// (SignInToApp, appsignin.go). Like the front door's live test
// (gateway/door_live_test.go) it is opt-in and checks what unit tests
// cannot; unlike it, it makes no cluster and fakes no console: it needs a
// throwaway server that already runs Gitea and Jenkins, and a console it
// can sign people in at.
//
// What it does, in order:
//
//  1. Installs Open WebUI on the server (with a made-up OpenAI key), turns
//     its personal sign-in on and waits for the state "on".
//  2. Turns personal sign-in on for Gitea and Jenkins (when it was off) and
//     waits for "on".
//  3. Makes a throwaway private repository in the yard organisation (with a
//     one-line Dockerfile), a throwaway parameterized Jenkins job with no
//     steps, and a client key for the gateway's Gitea and Jenkins tools.
//  4. Per app: the admin lands as admin; the developer can push to the
//     throwaway repository (a file written with a token the developer made
//     in their own Gitea session) and has Job/Build in Jenkins; the reader
//     (a contributor on the team) cannot push and has no Job/Build; the
//     outsider is refused by the console; the emergency admin login still
//     works; a role lowered with PATCH roles shows at the next sign-in.
//     For Open WebUI also: with member_scope listed, the reader taken off
//     the list is refused at the next sign-in, and the gateway's switch-off
//     call reaches Open WebUI (the reader's account turns pending) within
//     five minutes.
//  5. The server's own tools still work with sign-in on: gitea.repo_get
//     and jenkins.jobs_list (reads), and jenkins.build_start of the
//     throwaway repository followed by jenkins.build_wait (a build).
//
// Cleanup runs even when a step fails (t.Cleanup): the roles and the list
// go back, personal sign-in is turned off again for each app it turned on,
// the Gitea and Jenkins accounts that the test people did not have before
// the run are deleted, the repository, the job and the client key are
// deleted, and Open WebUI is removed with its data and its record deleted.
// The console's own accounts are not touched: the console has no API to
// make or delete people (invites go by mail), so the test takes them from
// a file (below) and leaves them as they were.
//
// Sign-ins are paced 3 seconds apart: the console allows 30 authorize
// calls a minute from one address. The run takes about 30 to 40 minutes,
// most of it waiting for Open WebUI to install and for the three apps to
// restart with sign-in on and off.
//
// Settings (environment variables; the test is skipped without the first):
//
//	HATCHYARD_APPACCT_GATEWAY   the server's gateway, such as https://yard.example.test
//	HATCHYARD_APPACCT_CONSOLE   the console the server signs people in at, such as https://console.example.test
//	HATCHYARD_APPACCT_KEY_FILE  a file holding the server's operator key
//	HATCHYARD_APPACCT_PEOPLE    a JSON file with the four test people (below)
//	HATCHYARD_APPACCT_CA_FILE   optional: a PEM file of a certificate authority
//	                            to trust as well, for a server with its own
//
// The people file, kept outside the repository with mode 0600:
//
//	{
//	  "admin":     {"id": 101, "email": "admin@example.test",     "password": "..."},
//	  "developer": {"id": 102, "email": "developer@example.test", "password": "..."},
//	  "reader":    {"id": 103, "email": "reader@example.test",    "password": "..."},
//	  "outsider":  {"email": "outsider@example.test", "password": "..."}
//	}
//
// admin, developer and reader are console accounts on the server's team
// with the team roles admin, developer and contributor; id is each one's
// console account id. outsider is a console account on another team, or
// on none. None of them may have two-step sign-in. The server must be a
// throwaway one: it needs Gitea and Jenkins installed (hatchyard add gitea,
// hatchyard add jenkins), sign-in turned on for it in the console, a
// domain (not IP mode), and room for Open WebUI.
//
//	HATCHYARD_APPACCT_GATEWAY=https://yard.example.test \
//	HATCHYARD_APPACCT_CONSOLE=https://console.example.test \
//	HATCHYARD_APPACCT_KEY_FILE=$HOME/.hatch/appacct-key \
//	HATCHYARD_APPACCT_PEOPLE=$HOME/.hatch/appacct-people.json \
//	  go test -tags live -timeout 90m -run TestLiveAppAccounts ./internal/livetest/ -v
//
// Nothing it logs holds a password, key, token, code or cookie value.

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

const (
	acctGatewayEnv = "HATCHYARD_APPACCT_GATEWAY"
	acctConsoleEnv = "HATCHYARD_APPACCT_CONSOLE"
	acctKeyEnv     = "HATCHYARD_APPACCT_KEY_FILE"
	acctPeopleEnv  = "HATCHYARD_APPACCT_PEOPLE"
	acctCAEnv      = "HATCHYARD_APPACCT_CA_FILE"

	// acctBudget is the run's, before cleanup; each cleanup has its own
	// time (acctCleanupTime), so go test's -timeout must allow both.
	acctBudget      = 60 * time.Minute
	acctCleanupTime = 15 * time.Minute
	// acctSignInGap paces sign-ins: 20 a minute, under the console's 30.
	acctSignInGap = 3 * time.Second
	// acctSettle bounds an install, and a restart for sign-in on or off.
	acctSettle = 20 * time.Minute
	// acctListWait bounds how long the console takes to refuse someone
	// taken off a list (the gateway sends the people within seconds).
	acctListWait = 2 * time.Minute
	// acctDropWait bounds the gateway's switch-off call reaching the app.
	acctDropWait = 5 * time.Minute
	// acctBuildWait bounds the build the tools check starts.
	acctBuildWait = 15 * time.Minute

	acctWebUIRecipe = "open-webui"
	// acctGiteaSource is the name of Gitea's OpenID Connect source
	// (bundles/gitea: redirect path /user/oauth2/hatchyard/callback).
	acctGiteaSource = "hatchyard"
	acctGiteaAdmin  = "hatchyard-admin"
	acctOrg         = "yard"
	// acctJenkinsAdmin is JENKINS_ADMIN_USER (bundles/jenkins/values.yaml).
	acctJenkinsAdmin = "admin"
)

// acctPerson is one test person from the people file.
type acctPerson struct {
	ID       int64  `json:"id"`
	Email    string `json:"email"`
	Password string `json:"password"`
	// label names the person in logs: admin, developer, reader, outsider.
	label string
}

func (p acctPerson) person() Person { return Person{Email: p.Email, Password: p.Password} }

type acctPeople struct {
	Admin     acctPerson `json:"admin"`
	Developer acctPerson `json:"developer"`
	Reader    acctPerson `json:"reader"`
	Outsider  acctPerson `json:"outsider"`
}

func (ps acctPeople) all() []acctPerson {
	return []acctPerson{ps.Admin, ps.Developer, ps.Reader, ps.Outsider}
}

// acctRun is one run of the test.
type acctRun struct {
	t       *testing.T
	console *url.URL
	gw      *acctGateway
	// hc trusts the optional CA; it has no cookie jar and follows
	// redirects.
	hc     *http.Client
	people acctPeople
	step   int
	last   time.Time

	// Learned on the way.
	webui         gateway.App
	webuiBase     *url.URL
	webuiLogin    gateway.AppLogin
	giteaBase     *url.URL
	jenkinsBase   *url.URL
	giteaPassword string
	jenkinsPass   string
	jenkinsBasic  string // the gateway's own Jenkins API token, as a Basic value
	repo          string // in acctOrg
	job           string
	mcpKey        string
}

func TestLiveAppAccounts(t *testing.T) {
	if os.Getenv(acctGatewayEnv) == "" {
		t.Skipf("Set %s (and the others named at the top of appaccounts_live_test.go) to run the live test of personal sign-in.", acctGatewayEnv)
	}
	r := newAcctRun(t)
	ctx, cancel := context.WithTimeout(context.Background(), acctBudget)
	defer cancel()

	r.stepf("the gateway answers with the operator key, and Gitea and Jenkins can sign people in")
	r.checkServer(ctx)

	r.stepf("install Open WebUI and wait for it to run")
	r.installWebUI(ctx)

	r.stepf("turn on personal sign-in for Open WebUI and wait for on")
	r.turnAppSigninOn(ctx)

	r.stepf("turn on personal sign-in for Gitea and Jenkins and wait for on")
	r.turnBundlesOn(ctx)

	r.stepf("note the test people's Gitea and Jenkins accounts before anyone signs in, so only new ones are deleted")
	r.noteAccounts(ctx)

	r.stepf("make a throwaway repository in %s, a throwaway Jenkins job and a client key for the tools", acctOrg)
	r.makeThrowaways(ctx)

	// Each app's checks are a subtest: one app failing does not hide the
	// others.
	t.Run("OpenWebUI", func(t *testing.T) { r.checkWebUI(ctx, t) })
	t.Run("Gitea", func(t *testing.T) { r.checkGitea(ctx, t) })
	t.Run("Jenkins", func(t *testing.T) { r.checkJenkins(ctx, t) })
	t.Run("ServerTools", func(t *testing.T) { r.checkTools(ctx, t) })
}

func newAcctRun(t *testing.T) *acctRun {
	t.Helper()
	get := func(name, what string) string {
		v := strings.TrimSpace(os.Getenv(name))
		if v == "" {
			t.Fatalf("Set %s: %s (see the top of appaccounts_live_test.go).", name, what)
		}
		return v
	}
	gwRaw := get(acctGatewayEnv, "the server's gateway, such as https://yard.example.test")
	consoleRaw := get(acctConsoleEnv, "the console, such as https://console.example.test")
	keyFile := get(acctKeyEnv, "a file holding the server's operator key")
	peopleFile := get(acctPeopleEnv, "a JSON file with the four test people")

	gwURL, err := url.Parse(strings.TrimRight(gwRaw, "/"))
	if err != nil || gwURL.Scheme != "https" || gwURL.Host == "" {
		t.Fatalf("%s must be an https address, such as https://yard.example.test.", acctGatewayEnv)
	}
	console, err := url.Parse(strings.TrimRight(consoleRaw, "/"))
	if err != nil || console.Scheme != "https" || console.Host == "" {
		t.Fatalf("%s must be an https address, such as https://console.example.test.", acctConsoleEnv)
	}
	keyBytes, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatalf("The operator key file named by %s could not be read: %v", acctKeyEnv, err)
	}
	key := strings.TrimSpace(string(keyBytes))
	if key == "" {
		t.Fatalf("The operator key file named by %s is empty.", acctKeyEnv)
	}

	people := readAcctPeople(t, peopleFile)

	tr := http.DefaultTransport.(*http.Transport).Clone()
	if caFile := strings.TrimSpace(os.Getenv(acctCAEnv)); caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			t.Fatalf("The CA file named by %s could not be read: %v", acctCAEnv, err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			t.Fatalf("The CA file named by %s holds no PEM certificate.", acctCAEnv)
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	hc := &http.Client{Transport: tr, Timeout: 2 * time.Minute}
	return &acctRun{
		t: t, console: console, hc: hc, people: people,
		gw: &acctGateway{base: gwURL.String(), key: key, hc: hc},
	}
}

func readAcctPeople(t *testing.T, file string) acctPeople {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("The people file named by %s could not be read: %v", acctPeopleEnv, err)
	}
	var ps acctPeople
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ps); err != nil {
		t.Fatalf("The people file named by %s is not the JSON expected (see the top of appaccounts_live_test.go): %s", acctPeopleEnv, redact(err.Error()))
	}
	ps.Admin.label, ps.Developer.label, ps.Reader.label, ps.Outsider.label = "admin", "developer", "reader", "outsider"
	seen := map[string]bool{}
	for _, p := range ps.all() {
		p.Email = strings.ToLower(strings.TrimSpace(p.Email))
		if p.Email == "" || !strings.Contains(p.Email, "@") || p.Password == "" {
			t.Fatalf("The people file needs an email and a password for %s.", p.label)
		}
		if seen[p.Email] {
			t.Fatalf("The people file gives %s an email another person has; each needs their own account.", p.label)
		}
		seen[p.Email] = true
		if p.label != "outsider" && p.ID <= 0 {
			t.Fatalf("The people file needs %s's console account id (id), above 0.", p.label)
		}
	}
	for _, p := range []*acctPerson{&ps.Admin, &ps.Developer, &ps.Reader, &ps.Outsider} {
		p.Email = strings.ToLower(strings.TrimSpace(p.Email))
	}
	return ps
}

func (r *acctRun) stepf(format string, args ...any) {
	r.step++
	r.t.Logf("==== STEP %d: %s", r.step, fmt.Sprintf(format, args...))
}

// --- the gateway's API ---

// acctGateway calls the server's gateway API with the operator key.
type acctGateway struct {
	base string
	key  string
	hc   *http.Client
}

// do sends in as JSON (when not nil) and reads a 2xx answer into out (when
// not nil). It returns the status and the body; an error only when there
// was no answer, or a 2xx answer was not the JSON expected.
func (g *acctGateway) do(ctx context.Context, method, path string, in, out any) (int, []byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+g.key)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.hc.Do(req)
	if err != nil {
		return 0, nil, errors.New(redactErr(err))
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%s %s: %s", method, path, redactErr(err))
	}
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, b, fmt.Errorf("%s %s answered %d with something other than the JSON expected", method, path, resp.StatusCode)
		}
	}
	return resp.StatusCode, b, nil
}

// must is do, failing t unless the status is want.
func (g *acctGateway) must(ctx context.Context, t *testing.T, method, path string, in, out any, want int) {
	t.Helper()
	code, body, err := g.do(ctx, method, path, in, out)
	if err != nil {
		t.Fatalf("The gateway's %s %s failed: %v", method, path, err)
	}
	if code != want {
		t.Fatalf("The gateway answered %s %s with %d, want %d: %s", method, path, code, want, gatewaySaid(body))
	}
}

// gatewaySaid is the sentence in a gateway answer's error, or a short
// redacted piece of the body.
func gatewaySaid(b []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return redact(clip(e.Error))
	}
	return redact(clip(strings.TrimSpace(string(b))))
}

func (r *acctRun) app(ctx context.Context, id string) (gateway.App, int, error) {
	var a gateway.App
	code, body, err := r.gw.do(ctx, http.MethodGet, "/api/apps/"+id, nil, &a)
	if err == nil && code != http.StatusOK {
		err = fmt.Errorf("GET /api/apps/%s answered %d: %s", id, code, gatewaySaid(body))
	}
	return a, code, err
}

func (r *acctRun) bundle(ctx context.Context, name string) (gateway.BundleView, int, error) {
	var b gateway.BundleView
	code, body, err := r.gw.do(ctx, http.MethodGet, "/api/bundles/"+name, nil, &b)
	if err == nil && code != http.StatusOK {
		err = fmt.Errorf("GET /api/bundles/%s answered %d: %s", name, code, gatewaySaid(body))
	}
	return b, code, err
}

func (r *acctRun) secret(ctx context.Context, bundle, name string) string {
	var v struct {
		Value string `json:"value"`
	}
	r.gw.must(ctx, r.t, http.MethodGet, "/api/secrets/"+bundle+"/"+name, nil, &v, http.StatusOK)
	if v.Value == "" {
		r.t.Fatalf("The gateway keeps %s's secret %s empty.", bundle, name)
	}
	return v.Value
}

// acctWait calls check every few seconds until it says done, an error, or
// limit passes. check's note says what it saw, for the timeout message.
func acctWait(ctx context.Context, what string, limit time.Duration, check func() (done bool, note string, err error)) error {
	deadline := time.Now().Add(limit)
	note := ""
	for {
		done, n, err := check()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if n != "" {
			note = n
		}
		if time.Now().After(deadline) {
			if note == "" {
				note = "nothing changed"
			}
			return fmt.Errorf("%s did not happen within %s (last seen: %s)", what, limit, note)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: the run's time ran out (last seen: %s)", what, note)
		case <-time.After(5 * time.Second):
		}
	}
}

// signinState reads a personal sign-in's state; failed is an error.
func signinState(ps *gateway.AppPersonalSignin, what string) (string, error) {
	if ps == nil {
		return "", fmt.Errorf("the gateway shows no personal sign-in for %s", what)
	}
	if ps.State == gateway.SigninFailed {
		return ps.State, fmt.Errorf("personal sign-in for %s failed: %s", what, ps.Message)
	}
	return ps.State, nil
}

// cleanupCtx is a fresh context for one cleanup.
func cleanupCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), acctCleanupTime)
}

// --- step 1: the server ---

func (r *acctRun) checkServer(ctx context.Context) {
	t := r.t
	r.gw.must(ctx, t, http.MethodGet, "/api/install", nil, nil, http.StatusOK)
	for _, name := range []string{"gitea", "jenkins"} {
		b, code, err := r.bundle(ctx, name)
		if code == http.StatusNotFound {
			t.Fatalf("%s is not installed on this server: install it (hatchyard add %s) and run the test again.", blockName(name), name)
		}
		if err != nil {
			t.Fatal(err)
		}
		if b.PersonalSignin == nil || !b.PersonalSignin.Available {
			t.Fatalf("%s on this server cannot sign people in with Hatchyard (personal_signin.available is not true): upgrade it to the newest revision first.", blockName(name))
		}
	}
	r.giteaPassword = r.secret(ctx, "gitea", "admin-password")
	r.jenkinsPass = r.secret(ctx, "jenkins", "admin-password")
	r.jenkinsBasic = r.secret(ctx, "jenkins", "admin-basic")
}

func blockName(name string) string {
	switch name {
	case "gitea":
		return "Gitea"
	case "jenkins":
		return "Jenkins"
	}
	return name
}

// --- step 2: Open WebUI ---

func (r *acctRun) installWebUI(ctx context.Context) {
	t := r.t
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatalf("The recipes could not be read: %v", err)
	}
	rec := all[acctWebUIRecipe]
	if rec == nil {
		t.Fatalf("There is no %s recipe in this checkout.", acctWebUIRecipe)
	}
	name := "livetest-chat-" + randomHex(t, 3)
	var a gateway.App
	r.gw.must(ctx, t, http.MethodPost, "/api/apps", gateway.AppInput{Name: name, Recipe: acctWebUIRecipe, Access: "anyone", CreatedBy: "livetest"}, &a, http.StatusCreated)
	r.webui = a
	t.Logf("Open WebUI is app %s (%s).", a.Name, a.ID)
	// Last to run: remove the app with its data, then delete its record.
	t.Cleanup(func() { r.removeWebUI(a) })
	for need, fields := range rec.RequiredCredentialFields() {
		for _, f := range fields {
			v := "not-a-real-" + f + "-livetest-" + randomHex(t, 6)
			r.gw.must(ctx, t, http.MethodPut, "/api/apps/"+a.ID+"/secrets/"+need+"."+f, map[string]string{"value": v}, nil, http.StatusNoContent)
		}
	}
	r.gw.must(ctx, t, http.MethodPost, "/api/installs", gateway.InstallInput{Kind: "recipe", Action: "add", App: a.ID, RequestedBy: "livetest"}, nil, http.StatusCreated)
	err = acctWait(ctx, "Open WebUI running with its admin login made", acctSettle, func() (bool, string, error) {
		cur, _, err := r.app(ctx, a.ID)
		if err != nil {
			return false, err.Error(), nil
		}
		if cur.State == "failed" {
			return false, "", fmt.Errorf("Open WebUI did not install: its state is failed")
		}
		r.webui = cur
		return cur.State == "running" && cur.Login == "ready" && len(cur.Hosts) > 0, "state " + cur.State + ", login " + cur.Login, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.RevealToken == "" {
		t.Fatal("The gateway's answer to the new app carried no reveal token, so the emergency admin login cannot be read.")
	}
	r.gw.must(ctx, t, http.MethodPost, "/api/apps/"+a.ID+"/login/reveal", map[string]string{"token": a.RevealToken}, &r.webuiLogin, http.StatusOK)
	if r.webuiLogin.Username == "" || r.webuiLogin.Password == "" {
		t.Fatal("Open WebUI's admin login came back without a username or password.")
	}
}

func (r *acctRun) removeWebUI(a gateway.App) {
	t := r.t
	ctx, cancel := cleanupCtx()
	defer cancel()
	// A sign-in change still under way refuses the removal for a while.
	err := acctWait(ctx, "the gateway taking Open WebUI's removal", 5*time.Minute, func() (bool, string, error) {
		code, body, err := r.gw.do(ctx, http.MethodPost, "/api/installs", gateway.InstallInput{Kind: "recipe", Action: "remove", App: a.ID, Purge: true, RequestedBy: "livetest"}, nil)
		if err != nil {
			return false, err.Error(), nil
		}
		switch {
		case code < 300:
			return true, "", nil
		case code == http.StatusConflict:
			return false, gatewaySaid(body), nil
		}
		return false, "", fmt.Errorf("the gateway answered the removal of Open WebUI with %d: %s", code, gatewaySaid(body))
	})
	if err == nil {
		err = acctWait(ctx, "Open WebUI removed", acctSettle, func() (bool, string, error) {
			cur, code, err := r.app(ctx, a.ID)
			if code == http.StatusNotFound {
				return true, "", nil
			}
			if err != nil {
				return false, err.Error(), nil
			}
			return cur.State == "removed", "state " + cur.State, nil
		})
	}
	if err == nil {
		code, body, derr := r.gw.do(ctx, http.MethodDelete, "/api/apps/"+a.ID, nil, nil)
		switch {
		case derr != nil:
			err = derr
		case code != http.StatusNoContent && code != http.StatusNotFound:
			err = fmt.Errorf("deleting its record answered %d: %s", code, gatewaySaid(body))
		}
	}
	if err != nil {
		t.Errorf("Cleanup: Open WebUI (%s, %s) could not be removed: %v. Remove it in the console.", a.Name, a.ID, err)
		return
	}
	t.Logf("Cleanup: Open WebUI removed with its data, and its record deleted.")
}

// --- steps 3 and 4: personal sign-in on ---

func (r *acctRun) turnAppSigninOn(ctx context.Context) {
	t := r.t
	id := r.webui.ID
	t.Cleanup(func() { r.appSigninOff(id) })
	r.gw.must(ctx, t, http.MethodPost, "/api/apps/"+id+"/personal-signin", map[string]bool{"on": true}, nil, http.StatusAccepted)
	err := acctWait(ctx, "Open WebUI's personal sign-in on", acctSettle, func() (bool, string, error) {
		a, _, err := r.app(ctx, id)
		if err != nil {
			return false, err.Error(), nil
		}
		st, err := signinState(a.PersonalSignin, "Open WebUI")
		if err != nil {
			return false, "", err
		}
		r.webui = a
		return st == gateway.SigninOn && a.SigninURL != "", st, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	r.webuiBase = originOf(t, r.webui.SigninURL, "Open WebUI")
}

func (r *acctRun) appSigninOff(id string) {
	ctx, cancel := cleanupCtx()
	defer cancel()
	err := r.signinOff(ctx, "/api/apps/"+id+"/personal-signin", func() (*gateway.AppPersonalSignin, error) {
		a, _, err := r.app(ctx, id)
		return a.PersonalSignin, err
	})
	if err != nil {
		r.t.Errorf("Cleanup: Open WebUI's personal sign-in could not be turned off: %v", err)
		return
	}
	r.t.Logf("Cleanup: Open WebUI's personal sign-in is off.")
}

// signinOff turns a personal sign-in off at path and waits for off,
// trying again while a change is under way.
func (r *acctRun) signinOff(ctx context.Context, path string, read func() (*gateway.AppPersonalSignin, error)) error {
	err := acctWait(ctx, "the gateway taking the change", 5*time.Minute, func() (bool, string, error) {
		code, body, err := r.gw.do(ctx, http.MethodPost, path, map[string]bool{"on": false}, nil)
		if err != nil {
			return false, err.Error(), nil
		}
		switch {
		case code == http.StatusAccepted || code == http.StatusOK:
			return true, "", nil
		case code == http.StatusConflict:
			return false, gatewaySaid(body), nil
		}
		return false, "", fmt.Errorf("the gateway answered %d: %s", code, gatewaySaid(body))
	})
	if err != nil {
		return err
	}
	return acctWait(ctx, "personal sign-in off", acctSettle, func() (bool, string, error) {
		ps, err := read()
		if err != nil {
			return false, err.Error(), nil
		}
		if ps == nil {
			return true, "", nil
		}
		// Failed while turning off: say so, do not wait for ever.
		if ps.State == gateway.SigninFailed {
			return false, "", fmt.Errorf("it failed: %s", ps.Message)
		}
		return ps.State == gateway.SigninOff, ps.State, nil
	})
}

func (r *acctRun) turnBundlesOn(ctx context.Context) {
	t := r.t
	for _, name := range []string{"gitea", "jenkins"} {
		b, _, err := r.bundle(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if b.PersonalSignin.State == gateway.SigninOn {
			t.Logf("%s's personal sign-in was already on; it is left on afterwards.", blockName(name))
			continue
		}
		if b.PersonalSignin.State != gateway.SigninOff {
			t.Fatalf("%s's personal sign-in is %s, not off or on: wait for it to settle (or fix it) and run the test again.", blockName(name), b.PersonalSignin.State)
		}
		t.Cleanup(func() { r.bundleSigninOff(name) })
		// The two blocks may not change at once: try again while busy.
		err = acctWait(ctx, blockName(name)+" taking personal sign-in on", 10*time.Minute, func() (bool, string, error) {
			code, body, err := r.gw.do(ctx, http.MethodPost, "/api/bundles/"+name+"/personal-signin", map[string]bool{"on": true}, nil)
			if err != nil {
				return false, err.Error(), nil
			}
			switch {
			case code == http.StatusAccepted:
				return true, "", nil
			case code == http.StatusConflict:
				return false, gatewaySaid(body), nil
			}
			return false, "", fmt.Errorf("the gateway answered %d: %s", code, gatewaySaid(body))
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"gitea", "jenkins"} {
		var b gateway.BundleView
		err := acctWait(ctx, blockName(name)+"'s personal sign-in on", acctSettle, func() (bool, string, error) {
			var err error
			b, _, err = r.bundle(ctx, name)
			if err != nil {
				return false, err.Error(), nil
			}
			st, err := signinState(b.PersonalSignin, blockName(name))
			if err != nil {
				return false, "", err
			}
			return st == gateway.SigninOn && b.SigninURL != "", st, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		base := originOf(t, b.SigninURL, blockName(name))
		if name == "gitea" {
			r.giteaBase = base
		} else {
			r.jenkinsBase = base
		}
	}
}

func (r *acctRun) bundleSigninOff(name string) {
	ctx, cancel := cleanupCtx()
	defer cancel()
	err := r.signinOff(ctx, "/api/bundles/"+name+"/personal-signin", func() (*gateway.AppPersonalSignin, error) {
		b, _, err := r.bundle(ctx, name)
		return b.PersonalSignin, err
	})
	if err != nil {
		r.t.Errorf("Cleanup: %s's personal sign-in could not be turned off: %v", blockName(name), err)
		return
	}
	r.t.Logf("Cleanup: %s's personal sign-in is off.", blockName(name))
}

// originOf is the scheme and host of raw.
func originOf(t *testing.T, raw, what string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		t.Fatalf("%s's sign-in address is not an https address.", what)
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}
}

// --- step 5: accounts there before ---

func (r *acctRun) noteAccounts(ctx context.Context) {
	t := r.t
	giteaHad := map[string]bool{}
	users, err := r.giteaUsers(ctx)
	if err != nil {
		t.Fatalf("Gitea's users could not be listed with its admin login: %v", err)
	}
	for _, u := range users {
		giteaHad[strings.ToLower(u.Email)] = true
	}
	jenkinsHad := map[string]bool{}
	for _, p := range r.people.all() {
		code, _, err := r.jenkinsCall(ctx, http.MethodGet, "/user/"+url.PathEscape(p.Email)+"/api/json?tree=id", nil, "")
		if err != nil {
			t.Fatalf("Jenkins could not be asked for the %s's user: %v", p.label, err)
		}
		jenkinsHad[p.Email] = code == http.StatusOK
	}
	t.Cleanup(func() { r.deleteNewAccounts(giteaHad, jenkinsHad) })
}

type acctGiteaUser struct {
	Login string `json:"login"`
	Email string `json:"email"`
}

// giteaUsers lists every Gitea user (admin only), 50 a page.
func (r *acctRun) giteaUsers(ctx context.Context) ([]acctGiteaUser, error) {
	var all []acctGiteaUser
	for page := 1; page <= 100; page++ {
		var got []acctGiteaUser
		code, body, err := r.giteaCall(ctx, http.MethodGet, "/api/v1/admin/users?limit=50&page="+strconv.Itoa(page), nil, &got)
		if err != nil {
			return nil, err
		}
		if code != http.StatusOK {
			return nil, fmt.Errorf("GET /api/v1/admin/users answered %d: %s", code, gatewaySaid(body))
		}
		all = append(all, got...)
		if len(got) < 50 {
			return all, nil
		}
	}
	return all, nil
}

func (r *acctRun) deleteNewAccounts(giteaHad, jenkinsHad map[string]bool) {
	t := r.t
	ctx, cancel := cleanupCtx()
	defer cancel()
	users, err := r.giteaUsers(ctx)
	if err != nil {
		t.Errorf("Cleanup: Gitea's users could not be listed, so the test people's new Gitea accounts were not deleted: %v", err)
	}
	for _, p := range r.people.all() {
		for _, u := range users {
			if strings.ToLower(u.Email) != p.Email || giteaHad[p.Email] || u.Login == acctGiteaAdmin {
				continue
			}
			code, body, err := r.giteaCall(ctx, http.MethodDelete, "/api/v1/admin/users/"+url.PathEscape(u.Login)+"?purge=true", nil, nil)
			if err != nil || (code != http.StatusNoContent && code != http.StatusNotFound) {
				t.Errorf("Cleanup: the %s's Gitea account could not be deleted (%d %s %v); delete it in Gitea.", p.label, code, gatewaySaid(body), err)
				continue
			}
			t.Logf("Cleanup: the %s's Gitea account is deleted.", p.label)
		}
		if jenkinsHad[p.Email] {
			continue
		}
		user := "/user/" + url.PathEscape(p.Email)
		code, _, err := r.jenkinsCall(ctx, http.MethodGet, user+"/api/json?tree=id", nil, "")
		if err != nil || code == http.StatusNotFound {
			continue
		}
		code, _, err = r.jenkinsCall(ctx, http.MethodPost, user+"/doDelete", nil, "")
		if err != nil || code >= 400 {
			t.Errorf("Cleanup: the %s's Jenkins user could not be deleted (%d %v); delete it in Jenkins.", p.label, code, err)
			continue
		}
		t.Logf("Cleanup: the %s's Jenkins user is deleted.", p.label)
	}
}

// --- step 6: throwaway things ---

func (r *acctRun) makeThrowaways(ctx context.Context) {
	t := r.t
	// The repository, private, in the yard organisation, with a commit on
	// main and a Dockerfile for the build.
	r.repo = "livetest-signin-" + randomHex(t, 4)
	code, body, err := r.giteaCall(ctx, http.MethodPost, "/api/v1/orgs/"+acctOrg+"/repos", map[string]any{
		"name": r.repo, "private": true, "auto_init": true, "default_branch": "main",
		"description": "Hatchyard live test of personal sign-in; deleted at the end of the run",
	}, nil)
	if err != nil || code != http.StatusCreated {
		t.Fatalf("Gitea did not make the throwaway repository %s/%s (%d %s %v).", acctOrg, r.repo, code, gatewaySaid(body), err)
	}
	repo := r.repo
	t.Cleanup(func() {
		ctx, cancel := cleanupCtx()
		defer cancel()
		code, body, err := r.giteaCall(ctx, http.MethodDelete, "/api/v1/repos/"+acctOrg+"/"+repo, nil, nil)
		if err != nil || (code != http.StatusNoContent && code != http.StatusNotFound) {
			t.Errorf("Cleanup: the throwaway repository %s/%s could not be deleted (%d %s %v); delete it in Gitea.", acctOrg, repo, code, gatewaySaid(body), err)
			return
		}
		t.Logf("Cleanup: the throwaway repository %s/%s is deleted.", acctOrg, repo)
	})
	code, body, err = r.giteaCall(ctx, http.MethodPost, "/api/v1/repos/"+acctOrg+"/"+r.repo+"/contents/Dockerfile", map[string]any{
		"content": b64("FROM scratch\nCOPY README.md /README.md\n"), "message": "Add a Dockerfile for the live test", "branch": "main",
	}, nil)
	if err != nil || code != http.StatusCreated {
		t.Fatalf("Gitea did not take the throwaway repository's Dockerfile (%d %s %v).", code, gatewaySaid(body), err)
	}

	// The job: parameterized (JenkinsLanding's Job/Build check needs
	// parameters, so its post cannot start a build) and with no steps.
	r.job = "livetest-signin-" + randomHex(t, 4)
	config := `<?xml version='1.1' encoding='UTF-8'?>
<project>
  <description>Hatchyard live test of personal sign-in; deleted at the end of the run.</description>
  <keepDependencies>false</keepDependencies>
  <properties>
    <hudson.model.ParametersDefinitionProperty>
      <parameterDefinitions>
        <hudson.model.StringParameterDefinition>
          <name>NOTE</name>
          <defaultValue></defaultValue>
          <trim>true</trim>
        </hudson.model.StringParameterDefinition>
      </parameterDefinitions>
    </hudson.model.ParametersDefinitionProperty>
  </properties>
  <scm class="hudson.scm.NullSCM"/>
  <canRoam>true</canRoam>
  <disabled>false</disabled>
  <blockBuildWhenDownstreamBuilding>false</blockBuildWhenDownstreamBuilding>
  <blockBuildWhenUpstreamBuilding>false</blockBuildWhenUpstreamBuilding>
  <triggers/>
  <concurrentBuild>false</concurrentBuild>
  <builders/>
  <publishers/>
  <buildWrappers/>
</project>
`
	code, _, err = r.jenkinsCall(ctx, http.MethodPost, "/createItem?name="+url.QueryEscape(r.job), []byte(config), "application/xml")
	if err != nil || code != http.StatusOK {
		t.Fatalf("Jenkins did not make the throwaway job %s (%d %v).", r.job, code, err)
	}
	job := r.job
	t.Cleanup(func() {
		ctx, cancel := cleanupCtx()
		defer cancel()
		code, _, err := r.jenkinsCall(ctx, http.MethodPost, "/job/"+url.PathEscape(job)+"/doDelete", nil, "")
		if err != nil || (code >= 400 && code != http.StatusNotFound) {
			t.Errorf("Cleanup: the throwaway Jenkins job %s could not be deleted (%d %v); delete it in Jenkins.", job, code, err)
			return
		}
		t.Logf("Cleanup: the throwaway Jenkins job %s is deleted.", job)
	})

	// The client key for the tools, which lasts at most two hours.
	name := "livetest-signin-" + randomHex(t, 4)
	var made struct {
		Key string `json:"key"`
	}
	r.gw.must(ctx, t, http.MethodPost, "/api/keys", map[string]any{
		"name": name, "grants": []string{"gitea:read", "jenkins:read", "jenkins:build"}, "expires_in_seconds": 7200,
	}, &made, http.StatusCreated)
	if made.Key == "" {
		t.Fatal("The gateway made the client key but did not return it.")
	}
	r.mcpKey = made.Key
	t.Cleanup(func() {
		ctx, cancel := cleanupCtx()
		defer cancel()
		code, body, err := r.gw.do(ctx, http.MethodDelete, "/api/keys/"+name, nil, nil)
		if err != nil || code >= 300 && code != http.StatusNotFound {
			t.Errorf("Cleanup: the client key %s could not be revoked (%d %s %v); revoke it in the console.", name, code, gatewaySaid(body), err)
			return
		}
		t.Logf("Cleanup: the client key %s is revoked.", name)
	})
}

// --- calls to Gitea and Jenkins as their own admins ---

// giteaCall calls Gitea's API as its emergency admin (password, basic).
func (r *acctRun) giteaCall(ctx context.Context, method, path string, in, out any) (int, []byte, error) {
	var body []byte
	ctype := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body, ctype = b, "application/json"
	}
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(acctGiteaAdmin+":"+r.giteaPassword))
	return r.appCall(ctx, r.giteaBase, method, path, auth, body, ctype, out)
}

// jenkinsCall calls Jenkins as the gateway does: the admin's API token,
// which needs no crumb.
func (r *acctRun) jenkinsCall(ctx context.Context, method, path string, body []byte, ctype string) (int, []byte, error) {
	return r.appCall(ctx, r.jenkinsBase, method, path, "Basic "+r.jenkinsBasic, body, ctype, nil)
}

func (r *acctRun) appCall(ctx context.Context, base *url.URL, method, path, auth string, body []byte, ctype string, out any) (int, []byte, error) {
	if base == nil {
		return 0, nil, errors.New("the app's address is not known yet")
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base.String()+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json")
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	c := noFollow(r.hc)
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, errors.New(redactErr(err))
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return resp.StatusCode, nil, errors.New(redactErr(err))
	}
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, b, fmt.Errorf("%s %s answered %d with something other than the JSON expected", method, path, resp.StatusCode)
		}
	}
	return resp.StatusCode, b, nil
}

// --- signing in ---

// signIn signs p in to probe's app, paced so the console's limit on
// authorize calls is never reached.
func (r *acctRun) signIn(ctx context.Context, t *testing.T, p acctPerson, probe AppProbe) SignInResult {
	t.Helper()
	if wait := acctSignInGap - time.Since(r.last); wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}
	}
	r.last = time.Now()
	res := SignInToApp(ctx, r.console, p.person(), probe, WithHTTPClient(r.hc))
	t.Logf("%s, the %s: %s at %s, role %q: %s", probe.Name, p.label, res.Outcome, res.Stage, res.Role, redact(res.Reason))
	return res
}

func hops(res SignInResult) string {
	return redact(strings.Join(res.Hops, "\n  "))
}

// wantSignedIn checks Outcome, Stage and Role together.
func wantSignedIn(t *testing.T, app string, p acctPerson, res SignInResult, role string) bool {
	t.Helper()
	if res.Outcome == OutcomeSignedIn && res.Stage == StageLanding && res.Role == role {
		return true
	}
	t.Errorf("%s: the %s should be signed in as %s (outcome %s at %s); got outcome %s at %s with role %q: %s\n  %s",
		app, p.label, role, OutcomeSignedIn, StageLanding, res.Outcome, res.Stage, res.Role, redact(res.Reason), hops(res))
	return false
}

// wantConsoleRefused checks the console refused the person after they
// signed in: outcome refused at the console's authorize stage.
func wantConsoleRefused(t *testing.T, app string, p acctPerson, res SignInResult) bool {
	t.Helper()
	if res.Outcome == OutcomeRefused && res.Stage == StageConsoleAuthorize {
		return true
	}
	t.Errorf("%s: the console should refuse the %s (outcome %s at %s); got outcome %s at %s: %s\n  %s",
		app, p.label, OutcomeRefused, StageConsoleAuthorize, res.Outcome, res.Stage, redact(res.Reason), hops(res))
	return false
}

// patchRoles sets roles at path (an app or a building block), failing t
// unless the gateway takes it.
func (r *acctRun) patchRoles(ctx context.Context, t *testing.T, path string, roles map[string]string) {
	t.Helper()
	r.gw.must(ctx, t, http.MethodPatch, path, map[string]any{"roles": roles}, nil, http.StatusOK)
}

// restoreRole puts email back on their team role at path, at cleanup.
func (r *acctRun) restoreRole(t *testing.T, path, email, label string) {
	t.Cleanup(func() {
		ctx, cancel := cleanupCtx()
		defer cancel()
		code, body, err := r.gw.do(ctx, http.MethodPatch, path, map[string]any{"roles": map[string]string{email: gateway.AppRoleTeam}}, nil)
		// 404: the app is gone already.
		if err != nil || (code != http.StatusOK && code != http.StatusNotFound) {
			t.Errorf("Cleanup: the %s's own role at %s could not be taken away (%d %s %v).", label, path, code, gatewaySaid(body), err)
		}
	})
}

// --- Open WebUI ---

func (r *acctRun) checkWebUI(ctx context.Context, t *testing.T) {
	if r.webuiBase == nil {
		t.Fatal("Open WebUI's address is not known: an earlier step failed.")
	}
	ps := r.people
	probe := OpenWebUIApp(r.webuiBase)
	appPath := "/api/apps/" + r.webui.ID

	// Each role. Open WebUI has admin and user only.
	wantSignedIn(t, probe.Name, ps.Admin, r.signIn(ctx, t, ps.Admin, probe), "admin")
	wantSignedIn(t, probe.Name, ps.Developer, r.signIn(ctx, t, ps.Developer, probe), "user")
	wantSignedIn(t, probe.Name, ps.Reader, r.signIn(ctx, t, ps.Reader, probe), "user")
	wantConsoleRefused(t, probe.Name, ps.Outsider, r.signIn(ctx, t, ps.Outsider, probe))

	// The emergency admin login, with the password the bootstrap made.
	if role, err := r.webuiAdminRole(ctx); err != nil {
		t.Errorf("Open WebUI's emergency admin login does not work with sign-in on: %v", err)
	} else if role != "admin" {
		t.Errorf("Open WebUI's emergency admin login signs in as %q, want admin.", role)
	} else {
		t.Log("Open WebUI: the emergency admin login still works.")
	}

	// A role lowered with PATCH roles shows at the next sign-in, and going
	// back to the team role shows too.
	r.restoreRole(t, appPath, ps.Admin.Email, ps.Admin.label)
	r.patchRoles(ctx, t, appPath, map[string]string{ps.Admin.Email: gateway.AppRoleDeveloper})
	wantSignedIn(t, probe.Name+" (admin lowered to developer)", ps.Admin, r.signIn(ctx, t, ps.Admin, probe), "user")
	r.patchRoles(ctx, t, appPath, map[string]string{ps.Admin.Email: gateway.AppRoleTeam})
	wantSignedIn(t, probe.Name+" (admin back on their team role)", ps.Admin, r.signIn(ctx, t, ps.Admin, probe), "admin")

	// Only some people: the developer and the reader listed, then the
	// reader taken off the list.
	t.Cleanup(func() {
		ctx, cancel := cleanupCtx()
		defer cancel()
		code, body, err := r.gw.do(ctx, http.MethodPatch, appPath, map[string]any{"member_scope": "team"}, nil)
		if err != nil || (code != http.StatusOK && code != http.StatusNotFound) {
			t.Errorf("Cleanup: Open WebUI could not be opened to the whole team again (%d %s %v).", code, gatewaySaid(body), err)
		}
	})
	r.gw.must(ctx, t, http.MethodPatch, appPath, map[string]any{"member_scope": "listed", "members": []int64{ps.Developer.ID, ps.Reader.ID}}, nil, http.StatusOK)
	wantSignedIn(t, probe.Name+" (reader listed)", ps.Reader, r.signIn(ctx, t, ps.Reader, probe), "user")
	r.gw.must(ctx, t, http.MethodPatch, appPath, map[string]any{"members_remove": []int64{ps.Reader.ID}}, nil, http.StatusOK)
	var last SignInResult
	err := acctWait(ctx, "the console refusing the reader taken off Open WebUI's list", acctListWait, func() (bool, string, error) {
		last = r.signIn(ctx, t, ps.Reader, probe)
		if last.Outcome == OutcomeSignedIn {
			return false, "still signed in", nil
		}
		return true, "", nil
	})
	if err != nil {
		t.Errorf("Open WebUI: %v", err)
	} else if wantConsoleRefused(t, probe.Name+" (reader off the list)", ps.Reader, last) {
		t.Log("Open WebUI: the reader taken off the list is refused at the next sign-in.")
	}
	// The switch-off call: the gateway sets the reader's account to
	// pending inside Open WebUI (recipes/open-webui login.disable).
	err = acctWait(ctx, "the gateway's switch-off call reaching Open WebUI (the reader's account pending)", acctDropWait, func() (bool, string, error) {
		role, err := r.webuiUserRole(ctx, ps.Reader.Email)
		if err != nil {
			return false, err.Error(), nil
		}
		return role == "pending", "role " + role, nil
	})
	if err != nil {
		t.Errorf("Open WebUI: %v", err)
	} else {
		t.Log("Open WebUI: the switch-off call landed; the reader's account is pending.")
	}
	// The developer, still listed, still signs in.
	wantSignedIn(t, probe.Name+" (developer still listed)", ps.Developer, r.signIn(ctx, t, ps.Developer, probe), "user")
}

// webuiToken signs in to Open WebUI with the emergency admin login.
func (r *acctRun) webuiToken(ctx context.Context) (token, role string, err error) {
	b, _ := json.Marshal(map[string]string{"email": r.webuiLogin.Username, "password": r.webuiLogin.Password})
	var out struct {
		Token string `json:"token"`
		Role  string `json:"role"`
	}
	code, _, err := r.appCall(ctx, r.webuiBase, http.MethodPost, "/api/v1/auths/signin", "", b, "application/json", &out)
	if err != nil {
		return "", "", err
	}
	if code != http.StatusOK || out.Token == "" {
		return "", "", fmt.Errorf("POST /api/v1/auths/signin answered %d", code)
	}
	return out.Token, out.Role, nil
}

func (r *acctRun) webuiAdminRole(ctx context.Context) (string, error) {
	token, _, err := r.webuiToken(ctx)
	if err != nil {
		return "", err
	}
	var me struct {
		Role string `json:"role"`
	}
	code, _, err := r.appCall(ctx, r.webuiBase, http.MethodGet, "/api/v1/auths/", "Bearer "+token, nil, "", &me)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("GET /api/v1/auths/ answered %d", code)
	}
	return me.Role, nil
}

// webuiUserRole is the role Open WebUI keeps for email, read as its admin.
func (r *acctRun) webuiUserRole(ctx context.Context, email string) (string, error) {
	token, _, err := r.webuiToken(ctx)
	if err != nil {
		return "", err
	}
	var list struct {
		Users []struct {
			Email string `json:"email"`
			Role  string `json:"role"`
		} `json:"users"`
	}
	code, _, err := r.appCall(ctx, r.webuiBase, http.MethodGet, "/api/v1/users/?query="+url.QueryEscape(email), "Bearer "+token, nil, "", &list)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("GET /api/v1/users/ answered %d", code)
	}
	for _, u := range list.Users {
		if strings.EqualFold(u.Email, email) {
			return u.Role, nil
		}
	}
	return "", errors.New("Open WebUI has no account for the reader")
}

// --- Gitea ---

// giteaProbe is GiteaApp whose landing, once the role is read, also tries
// to write a file to the throwaway repository with a token the person
// makes in their own session, and puts Gitea's answer in *pushed.
func (r *acctRun) giteaProbe(pushed *int) AppProbe {
	p := GiteaApp(r.giteaBase, acctGiteaSource)
	read := p.Landing
	repo := r.repo
	p.Landing = func(ctx context.Context, c *http.Client, base *url.URL) (string, error) {
		role, err := read(ctx, c, base)
		if err != nil {
			return role, err
		}
		st, err := giteaTryPush(ctx, c, base, acctOrg, repo)
		if err != nil {
			return "", err
		}
		*pushed = st
		return role, nil
	}
	return p
}

// giteaTryPush makes an access token with write:repository in the signed-in
// session c, writes a new file to org/repo with it (Gitea's contents API,
// a commit on the default branch), and deletes the token whatever
// happened. It returns Gitea's status for the write: 201 when the person
// may push, 403 when they may not.
func giteaTryPush(ctx context.Context, c *http.Client, base *url.URL, org, repo string) (status int, err error) {
	apps := base.JoinPath("user", "settings", "applications")
	body, final, err := fetchPage(ctx, c, apps)
	if err != nil {
		return 0, err
	}
	csrf, ok := giteaCSRF(parsePage(body, final), apps)
	if !ok {
		return 0, errors.New("Gitea's applications page has no token form with a _csrf field")
	}
	name, err := randomName("hy-livetest-push-")
	if err != nil {
		return 0, err
	}
	created, _, postErr := postForm(ctx, c, apps, url.Values{"_csrf": {csrf}, "name": {name}, "scope": {"write:repository"}})
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), giteaCleanupTimeout)
		defer cancel()
		if derr := giteaDeleteToken(cctx, c, apps, name, created, postErr == nil); derr != nil {
			status = 0
			if err == nil {
				err = derr
			} else {
				err = fmt.Errorf("%v; also, %v", err, derr)
			}
		}
	}()
	if postErr != nil {
		return 0, fmt.Errorf("Gitea did not make the access token for the push: %v", postErr)
	}
	token, ok := giteaTokenFrom(created)
	if !ok {
		return 0, errors.New("Gitea's message with the new access token could not be read")
	}
	file, err := randomName("livetest/push-")
	if err != nil {
		return 0, err
	}
	payload, _ := json.Marshal(map[string]string{
		"content": base64.StdEncoding.EncodeToString([]byte("written by the Hatchyard live test of personal sign-in\n")),
		"message": "Live test: a push as a signed-in person",
	})
	u := base.JoinPath("api", "v1", "repos", org, repo, "contents", file+".txt")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return 0, errors.New(redactErr(err))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	resp.Body.Close()
	return resp.StatusCode, nil
}

func (r *acctRun) checkGitea(ctx context.Context, t *testing.T) {
	if r.giteaBase == nil || r.repo == "" {
		t.Fatal("Gitea's address or the throwaway repository is not known: an earlier step failed.")
	}
	ps := r.people
	plain := GiteaApp(r.giteaBase, acctGiteaSource)
	bundlePath := "/api/bundles/gitea"

	wantSignedIn(t, plain.Name, ps.Admin, r.signIn(ctx, t, ps.Admin, plain), "admin")

	var pushed int
	res := r.signIn(ctx, t, ps.Developer, r.giteaProbe(&pushed))
	if wantSignedIn(t, plain.Name, ps.Developer, res, "developer") {
		if pushed != http.StatusCreated {
			t.Errorf("Gitea: the developer's push to %s/%s answered %d, want 201.", acctOrg, r.repo, pushed)
		} else {
			t.Logf("Gitea: the developer pushed to %s/%s.", acctOrg, r.repo)
		}
	}

	pushed = 0
	res = r.signIn(ctx, t, ps.Reader, r.giteaProbe(&pushed))
	if wantSignedIn(t, plain.Name, ps.Reader, res, "reader") {
		if pushed != http.StatusForbidden {
			t.Errorf("Gitea: the reader's push to %s/%s answered %d, want 403.", acctOrg, r.repo, pushed)
		} else {
			t.Log("Gitea: the reader's push is refused.")
		}
	}

	wantConsoleRefused(t, plain.Name, ps.Outsider, r.signIn(ctx, t, ps.Outsider, plain))

	// The emergency admin login: Gitea's own password, not the console.
	var me struct {
		Login   string `json:"login"`
		IsAdmin bool   `json:"is_admin"`
	}
	code, _, err := r.giteaCall(ctx, http.MethodGet, "/api/v1/user", nil, &me)
	switch {
	case err != nil:
		t.Errorf("Gitea's emergency admin login could not be tried: %v", err)
	case code != http.StatusOK || me.Login != acctGiteaAdmin || !me.IsAdmin:
		t.Errorf("Gitea's emergency admin login does not work with sign-in on: %d, login %q, admin %v.", code, me.Login, me.IsAdmin)
	default:
		t.Log("Gitea: the emergency admin login still works.")
	}

	// A role lowered with PATCH roles: the developer as a reader.
	r.restoreRole(t, bundlePath, ps.Developer.Email, ps.Developer.label)
	r.patchRoles(ctx, t, bundlePath, map[string]string{ps.Developer.Email: gateway.AppRoleReader})
	pushed = 0
	res = r.signIn(ctx, t, ps.Developer, r.giteaProbe(&pushed))
	if wantSignedIn(t, plain.Name+" (developer lowered to reader)", ps.Developer, res, "reader") && pushed != http.StatusForbidden {
		t.Errorf("Gitea: the developer lowered to reader pushed to %s/%s (%d), want 403.", acctOrg, r.repo, pushed)
	}
	r.patchRoles(ctx, t, bundlePath, map[string]string{ps.Developer.Email: gateway.AppRoleTeam})
	wantSignedIn(t, plain.Name+" (developer back on their team role)", ps.Developer, r.signIn(ctx, t, ps.Developer, plain), "developer")
}

// --- Jenkins ---

func (r *acctRun) checkJenkins(ctx context.Context, t *testing.T) {
	if r.jenkinsBase == nil || r.job == "" {
		t.Fatal("Jenkins's address or the throwaway job is not known: an earlier step failed.")
	}
	ps := r.people
	probe := JenkinsApp(r.jenkinsBase, r.job)
	bundlePath := "/api/bundles/jenkins"

	// JenkinsLanding tells developer (Job/Build) from reader (no Job/Build)
	// by the job's build address, which starts no build on a
	// parameterized job.
	wantSignedIn(t, probe.Name, ps.Admin, r.signIn(ctx, t, ps.Admin, probe), "admin")
	wantSignedIn(t, probe.Name, ps.Developer, r.signIn(ctx, t, ps.Developer, probe), "developer")
	wantSignedIn(t, probe.Name, ps.Reader, r.signIn(ctx, t, ps.Reader, probe), "reader")
	wantConsoleRefused(t, probe.Name, ps.Outsider, r.signIn(ctx, t, ps.Outsider, probe))

	if err := r.jenkinsEscapeHatch(ctx); err != nil {
		t.Errorf("Jenkins's emergency admin login does not work with sign-in on: %v", err)
	} else {
		t.Log("Jenkins: the emergency admin login still works.")
	}

	r.restoreRole(t, bundlePath, ps.Developer.Email, ps.Developer.label)
	r.patchRoles(ctx, t, bundlePath, map[string]string{ps.Developer.Email: gateway.AppRoleReader})
	wantSignedIn(t, probe.Name+" (developer lowered to reader)", ps.Developer, r.signIn(ctx, t, ps.Developer, probe), "reader")
	r.patchRoles(ctx, t, bundlePath, map[string]string{ps.Developer.Email: gateway.AppRoleTeam})
	wantSignedIn(t, probe.Name+" (developer back on their team role)", ps.Developer, r.signIn(ctx, t, ps.Developer, probe), "developer")
}

// jenkinsEscapeHatch signs in with the admin's password through the
// oic-auth plugin's escape hatch (POST /securityRealm/escapeHatch, the
// form on its login page; bundles/jenkins/image/casc-signin), then checks
// whoAmI names the admin and /manage answers.
func (r *acctRun) jenkinsEscapeHatch(ctx context.Context) error {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	c := *r.hc
	c.Jar = jar
	base := r.jenkinsBase
	hdr := http.Header{}
	var crumb struct {
		Field string `json:"crumbRequestField"`
		Crumb string `json:"crumb"`
	}
	// Jenkins ties a crumb to the session it came with, so the same jar.
	if st, _, b, err := ask(ctx, &c, http.MethodGet, base.JoinPath("crumbIssuer", "api", "json"), nil, nil); err == nil && st == http.StatusOK {
		if json.Unmarshal(b, &crumb) == nil && crumb.Field != "" {
			hdr.Set(crumb.Field, crumb.Crumb)
		}
	}
	form := url.Values{"j_username": {acctJenkinsAdmin}, "j_password": {r.jenkinsPass}, "from": {"/"}}
	st, _, _, err := ask(ctx, &c, http.MethodPost, base.JoinPath("securityRealm", "escapeHatch"), hdr, form)
	if err != nil {
		return err
	}
	if st >= 400 {
		return fmt.Errorf("the escape hatch answered %d", st)
	}
	var who struct {
		Name          string `json:"name"`
		Authenticated bool   `json:"authenticated"`
		Anonymous     bool   `json:"anonymous"`
	}
	if err := getJSON(ctx, &c, base.JoinPath("whoAmI", "api", "json"), nil, &who); err != nil {
		return err
	}
	if who.Anonymous || !who.Authenticated || who.Name != acctJenkinsAdmin {
		return fmt.Errorf("after the escape hatch Jenkins sees %q (authenticated %v), want %s", who.Name, who.Authenticated, acctJenkinsAdmin)
	}
	st, _, _, err = ask(ctx, noFollow(&c), http.MethodGet, base.JoinPath("manage"), nil, nil)
	if err != nil {
		return err
	}
	if st != http.StatusOK {
		return fmt.Errorf("the admin signed in through the escape hatch gets %d at /manage, want 200", st)
	}
	return nil
}

// --- the server's own tools ---

// acctTools calls the gateway's MCP endpoint with the test's client key.
type acctTools struct {
	endpoint string
	hc       *http.Client
}

// call makes one tools/call and returns the answer as a map (toolAnswer).
func (a *acctTools) call(ctx context.Context, tool string, args map[string]any) (map[string]any, error) {
	mc := mcp.NewClient(&mcp.Implementation{Name: "hatchyard-live-test", Version: "0"}, nil)
	s, err := mc.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: a.endpoint, HTTPClient: a.hc}, nil)
	if err != nil {
		return nil, fmt.Errorf("could not connect to the gateway over MCP: %s", redact(err.Error()))
	}
	defer s.Close()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return nil, fmt.Errorf("the %s call failed: %s", tool, redact(err.Error()))
	}
	var text []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text = append(text, tc.Text)
		}
	}
	all := strings.Join(text, "\n")
	if res.IsError {
		return nil, fmt.Errorf("%s answered with an error: %s", tool, redact(clip(all)))
	}
	return toolAnswer(all), nil
}

func (r *acctRun) checkTools(ctx context.Context, t *testing.T) {
	if r.mcpKey == "" || r.repo == "" || r.job == "" {
		t.Fatal("The client key, repository or job is not known: an earlier step failed.")
	}
	hc := *r.hc
	hc.Transport = bearer{key: r.mcpKey, next: r.hc.Transport}
	hc.Timeout = 6 * time.Minute
	tools := &acctTools{endpoint: r.gw.base + "/mcp", hc: &hc}

	// Reads.
	got, err := tools.call(ctx, "gitea.repo_get", map[string]any{"owner": acctOrg, "repo": r.repo})
	if err != nil {
		t.Errorf("Gitea's tools with sign-in on: %v", err)
	} else if fn, _ := got["full_name"].(string); fn != acctOrg+"/"+r.repo {
		t.Errorf("gitea.repo_get answered for %q, want %s/%s.", fn, acctOrg, r.repo)
	} else {
		t.Log("Server tools: gitea.repo_get works with sign-in on.")
	}
	got, err = tools.call(ctx, "jenkins.jobs_list", map[string]any{})
	if err != nil {
		t.Errorf("Jenkins's tools with sign-in on: %v", err)
	} else {
		var names []string
		list, _ := got["jobs"].([]any)
		for _, j := range list {
			m, _ := j.(map[string]any)
			if n, _ := m["name"].(string); n != "" {
				names = append(names, n)
			}
		}
		if !slices.Contains(names, r.job) {
			t.Errorf("jenkins.jobs_list does not list the throwaway job %s: %v", r.job, names)
		} else {
			t.Log("Server tools: jenkins.jobs_list works with sign-in on.")
		}
	}

	// A build of the throwaway repository's main.
	var branch struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	code, body, err := r.giteaCall(ctx, http.MethodGet, "/api/v1/repos/"+acctOrg+"/"+r.repo+"/branches/main", nil, &branch)
	if err != nil || code != http.StatusOK || len(branch.Commit.ID) != 40 {
		t.Fatalf("The throwaway repository's main could not be read for the build (%d %s %v).", code, gatewaySaid(body), err)
	}
	got, err = tools.call(ctx, "jenkins.build_start", map[string]any{"REPO_FULL_NAME": acctOrg + "/" + r.repo, "SHA": branch.Commit.ID, "REF": "refs/heads/main"})
	if err != nil {
		t.Fatalf("Jenkins's build tool with sign-in on: %v", err)
	}
	id, _ := got["queue_id"].(float64)
	if id <= 0 {
		t.Fatalf("jenkins.build_start did not return a queue_id: %v", got)
	}
	err = acctWait(ctx, "the build started with jenkins.build_start finishing", acctBuildWait, func() (bool, string, error) {
		out, err := tools.call(ctx, "jenkins.build_wait", map[string]any{"queue_id": int(id), "timeout_seconds": 120})
		if err != nil {
			return false, "", err
		}
		if out["state"] != "finished" {
			return false, fmt.Sprintf("%v (%v)", out["state"], out["waiting_for"]), nil
		}
		// The tool works whatever the build's own result: a one-line
		// image may stop at the scan or the hand-over, which is not what
		// this test checks.
		t.Logf("Server tools: the build of %s/%s ran with sign-in on and finished %v.", acctOrg, r.repo, out["result"])
		return true, "", nil
	})
	if err != nil {
		t.Errorf("Jenkins's build tool with sign-in on: %v", err)
	}
}
