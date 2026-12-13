package bundles

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// signinOn is what the gateway answers while a block's sign-in is on. The
// client secret is never in it.
var signinOn = model.BundleSigninSettings{On: true, Issuer: "https://console.example.test", ClientID: "b7-gitea",
	Secret: "hatchyard-signin", Revision: "0123456789abcdef"}

// renderBlockValues renders a catalog bundle's values.yaml with sign-in s.
func renderBlockValues(t *testing.T, name string, s model.BundleSigninSettings) (string, map[string]any) {
	t.Helper()
	raw, err := os.ReadFile("../../bundles/" + name + "/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	stub := func(n string) (string, error) { return "stub-" + n, nil }
	d := Data{Domain: "example.test", Host: name + ".example.test", Secrets: stub,
		Shared: func(b, n string) (string, error) { return "stub-" + n, nil },
		Policy: func(string) (string, error) { return "critical", nil },
		Signin: func() (model.BundleSigninSettings, error) { return s, nil }}
	out, err := Render(name+"/values.yaml", raw, d)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := yaml.Unmarshal(out, &v); err != nil {
		t.Fatal(err)
	}
	return string(out), v
}

func dig(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

// Off, Gitea renders as before personal sign-in: no source, no
// auto-registration, no Secret. On, one OpenID Connect source that reads
// its client from the Secret by name; the client id and secret are never
// in the values.
func TestGiteaValuesSignin(t *testing.T) {
	_, v := renderBlockValues(t, "gitea", model.BundleSigninSettings{})
	off := marshal(t, v) // the values, without the comments
	for _, s := range []string{"oauth", "hatchyard-signin", "hatchyard.dev/signin", "ENABLE_AUTO_REGISTRATION"} {
		if strings.Contains(off, s) {
			t.Errorf("off renders %q", s)
		}
	}
	if dig(v, "gitea", "config", "service", "DISABLE_REGISTRATION") != true {
		t.Error("off: registration is not off")
	}

	on, v := renderBlockValues(t, "gitea", signinOn)
	if strings.Contains(on, signinOn.ClientID) {
		t.Error("the client id is in the values; it belongs in the Secret")
	}
	list, _ := dig(v, "gitea", "oauth").([]any)
	if len(list) != 1 {
		t.Fatalf("oauth: %v", dig(v, "gitea", "oauth"))
	}
	src := list[0].(map[string]any)
	want := map[string]any{
		"name": "hatchyard", "provider": "openidConnect", "existingSecret": "hatchyard-signin",
		"autoDiscoverUrl": "https://console.example.test/.well-known/openid-configuration",
		"scopes":          "openid,email,profile,hatchyard:app", "groupClaimName": "groups", "adminGroup": "admin",
		"groupTeamMap":        `{"developer":{"yard":["developers"]},"reader":{"yard":["readers"]}}`,
		"groupTeamMapRemoval": "--group-team-map-removal=true",
	}
	for k, w := range want {
		if src[k] != w {
			t.Errorf("oauth %s = %v, want %v", k, src[k], w)
		}
	}
	if len(src) != len(want) {
		t.Errorf("oauth has other keys: %v", src)
	}
	oc := dig(v, "gitea", "config", "oauth2_client")
	if dig(oc, "ENABLE_AUTO_REGISTRATION") != true || dig(oc, "ACCOUNT_LINKING") != "disabled" || dig(oc, "USERNAME") != "email" {
		t.Errorf("oauth2_client: %v", oc)
	}
	// Local sign-up stays off: auto-registration does not need it.
	if dig(v, "gitea", "config", "service", "DISABLE_REGISTRATION") != true {
		t.Error("on: local sign-up was turned on")
	}
	if dig(v, "gitea", "podAnnotations", "hatchyard.dev/signin") != signinOn.Revision {
		t.Errorf("podAnnotations: %v", dig(v, "gitea", "podAnnotations"))
	}
}

// The gitea chart 10.6.0 (templates/_helpers.tpl, gitea.oauth_settings)
// turns each oauth key but existingSecret into --<kebabcase key> "<value>",
// keys in sorted order, and adds --key and --secret from the Secret. Gitea
// 1.22.6's add-oauth (cmd/admin_auth_oauth.go) parses them with
// urfave/cli: group-team-map-removal is a bool flag, which takes no value,
// so a plain "true" would end the flags there. This builds that command
// line and parses it like Gitea does, with Go's flag package (which stops
// at the first argument that is not a flag, as urfave/cli v2 does).
func TestGiteaOAuthCommandLine(t *testing.T) {
	_, v := renderBlockValues(t, "gitea", signinOn)
	src := dig(v, "gitea", "oauth").([]any)[0].(map[string]any)
	src["key"], src["secret"] = "${GITEA_OAUTH_KEY_0}", "${GITEA_OAUTH_SECRET_0}"
	var keys []string
	for k := range src {
		if k != "existingSecret" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var args []string
	for _, k := range keys {
		args = append(args, "--"+kebab(k), fmt.Sprint(src[k]))
	}

	fs := flag.NewFlagSet("add-oauth", flag.ContinueOnError)
	strs := map[string]*string{}
	for _, n := range []string{"name", "provider", "key", "secret", "auto-discover-url", "scopes", "group-claim-name", "admin-group", "group-team-map"} {
		strs[n] = fs.String(n, "", "")
	}
	removal := fs.Bool("group-team-map-removal", false, "")
	if err := fs.Parse(args); err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	if fs.NArg() != 0 {
		t.Fatalf("flags end early, left %q", fs.Args())
	}
	if !*removal {
		t.Error("group-team-map-removal is off")
	}
	for n, w := range map[string]string{"name": "hatchyard", "provider": "openidConnect", "key": "${GITEA_OAUTH_KEY_0}",
		"secret": "${GITEA_OAUTH_SECRET_0}", "group-claim-name": "groups", "admin-group": "admin"} {
		if *strs[n] != w {
			t.Errorf("--%s = %q, want %q", n, *strs[n], w)
		}
	}
	// What a plain "true" would have done.
	fs2 := flag.NewFlagSet("x", flag.ContinueOnError)
	fs2.Bool("group-team-map-removal", false, "")
	fs2.String("key", "", "")
	if err := fs2.Parse([]string{"--group-team-map-removal", "true", "--key", "k"}); err != nil || fs2.NArg() == 0 {
		t.Fatal("the check does not catch the bool flag ending the list")
	}
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// kebab is sprig's kebabcase for the chart's camelCase keys.
func kebab(s string) string {
	var b strings.Builder
	for i, r := range s {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('-')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Off, Jenkins reads the image's casc/ as before and has no sign-in
// settings. On, it reads casc-signin/ and its client from the Secret by
// name; the client id and secret are never in the values.
func TestJenkinsValuesSignin(t *testing.T) {
	_, v := renderBlockValues(t, "jenkins", model.BundleSigninSettings{})
	off := marshal(t, v)
	if got := dig(v, "controller", "JCasC", "configUrls"); fmt.Sprint(got) != "[/usr/share/jenkins/ref/casc]" {
		t.Errorf("off configUrls: %v", got)
	}
	for _, s := range []string{"HATCHYARD_SIGNIN", "hatchyard-signin", "casc-signin", "podAnnotations"} {
		if strings.Contains(off, s) {
			t.Errorf("off renders %q", s)
		}
	}

	on, v := renderBlockValues(t, "jenkins", signinOn)
	if strings.Contains(on, signinOn.ClientID) {
		t.Error("the client id is in the values; it belongs in the Secret")
	}
	if got := dig(v, "controller", "JCasC", "configUrls"); fmt.Sprint(got) != "[/usr/share/jenkins/ref/casc-signin]" {
		t.Errorf("on configUrls: %v", got)
	}
	env := map[string]any{}
	for _, e := range dig(v, "controller", "containerEnv").([]any) {
		m := e.(map[string]any)
		env[m["name"].(string)] = m
	}
	if dig(env["HATCHYARD_SIGNIN_ISSUER"], "value") != signinOn.Issuer {
		t.Errorf("issuer: %v", env["HATCHYARD_SIGNIN_ISSUER"])
	}
	for n, key := range map[string]string{"HATCHYARD_SIGNIN_CLIENT_ID": "key", "HATCHYARD_SIGNIN_CLIENT_SECRET": "secret"} {
		ref := dig(env[n], "valueFrom", "secretKeyRef")
		if dig(ref, "name") != "hatchyard-signin" || dig(ref, "key") != key {
			t.Errorf("%s: %v", n, env[n])
		}
	}
	if dig(v, "controller", "podAnnotations", "hatchyard.dev/signin") != signinOn.Revision {
		t.Errorf("podAnnotations: %v", dig(v, "controller", "podAnnotations"))
	}
}

// realmCut is the Dockerfile's sed: the lines from the begin marker to
// the end marker, both included, go.
var realmCut = regexp.MustCompile(`(?ms)^[^\n]*# hatchyard:local-realm:begin.*?# hatchyard:local-realm:end[^\n]*\n`)

// The image's two configurations: casc/ (off) has the one local sign-in
// and nothing of the OpenID Connect plugin; casc-signin/ (on) is casc/
// without the local sign-in, plus the oic realm and the role matrix.
func TestJenkinsCascSignin(t *testing.T) {
	base, err := os.ReadFile("../../bundles/jenkins/image/casc/jenkins.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var off map[string]any
	if err := yaml.Unmarshal(base, &off); err != nil {
		t.Fatal(err)
	}
	if dig(off, "jenkins", "securityRealm", "local") == nil || dig(off, "jenkins", "authorizationStrategy", "loggedInUsersCanDoAnything") == nil {
		t.Fatalf("off: %v", dig(off, "jenkins"))
	}
	if n := strings.Count(string(base), "# hatchyard:local-realm:"); n != 2 {
		t.Fatalf("markers: %d, want 2 (the Dockerfile checks the same)", n)
	}
	cut := realmCut.ReplaceAllString(string(base), "")
	if strings.Contains(cut, "local:") || strings.Contains(cut, "securityRealm") || strings.Contains(cut, "authorizationStrategy") {
		t.Fatalf("the cut leaves the local sign-in:\n%s", cut)
	}
	var rest map[string]any
	if err := yaml.Unmarshal([]byte(cut), &rest); err != nil {
		t.Fatal(err)
	}
	if dig(rest, "jenkins", "clouds") == nil || dig(rest, "jobs") == nil {
		t.Fatal("the cut took more than the local sign-in")
	}

	raw, err := os.ReadFile("../../bundles/jenkins/image/casc-signin/signin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var on map[string]any
	if err := yaml.Unmarshal(raw, &on); err != nil {
		t.Fatal(err)
	}
	// Configuration as Code merges the two files: nothing may be in both.
	for k := range dig(on, "jenkins").(map[string]any) {
		if dig(rest, "jenkins", k) != nil {
			t.Errorf("jenkins.%s is in both files", k)
		}
	}
	oic := dig(on, "jenkins", "securityRealm", "oic")
	for k, w := range map[string]any{
		"clientId": "${HATCHYARD_SIGNIN_CLIENT_ID}", "clientSecret": "${HATCHYARD_SIGNIN_CLIENT_SECRET}",
		"userNameField": "email", "groupsFieldName": "groups", "logoutFromOpenidProvider": true,
	} {
		if dig(oic, k) != w {
			t.Errorf("oic.%s = %v, want %v", k, dig(oic, k), w)
		}
	}
	if got := dig(oic, "serverConfiguration", "wellKnown", "wellKnownOpenIDConfigurationUrl"); got != "${HATCHYARD_SIGNIN_ISSUER}/.well-known/openid-configuration" {
		t.Errorf("well-known: %v", got)
	}
	props := fmt.Sprint(dig(oic, "properties"))
	if !strings.Contains(props, "pkce") || !strings.Contains(props, "escapeHatch") {
		t.Errorf("properties: %s", props)
	}
	if dig(oic, "properties").([]any)[1].(map[string]any)["escapeHatch"].(map[string]any)["username"] != "${JENKINS_ADMIN_USER:-admin}" {
		t.Error("the escape hatch is not the admin login")
	}
	perms := map[string][]string{}
	for _, e := range dig(on, "jenkins", "authorizationStrategy", "globalMatrix", "entries").([]any) {
		for kind, x := range e.(map[string]any) {
			var ps []string
			for _, p := range dig(x, "permissions").([]any) {
				ps = append(ps, p.(string))
			}
			perms[kind+":"+dig(x, "name").(string)] = ps
		}
	}
	want := map[string][]string{
		"user:${JENKINS_ADMIN_USER:-admin}": {"Overall/Administer"},
		"group:admin":                       {"Overall/Administer"},
		"group:developer":                   {"Overall/Read", "Job/Build", "Job/Cancel", "Job/Read", "Job/Workspace"},
		"group:reader":                      {"Overall/Read", "Job/Read"},
	}
	if fmt.Sprint(perms) != fmt.Sprint(want) {
		t.Errorf("matrix:\n got %v\nwant %v", perms, want)
	}

	plugins, err := os.ReadFile("../../bundles/jenkins/image/plugins.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"oic-auth:4.737.vb_3d1a_0e7cf0b_", "matrix-auth:3.3"} {
		if !strings.Contains(string(plugins), "\n"+p+"\n") {
			t.Errorf("plugins.txt does not pin %s", p)
		}
	}
	docker, err := os.ReadFile("../../bundles/jenkins/image/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(docker), `sed '/# hatchyard:local-realm:begin/,/# hatchyard:local-realm:end/d'`) {
		t.Error("the Dockerfile does not make casc-signin the way this test does")
	}
	// One begin and one end, each counted on its own: two begins and no
	// end would cut the rest of the file.
	for _, m := range []string{"begin", "end"} {
		check := `test "$(grep -c '# hatchyard:local-realm:` + m + `' /usr/share/jenkins/ref/casc/jenkins.yaml)" = 1`
		if !strings.Contains(string(docker), check) {
			t.Errorf("the Dockerfile does not check the %s marker on its own", m)
		}
		if n := strings.Count(string(base), "# hatchyard:local-realm:"+m); n != 1 {
			t.Errorf("%s markers: %d", m, n)
		}
	}
}

// Both blocks make the empty sign-in Secret and let only the gateway's
// service account read and change that one Secret.
func TestSigninManifests(t *testing.T) {
	for _, name := range []string{"gitea", "jenkins"} {
		raw, err := os.ReadFile("../../bundles/" + name + "/signin.yaml")
		if err != nil {
			t.Fatal(err)
		}
		dec := yaml.NewDecoder(strings.NewReader(string(raw)))
		kinds := map[string]map[string]any{}
		for {
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				break
			}
			kinds[doc["kind"].(string)] = doc
		}
		s := kinds["Secret"]
		if dig(s, "metadata", "name") != "hatchyard-signin" || s["data"] != nil || s["stringData"] != nil {
			t.Errorf("%s Secret: %v", name, s)
		}
		rules := kinds["Role"]["rules"].([]any)
		if len(rules) != 1 || fmt.Sprint(rules[0]) != "map[apiGroups:[] resourceNames:[hatchyard-signin] resources:[secrets] verbs:[get patch]]" {
			t.Errorf("%s Role: %v", name, rules)
		}
		subj := kinds["RoleBinding"]["subjects"].([]any)
		if len(subj) != 1 || fmt.Sprint(subj[0]) != "map[kind:ServiceAccount name:hatchyard-gateway namespace:hatchyard]" {
			t.Errorf("%s RoleBinding: %v", name, subj)
		}
	}
}

// A login block's paths are plain paths, and it needs a host.
func TestParseLogin(t *testing.T) {
	ok := replace(t, "hosts:\n", "login:\n  redirect_paths: [/user/oauth2/hatchyard/callback]\n  start_path: /user/oauth2/hatchyard\nhosts:\n")
	m, err := Parse("gitea/hatchyard.yaml", []byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if m.Login == nil || m.Login.StartPath != "/user/oauth2/hatchyard" {
		t.Fatalf("login: %+v", m.Login)
	}
	for _, bad := range []string{
		"login:\n  redirect_paths: [/a/../b]\nhosts:\n",
		"login:\n  redirect_paths: [/cb, /cb]\nhosts:\n",
		"login:\n  redirect_paths: [/cb]\n  start_path: /go?x=1\nhosts:\n",
	} {
		vs := parseViolations(t, "gitea/hatchyard.yaml", replace(t, "hosts:\n", bad))
		if len(vs) != 1 || vs[0].Rule != RuleLogin {
			t.Errorf("%q: %v", bad, vs)
		}
	}
	vs := parseViolations(t, "gitea/hatchyard.yaml", replace(t, "hosts:\n", "login: {}\nhosts:\n"))
	if len(vs) == 0 {
		t.Error("a login block without redirect paths passed")
	}
}

type signinGW struct {
	Gateway
	s   model.BundleSigninSettings
	err error
	n   int
}

func (g *signinGW) BundleSigninSettings(context.Context, string) (model.BundleSigninSettings, error) {
	g.n++
	return g.s, g.err
}

// The installer asks the gateway once per run; an old gateway (not
// found) means off, any other error fails the run, and a bundle without a
// login block may not ask.
func TestInstallerSignin(t *testing.T) {
	m := &Manifest{Name: "gitea", Login: &LoginSpec{RedirectPaths: []string{"/cb"}}}
	gw := &signinGW{s: signinOn}
	in := &Installer{GW: gw}
	f := in.signinFor(context.Background(), m)
	for range 3 {
		if s, err := f(); err != nil || s != signinOn {
			t.Fatalf("%v %v", s, err)
		}
	}
	if gw.n != 1 {
		t.Fatalf("asked %d times", gw.n)
	}
	gw = &signinGW{err: client.ErrNotFound}
	if s, err := (&Installer{GW: gw}).signinFor(context.Background(), m)(); err != nil || s.On {
		t.Fatalf("old gateway: %v %v", s, err)
	}
	// An issuer that is not a plain https address never reaches a template.
	for _, bad := range []string{"http://console.example.test", `https://console.example.test/"$(id)"`, "https://console.example.test/a b"} {
		s := signinOn
		s.Issuer = bad
		if got, err := (&Installer{GW: &signinGW{s: s}}).signinFor(context.Background(), m)(); err == nil || got.On {
			t.Fatalf("%q: %v %v", bad, got, err)
		}
	}
	gw = &signinGW{err: errors.New("the gateway answered 503")}
	if _, err := (&Installer{GW: gw}).signinFor(context.Background(), m)(); err == nil {
		t.Fatal("an error became off")
	}
	if _, err := (&Installer{GW: gw}).signinFor(context.Background(), &Manifest{Name: "argocd"})(); err == nil {
		t.Fatal("a bundle without login read sign-in")
	}
}

// Off, Gitea's first init container deletes a leftover sign-in source
// named hatchyard, with fixed text only; on, it does not.
func TestGiteaSigninSourceRemovedWhenOff(t *testing.T) {
	_, off := renderBlockValues(t, "gitea", model.BundleSigninSettings{})
	script, _ := off["initPreScript"].(string)
	for _, want := range []string{
		`[ -f "${GITEA_APP_INI}" ] || return 0`,
		"gitea admin auth list --vertical-bars",
		`$2 == "hatchyard" && $3 == "OAuth2" { print $1; exit }`,
		`'' | *[!0-9]*) return 0 ;;`,
		`gitea admin auth delete --id "$id"`,
		"hatchyard_signin_off || true",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the script has no %q:\n%s", want, script)
		}
	}
	// Fixed text: rendering it with other settings changes nothing.
	raw, _ := os.ReadFile("../../bundles/gitea/values.yaml")
	i := strings.Index(string(raw), "initPreScript: |")
	j := strings.Index(string(raw)[i:], "{{- end }}")
	if i < 0 || j < 0 || strings.Contains(string(raw)[i:i+j], "{{") {
		t.Fatal("the script is not fixed text")
	}
	if _, on := renderBlockValues(t, "gitea", signinOn); on["initPreScript"] != nil {
		t.Fatal("the source is deleted while sign-in is on")
	}
}

// jenkinsSigninImage is the first image of the Jenkins building block
// that carries casc-signin/ and the sign-in plugins: Jenkins 2.580.3,
// build 5. A newer Jenkins version starts its builds at 1 again, and all
// of them carry it.
const jenkinsSigninImage = "2.580.3-5"

// The image values.yaml pins must carry personal sign-in once the bundle
// has a login block: turning it on with an older image fails to start.
// Until the image is built and pinned this test fails, on purpose.
func TestJenkinsImageCarriesSignin(t *testing.T) {
	m, err := os.ReadFile("../../bundles/jenkins/hatchyard.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(m), "\nlogin:\n") {
		t.Skip("the jenkins building block has no login block")
	}
	values, err := os.ReadFile("../../bundles/jenkins/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tag := regexp.MustCompile(`(?m)^    tag: "([0-9.]+)-([0-9]+)[@"]`).FindSubmatch(values)
	first := regexp.MustCompile(`^([0-9.]+)-([0-9]+)$`).FindStringSubmatch(jenkinsSigninImage)
	if tag == nil {
		t.Fatal("values.yaml has no tag <version>-<n>")
	}
	if c := compareVersions(string(tag[1]), first[1]); c > 0 {
		return
	} else if c == 0 && atoi(string(tag[2])) >= atoi(first[2]) {
		return
	}
	t.Fatalf("values.yaml pins hatchyard-jenkins %s-%s, older than %s, the first image with personal sign-in; build and pin the image (docs/releasing.md, \"The Jenkins image\")",
		tag[1], tag[2], jenkinsSigninImage)
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		n = n*10 + int(r-'0')
	}
	return n
}

// compareVersions compares dotted numbers.
func compareVersions(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(as), len(bs)); i++ {
		var x, y int
		if i < len(as) {
			x = atoi(as[i])
		}
		if i < len(bs) {
			y = atoi(bs[i])
		}
		if x != y {
			return x - y
		}
	}
	return 0
}
