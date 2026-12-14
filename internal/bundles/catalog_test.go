package bundles_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
)

func manifest(name, requires string) *fstest.MapFile {
	s := "name: " + name + "\nversion: 1.0.0\nrevision: 1\nsummary: The " + name + " tool.\n"
	if requires != "" {
		s += "requires:\n  - " + requires + "\n"
	}
	s += "install: {}\nhealth:\n  http: https://{{ .Host }}/\n"
	return &fstest.MapFile{Data: []byte(s)}
}

func TestCatalogRequiresCycle(t *testing.T) {
	fsys := fstest.MapFS{
		"a/hatchyard.yaml": manifest("a", "b"),
		"b/hatchyard.yaml": manifest("b", "a"),
	}
	_, err := bundles.NewCatalog(fsys)
	vs, ok := err.(bundles.Violations)
	if !ok {
		t.Fatalf("want Violations, got %T: %v", err, err)
	}
	if len(vs) != 1 || vs[0].Rule != "requires-cycle" {
		t.Fatalf("want one requires-cycle, got %v", vs)
	}
	if !strings.Contains(vs[0].Msg, "a requires b, which requires a") {
		t.Errorf("message = %q", vs[0].Msg)
	}
	if vs[0].Line != 6 {
		t.Errorf("line = %d, want 6", vs[0].Line)
	}
}

func TestCatalogRequiresUnknown(t *testing.T) {
	fsys := fstest.MapFS{"a/hatchyard.yaml": manifest("a", "ghost")}
	_, err := bundles.NewCatalog(fsys)
	vs, ok := err.(bundles.Violations)
	if !ok || len(vs) != 1 || vs[0].Rule != "requires-unknown" {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(vs[0].Msg, "ghost") || vs[0].File != "a/hatchyard.yaml" {
		t.Errorf("violation = %+v", vs[0])
	}
}

func TestCatalogGetAndNames(t *testing.T) {
	fsys := fstest.MapFS{
		"b/hatchyard.yaml": manifest("b", ""),
		"a/hatchyard.yaml": manifest("a", "b"),
		"a/values.yaml":    {Data: []byte("x: 1\n")},
	}
	c, err := bundles.NewCatalog(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Names(), ","); got != "a,b" {
		t.Errorf("Names = %s", got)
	}
	m, sub, err := c.Get("a")
	if err != nil || m.Name != "a" {
		t.Fatalf("Get: %v %v", m, err)
	}
	if _, err := sub.Open("values.yaml"); err != nil {
		t.Errorf("sub fs not rooted at the bundle: %v", err)
	}
	_, _, err = c.Get("nope")
	if err == nil || err.Error() != `There is no bundle called "nope". Available: a, b` {
		t.Errorf("err = %v", err)
	}
}

func TestEmbeddedBundlesValidate(t *testing.T) {
	if _, err := bundles.NewCatalog(bundlesfs.FS); err != nil {
		t.Fatal(err)
	}
}

func TestIndexUpToDate(t *testing.T) {
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("..", "..", "bundles", "index.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(c.Index()) != string(want) {
		t.Fatal("bundles/index.yaml is out of date; run: go run ./internal/bundles/genindex")
	}
}

func onlyViolation(t *testing.T, err error, rule string) bundles.Violation {
	t.Helper()
	vs, ok := err.(bundles.Violations)
	if !ok || len(vs) != 1 || vs[0].Rule != rule {
		t.Fatalf("want one %s violation, got %v", rule, err)
	}
	return vs[0]
}

func TestCatalogManifestMissing(t *testing.T) {
	fsys := fstest.MapFS{
		"a/hatchyard.yaml": manifest("a", ""),
		"b/hatchyard.yml":  manifest("b", ""),
		"README.md":        {Data: []byte("hi")},
	}
	_, err := bundles.NewCatalog(fsys)
	v := onlyViolation(t, err, bundles.RuleManifestMissing)
	want := bundles.Violation{
		File: "b/hatchyard.yaml", Line: 0, Rule: "manifest-missing",
		Msg: "b has no hatchyard.yaml, so it is not a bundle; add one or remove the folder",
	}
	if v != want {
		t.Errorf("got %+v", v)
	}
}

func TestCatalogSelfRequire(t *testing.T) {
	_, err := bundles.NewCatalog(fstest.MapFS{"a/hatchyard.yaml": manifest("a", "a")})
	v := onlyViolation(t, err, "requires-cycle")
	if v.Msg != "a requires a" {
		t.Errorf("msg = %q", v.Msg)
	}
}

func TestCatalogThreeCycle(t *testing.T) {
	_, err := bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": manifest("a", "b"),
		"b/hatchyard.yaml": manifest("b", "c"),
		"c/hatchyard.yaml": manifest("c", "a"),
	})
	v := onlyViolation(t, err, "requires-cycle")
	if v.Msg != "a requires b, which requires c, which requires a" {
		t.Errorf("msg = %q", v.Msg)
	}
}

func TestCatalogNameMustMatchFolder(t *testing.T) {
	fsys := fstest.MapFS{
		"foo/hatchyard.yaml": manifest("bar", ""),
		"ok/hatchyard.yaml":  manifest("ok", ""),
	}
	c, err := bundles.NewCatalog(fsys)
	if err == nil {
		t.Fatalf("want an error, got catalog %v", c.Names())
	}
	vs, _ := err.(bundles.Violations)
	found := false
	for _, v := range vs {
		if v.Rule == "name-matches-folder" && v.File == "foo/hatchyard.yaml" {
			found = true
		}
	}
	if !found {
		t.Errorf("no name-matches-folder violation in %v", err)
	}
	// With only the good bundle the catalog builds, and bar is not in it.
	c, err = bundles.NewCatalog(fstest.MapFS{"ok/hatchyard.yaml": manifest("ok", "")})
	if err != nil || strings.Join(c.Names(), ",") != "ok" {
		t.Fatalf("got %v %v", c, err)
	}
}

func file(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }

// provider is a bundle "b" with secrets ci-token and admin, sharing what is
// listed in shares.
func provider(shares string) *fstest.MapFile {
	s := "name: b\nversion: 1.0.0\nrevision: 1\nsummary: The b tool.\ninstall: {}\n" +
		"secrets:\n  - name: ci-token\n    length: 32\n  - name: admin\n    length: 32\n"
	if shares != "" {
		s += "shares: [" + shares + "]\n"
	}
	s += "health:\n  http: https://{{ .Host }}/\n"
	return file(s)
}

// The value sits in a Secret, as secret-outside-secret wants.
const consumerValues = "kind: Secret\ntoken: {{ .Shared \"b\" \"ci-token\" | quote }}\n"

// named is manifest() with install.manifests listing files.
func named(name, requires string, files ...string) *fstest.MapFile {
	f := manifest(name, requires)
	f.Data = []byte(strings.Replace(string(f.Data), "install: {}\n", "install:\n  manifests: ["+strings.Join(files, ", ")+"]\n", 1))
	return f
}

func TestCatalogSharedNotRequired(t *testing.T) {
	_, err := bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": named("a", "", "values.yaml"),
		"a/values.yaml":    file(consumerValues),
		"b/hatchyard.yaml": provider("ci-token"),
	})
	v := onlyViolation(t, err, bundles.RuleSharedNotRequired)
	want := bundles.Violation{
		File: "a/values.yaml", Line: 2, Rule: "shared-not-required",
		Msg: "a reads b's ci-token, but b is not in its requires list",
	}
	if v != want {
		t.Errorf("got %+v, want %+v", v, want)
	}
}

func TestCatalogSharedNotOffered(t *testing.T) {
	_, err := bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": named("a", "b", "values.yaml"),
		"a/values.yaml":    file(consumerValues),
		"b/hatchyard.yaml": provider("admin"),
	})
	v := onlyViolation(t, err, bundles.RuleSharedNotOffered)
	want := bundles.Violation{
		File: "a/values.yaml", Line: 2, Rule: "shared-not-offered",
		Msg: "a reads b's ci-token, but b does not share it",
	}
	if v != want {
		t.Errorf("got %+v, want %+v", v, want)
	}
}

func TestCatalogSharedOK(t *testing.T) {
	c, err := bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": named("a", "b", "values.yaml", "job.yaml"),
		"a/values.yaml":    file(consumerValues),
		"a/job.yaml":       file("kind: Secret\nstringData:\n  v: {{ .Shared \"b\" \"admin\" | quote }}\n"),
		"b/hatchyard.yaml": provider("ci-token, admin"),
	})
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := c.Get("b")
	if err != nil || strings.Join(m.Shares, ",") != "ci-token,admin" {
		t.Fatalf("b shares %v (%v)", m, err)
	}
}

// customManifest is a bundle "a" with a tools.yaml, one OpenAPI operation
// (repoGet, tool repo_get) and the given scope list on line 13.
func customManifest(scope string) *fstest.MapFile {
	return file("name: a\nversion: 1.0.0\nrevision: 1\nsummary: The a tool.\ninstall: {}\n" +
		"health:\n  http: https://{{ .Host }}/\n" +
		"tools:\n  openapi:\n    url: https://{{ .Host }}/spec.json\n    include: [repoGet]\n  custom: tools.yaml\n" +
		"scopes:\n  read:\n    - " + strings.ReplaceAll(scope, ",", "\n    - ") + "\n")
}

const customTools = `- name: app_list
  description: List the apps.
  upstream:
    kind: http
    url: "https://{{ .Host }}/api/apps"
- name: app_get
  description: One app.
  upstream: { kind: http, url: "https://{{ .Host }}/api/app" }
`

func TestCatalogCustomToolNames(t *testing.T) {
	_, err := bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": customManifest("repo_get,app_list,app_get"),
		"a/tools.yaml":     file(customTools),
	})
	if err != nil {
		t.Fatalf("tools.yaml names should be accepted: %v", err)
	}

	_, err = bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": customManifest("app_list,ghost"),
		"a/tools.yaml":     file(customTools),
	})
	v := onlyViolation(t, err, bundles.RuleToolNameUnknown)
	want := bundles.Violation{
		File: "a/hatchyard.yaml", Line: 16, Rule: "tool-name-unknown",
		Msg: `scope "read" lists "ghost", which is not a tool of this bundle`,
	}
	if v != want {
		t.Errorf("got %+v, want %+v", v, want)
	}
}

func TestCatalogCustomToolDuplicate(t *testing.T) {
	_, err := bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": customManifest("repo_get"),
		"a/tools.yaml":     file(customTools + "- name: repo_get\n  description: Shadow.\n  upstream: { kind: http }\n"),
	})
	v := onlyViolation(t, err, bundles.RuleToolNameDuplicate)
	want := bundles.Violation{
		File: "a/tools.yaml", Line: 9, Rule: "tool-name-duplicate",
		Msg: "repo_get is both an OpenAPI operation and a tool in tools.yaml",
	}
	if v != want {
		t.Errorf("got %+v, want %+v", v, want)
	}
}

func TestCatalogToolsFileErrorsSurface(t *testing.T) {
	_, err := bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": customManifest("app_list"),
		"a/tools.yaml":     file("- name: app_list\n  upstream: { kind: http }\n"),
	})
	v := onlyViolation(t, err, bundles.RuleToolsFile)
	if v.File != "a/tools.yaml" || v.Line != 1 || !strings.Contains(v.Msg, "app_list") {
		t.Errorf("got %+v", v)
	}

	_, err = bundles.NewCatalog(fstest.MapFS{"a/hatchyard.yaml": customManifest("app_list")})
	v = onlyViolation(t, err, bundles.RuleFileMissing)
	if v.File != "a/hatchyard.yaml" || v.Line != 12 || v.Msg != "tools.custom names tools.yaml, which is not in the bundle folder" {
		t.Errorf("missing file: got %+v", v)
	}
}

func TestCatalogSharedNotLiteral(t *testing.T) {
	forms := map[string]string{
		"variable":      `{{ $b := "b" }}{{ .Shared $b "ci-token" | quote }}`,
		"print bundle":  `{{ .Shared (print "b") "ci-token" | quote }}`,
		"printf name":   `{{ .Shared "b" (printf "%s" "ci-token") | quote }}`,
		"one argument":  `{{ .Shared "b" | quote }}`,
		"method value":  `{{ call .Shared "b" "ci-token" | quote }}`,
		"in a pipeline": `{{ "ci-token" | .Shared "b" | quote }}`,
	}
	for name, form := range forms {
		t.Run(name, func(t *testing.T) {
			_, err := bundles.NewCatalog(fstest.MapFS{
				"a/hatchyard.yaml": named("a", "b", "values.yaml"),
				"a/values.yaml":    file("kind: Secret\ntoken: " + form + "\n"),
				"b/hatchyard.yaml": provider("ci-token"),
			})
			v := onlyViolation(t, err, bundles.RuleSharedNotLiteral)
			want := bundles.Violation{File: "a/values.yaml", Line: 2, Rule: "shared-not-literal",
				Msg: ".Shared must name the bundle and the secret as plain quoted text"}
			if v != want {
				t.Errorf("got %+v, want %+v", v, want)
			}
		})
	}
}

// Raw strings and $.Shared are literals, so they get the usual checks.
func TestCatalogSharedLiteralForms(t *testing.T) {
	forms := []string{
		"{{ .Shared `b` `admin` | quote }}",
		`{{ $.Shared "b" "admin" | quote }}`,
		`{{ with .Shared "b" "admin" }}{{ . | quote }}{{ end }}`,
		`{{ define "x" }}{{ .Shared "b" "admin" | quote }}{{ end }}`,
	}
	for _, form := range forms {
		fsys := fstest.MapFS{
			"a/hatchyard.yaml": named("a", "b", "values.yaml"),
			"a/values.yaml":    file("kind: Secret\ntoken: " + form + "\n"),
			"b/hatchyard.yaml": provider("ci-token"),
		}
		_, err := bundles.NewCatalog(fsys)
		v := onlyViolation(t, err, bundles.RuleSharedNotOffered)
		if v.File != "a/values.yaml" || v.Line != 2 || v.Msg != "a reads b's admin, but b does not share it" {
			t.Errorf("%s: got %+v", form, v)
		}
		fsys["b/hatchyard.yaml"] = provider("ci-token, admin")
		if _, err := bundles.NewCatalog(fsys); err != nil {
			t.Errorf("%s: %v", form, err)
		}
	}
}

// renders is a bundle "a" that names deploy.tpl as a manifest and job.json as
// its setup job; requires is its requires list.
func renders(requires string) *fstest.MapFile {
	s := "name: a\nversion: 1.0.0\nrevision: 1\nsummary: The a tool.\n"
	if requires != "" {
		s += "requires: [" + requires + "]\n"
	}
	return file(s + "install:\n  manifests: [deploy.tpl]\nsetup:\n  job: job.json\n" +
		"health:\n  http: https://{{ .Host }}/\n")
}

func TestCatalogScansExactlyTheRenderedFiles(t *testing.T) {
	_, err := bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": renders(""),
		"a/deploy.tpl":     file("kind: Secret\ndata: {{ .Shared \"b\" \"admin\" | quote }}\n"),
		"a/job.json":       file("{\n\"env\": {{ .Shared \"b\" \"ci-token\" | quote }}\n}\n"),
		// Not named by the manifest, so never rendered and never parsed.
		"a/chart/templates/x.yaml": file("{{ include \"x\" . }}\n"),
		"a/extra.yaml":             file("y: {{ .Shared \"b\" \"admin\" }}\n"),
		"b/hatchyard.yaml":         provider("ci-token"),
	})
	vs, ok := err.(bundles.Violations)
	if !ok {
		t.Fatalf("want Violations, got %v", err)
	}
	want := bundles.Violations{
		{File: "a/deploy.tpl", Line: 2, Rule: "shared-not-required", Msg: "a reads b's admin, but b is not in its requires list"},
		{File: "a/job.json", Line: 2, Rule: "shared-not-required", Msg: "a reads b's ci-token, but b is not in its requires list"},
		// The setup job is checked for where secrets go, too.
		{File: "a/job.json", Line: 2, Rule: "secret-outside-secret", Msg: "job.json puts a secret into a document with no kind; put it in a Secret and read it with secretKeyRef, so the value never shows in the document itself"},
	}
	if !reflect.DeepEqual(vs, want) {
		t.Errorf("got\n%v\nwant\n%v", vs, want)
	}

	_, err = bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml":         manifest("a", ""),
		"a/chart/templates/x.yaml": file("{{ include \"x\" . }}\n"),
	})
	if err != nil {
		t.Errorf("an unnamed file must not be parsed: %v", err)
	}
}

func TestCatalogFileMissing(t *testing.T) {
	_, err := bundles.NewCatalog(fstest.MapFS{"a/hatchyard.yaml": renders("")})
	vs, ok := err.(bundles.Violations)
	if !ok {
		t.Fatalf("want Violations, got %v", err)
	}
	want := bundles.Violations{
		{File: "a/hatchyard.yaml", Line: 6, Rule: "file-missing", Msg: "install.manifests names deploy.tpl, which is not in the bundle folder"},
		{File: "a/hatchyard.yaml", Line: 8, Rule: "file-missing", Msg: "setup.job names job.json, which is not in the bundle folder"},
	}
	if !reflect.DeepEqual(vs, want) || bundles.RuleFileMissing != "file-missing" {
		t.Errorf("got\n%v\nwant\n%v", vs, want)
	}
}

func TestRenderedFiles(t *testing.T) {
	var m bundles.Manifest
	m.Install.Helm = &bundles.HelmSpec{Values: "values.yaml"}
	m.Install.Manifests = []string{"a.yaml", "values.yaml", "b.tpl"}
	m.Setup = &bundles.SetupSpec{Job: "job.json"}
	m.Tools.Custom = "tools.yaml"
	got := strings.Join(m.RenderedFiles(), ",")
	if got != "values.yaml,a.yaml,b.tpl,job.json,tools.yaml" {
		t.Errorf("RenderedFiles = %s", got)
	}
	if got := (&bundles.Manifest{}).RenderedFiles(); len(got) != 0 {
		t.Errorf("empty manifest: %v", got)
	}
}

func TestCatalogSharedInManifestFields(t *testing.T) {
	a := "name: a\nversion: 1.0.0\nrevision: 1\nsummary: The a tool.\nrequires: [b]\ninstall: {}\n" +
		"health:\n  http: https://{{ .Host }}/?t={{ .Shared \"b\" \"admin\" }}\n" +
		"tools:\n  openapi:\n    url: https://{{ .Host }}/{{ .Shared \"b\" \"ci-token\" }}\n    include: [repoGet]\n"
	_, err := bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": file(a),
		"b/hatchyard.yaml": provider("ci-token"),
	})
	v := onlyViolation(t, err, bundles.RuleSharedNotOffered)
	want := bundles.Violation{File: "a/hatchyard.yaml", Line: 8, Rule: "shared-not-offered",
		Msg: "a reads b's admin, but b does not share it"}
	if v != want {
		t.Errorf("got %+v, want %+v", v, want)
	}
}

func TestCatalogTemplateParseError(t *testing.T) {
	_, err := bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": named("a", "", "values.yaml"),
		"a/values.yaml":    file("x: 1\ny: {{ .Shared \"b\" \"c\" \n"),
	})
	v := onlyViolation(t, err, bundles.RuleTemplateParse)
	if v.File != "a/values.yaml" || v.Line != 2 {
		t.Errorf("got %+v", v)
	}
}

func grantProvider(name string) *fstest.MapFile {
	return file("name: " + name + "\nversion: 1.0.0\nrevision: 1\nsummary: P.\ninstall: {}\n" +
		"health:\n  http: https://{{ .Host }}/\n" +
		"tools:\n  openapi:\n    url: https://{{ .Host }}/s.json\n    include: [repoGet]\n" +
		"scopes:\n  read: [repo_get]\n")
}

func grantConsumer(grants string) *fstest.MapFile {
	return file("name: c\nversion: 1.0.0\nrevision: 1\nsummary: C.\nrequires: [p]\ninstall: {}\n" +
		"secrets:\n  - name: k\n    grants: [" + grants + "]\n" +
		"health:\n  http: https://{{ .Host }}/\n" +
		"scopes:\n  read: []\n")
}

func TestCatalogGrantNotAllowed(t *testing.T) {
	fsys := func(grants string) fstest.MapFS {
		return fstest.MapFS{"p/hatchyard.yaml": grantProvider("p"), "q/hatchyard.yaml": grantProvider("q"), "c/hatchyard.yaml": grantConsumer(grants)}
	}
	if _, err := bundles.NewCatalog(fsys("p:read, scans:report")); err != nil {
		t.Fatalf("a scope of a required bundle and scans:report should be allowed: %v", err)
	}
	cases := map[string]string{
		"c:read":     "grant c:read is not allowed: a bundle cannot grant its own scopes, because they are registered only after its secrets are made",
		"q:read":     "grant q:read is not allowed: c does not require q",
		"p:write":    "grant p:write is not allowed: p has no scope write",
		"scans:read": "grant scans:read is not allowed: the only scans grant a bundle may hold is scans:report",
	}
	for g, msg := range cases {
		t.Run(g, func(t *testing.T) {
			_, err := bundles.NewCatalog(fsys(g))
			v := onlyViolation(t, err, bundles.RuleGrantNotAllowed)
			want := bundles.Violation{File: "c/hatchyard.yaml", Line: 9, Rule: "grant-not-allowed", Msg: msg}
			if v != want {
				t.Errorf("got %+v, want %+v", v, want)
			}
		})
	}
}

func TestCatalogSecretInTools(t *testing.T) {
	for _, expr := range []string{`{{ .Secret "k" }}`, `{{ .Shared "p" "k" }}`, `{{ $.Secret "k" }}`} {
		t.Run(expr, func(t *testing.T) {
			tools := "- name: app_list\n  description: List the apps.\n  upstream:\n    kind: http\n    url: 'https://{{ .Host }}/api?t=" +
				expr + "'\n"
			_, err := bundles.NewCatalog(fstest.MapFS{
				"a/hatchyard.yaml": customManifest("app_list"),
				"a/tools.yaml":     file(tools),
			})
			var vs bundles.Violations
			if !errors.As(err, &vs) {
				t.Fatalf("got %v, want violations", err)
			}
			found := false
			for _, v := range vs {
				if v.Rule == bundles.RuleSecretInTools {
					found = true
					if v.File != "a/tools.yaml" || v.Line != 5 {
						t.Errorf("got %+v", v)
					}
				}
			}
			if !found {
				t.Errorf("no secret-in-tools violation in %v", vs)
			}
		})
	}
}

// setupBundle is a bundle "a" whose setup job is setup.yaml (job) and whose
// one manifest is deploy.yaml (deploy).
func setupBundle(job, deploy string) fstest.MapFS {
	return fstest.MapFS{
		"a/hatchyard.yaml": file("name: a\nversion: 1.0.0\nrevision: 1\nsummary: The a tool.\n" +
			"install:\n  manifests: [deploy.yaml]\nsetup:\n  job: setup.yaml\nhealth:\n  http: https://{{ .Host }}/\n"),
		"a/setup.yaml":  file(job),
		"a/deploy.yaml": file(deploy),
	}
}

const setupSA = "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: runner\n"

// setupJob is a Job (lines 1-12) running as sa, with env value on line 12.
func setupJob(sa, value string) string {
	s := "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: setup\nspec:\n  template:\n    spec:\n"
	if sa != "" {
		s += "      serviceAccountName: " + sa + "\n"
	} else {
		s += "      restartPolicy: Never\n"
	}
	return s + "      containers:\n        - name: setup\n          env:\n            - value: " + value + "\n"
}

func setupRole(rules string) string {
	return "apiVersion: rbac.authorization.k8s.io/v1\nkind: Role\nmetadata:\n  name: runner\nrules:\n" + rules
}

// violationsOf returns the violations of rule in err.
func violationsOf(t *testing.T, err error, rule string) bundles.Violations {
	t.Helper()
	var vs bundles.Violations
	if err != nil && !errors.As(err, &vs) {
		t.Fatalf("want Violations, got %T: %v", err, err)
	}
	var out bundles.Violations
	for _, v := range vs {
		if v.Rule == rule {
			out = append(out, v)
		}
	}
	return out
}

func TestCatalogSetupSAUndeclared(t *testing.T) {
	// Declared in the same file: fine. No serviceAccountName: fine.
	for name, job := range map[string]string{
		"declared": setupSA + "---\n" + setupJob("runner", "x"),
		"default":  setupJob("", "x"),
	} {
		if _, err := bundles.NewCatalog(setupBundle(job, "kind: ConfigMap\n")); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Named but not declared (only another name is).
	job := setupSA + "---\n" + setupJob("jenkins", "x")
	_, err := bundles.NewCatalog(setupBundle(job, "kind: ConfigMap\n"))
	vs := violationsOf(t, err, bundles.RuleSetupSAUndeclared)
	want := bundles.Violations{{
		File: "a/setup.yaml", Line: 13, Rule: "setup-sa-undeclared",
		Msg: "the setup Job runs as service account jenkins, but setup.yaml does not create a ServiceAccount of that name; add one to setup.yaml, so the job never borrows the rights of an account the chart made",
	}}
	if !reflect.DeepEqual(vs, want) {
		t.Errorf("got\n%v\nwant\n%v", vs, want)
	}
}

func TestCatalogSetupRoleTooBroad(t *testing.T) {
	ok := map[string]string{
		"create":               "  - apiGroups: [\"\"]\n    resources: [secrets]\n    verbs: [create]\n",
		"get and delete named": "  - apiGroups: [\"\"]\n    resources: [secrets]\n    resourceNames: [hatchyard-setup-output]\n    verbs: [get, delete]\n",
	}
	for name, rules := range ok {
		job := setupRole(rules) + "---\n" + setupJob("", "x")
		if _, err := bundles.NewCatalog(setupBundle(job, "kind: ConfigMap\n")); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := map[string]struct{ rules, says string }{
		"list":           {"  - apiGroups: [\"\"]\n    resources: [secrets]\n    verbs: [create, list]\n", "list on secrets"},
		"get unnamed":    {"  - apiGroups: [\"\"]\n    resources: [secrets]\n    verbs: [get]\n", "get on secrets without resourceNames"},
		"delete unnamed": {"  - apiGroups: [\"\"]\n    resources: [secrets]\n    verbs: [delete]\n", "delete on secrets without resourceNames"},
		"star verb":      {"  - apiGroups: [\"\"]\n    resources: [secrets]\n    verbs: [\"*\"]\n", "* on secrets"},
		"configmaps":     {"  - apiGroups: [\"\"]\n    resources: [configmaps]\n    verbs: [create]\n", "the resource configmaps"},
		"other group":    {"  - apiGroups: [apps]\n    resources: [secrets]\n    verbs: [create]\n", "the API group apps"},
		"no group":       {"  - resources: [secrets]\n    verbs: [create]\n", "a rule without apiGroups [\"\"]"},
		"urls":           {"  - nonResourceURLs: [\"/x\"]\n    verbs: [get]\n", "nonResourceURLs"},
	}
	for name, c := range bad {
		job := setupRole(c.rules) + "---\n" + setupJob("", "x")
		_, err := bundles.NewCatalog(setupBundle(job, "kind: ConfigMap\n"))
		vs := violationsOf(t, err, bundles.RuleSetupRoleTooBroad)
		if len(vs) == 0 {
			t.Errorf("%s: no setup-role-too-broad violation in %v", name, err)
			continue
		}
		v := vs[0]
		if v.File != "a/setup.yaml" || v.Line != 6 || !strings.Contains(v.Msg, c.says) ||
			!strings.HasPrefix(v.Msg, "Role runner may grant only create on secrets, plus get and delete on secrets named in resourceNames") {
			t.Errorf("%s: got %+v, want line 6 saying %q", name, v, c.says)
		}
	}

	// A RoleBinding in the setup file may not bind a ClusterRole.
	binding := "apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\nmetadata:\n  name: runner\nroleRef:\n  apiGroup: rbac.authorization.k8s.io\n  kind: ClusterRole\n  name: admin\n"
	_, err := bundles.NewCatalog(setupBundle(binding+"---\n"+setupJob("", "x"), "kind: ConfigMap\n"))
	vs := violationsOf(t, err, bundles.RuleSetupRoleTooBroad)
	if len(vs) != 1 || vs[0].Line != 7 || !strings.Contains(vs[0].Msg, "RoleBinding runner binds the ClusterRole admin") {
		t.Errorf("ClusterRole binding: got %v", vs)
	}
}

func TestCatalogSecretOutsideSecret(t *testing.T) {
	secretDoc := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\nstringData:\n  pw: {{ .Secret \"pw\" | quote }}\n"
	// A Secret document may hold the value, in a manifest or the setup job;
	// helm values are not checked.
	c := setupBundle(secretDoc+"---\n"+setupJob("", "plain"), secretDoc)
	c["a/hatchyard.yaml"] = file(strings.Replace(string(c["a/hatchyard.yaml"].Data), "install:\n",
		"install:\n  helm:\n    repo: https://charts.example.com/\n    chart: a\n    version: 1.0.0\n    values: values.yaml\n", 1))
	c["a/values.yaml"] = file("password: {{ .Secret \"pw\" | quote }}\n")
	if _, err := bundles.NewCatalog(c); err != nil {
		t.Fatalf("Secret documents and helm values: %v", err)
	}

	// A Job env literal in the setup file: line 12 of the Job, after the
	// 6-line Secret and the separator.
	_, err := bundles.NewCatalog(setupBundle(secretDoc+"---\n"+setupJob("", "{{ .Secret \"pw\" | quote }}"), "kind: ConfigMap\n"))
	vs := violationsOf(t, err, bundles.RuleSecretOutsideSecret)
	want := bundles.Violations{{
		File: "a/setup.yaml", Line: 19, Rule: "secret-outside-secret",
		Msg: "setup.yaml puts a secret into a Job; put it in a Secret and read it with secretKeyRef, so the value never shows in the Job itself",
	}}
	if !reflect.DeepEqual(vs, want) {
		t.Errorf("Job env: got\n%v\nwant\n%v", vs, want)
	}

	// In a manifest: a ConfigMap before a Secret, any spelling, and a
	// document with no kind. A "kind: Secret" inside a script does not count.
	deploy := "kind: ConfigMap\ndata:\n  a: {{ $.Secret \"pw\" | quote }}\n  script: |\n    kind: Secret\n" +
		"---\nkind: Secret\nstringData:\n  b: {{ .Secret \"pw\" | quote }}\n" +
		"---\nx: {{ .Secret \"pw\" | quote }}\n"
	_, err = bundles.NewCatalog(setupBundle(setupJob("", "x"), deploy))
	vs = violationsOf(t, err, bundles.RuleSecretOutsideSecret)
	if len(vs) != 2 || vs[0].File != "a/deploy.yaml" || vs[0].Line != 3 || !strings.Contains(vs[0].Msg, "into a ConfigMap") ||
		vs[1].Line != 11 || !strings.Contains(vs[1].Msg, "into a document with no kind") {
		t.Errorf("manifest: got %v", vs)
	}

	// .Shared counts too.
	shared := setupBundle(setupJob("", "x"), "kind: Deployment\nenv: {{ .Shared \"b\" \"ci-token\" | quote }}\n")
	shared["a/hatchyard.yaml"] = file(strings.Replace(string(shared["a/hatchyard.yaml"].Data), "install:", "requires: [b]\ninstall:", 1))
	shared["b/hatchyard.yaml"] = provider("ci-token")
	_, err = bundles.NewCatalog(shared)
	vs = violationsOf(t, err, bundles.RuleSecretOutsideSecret)
	if len(vs) != 1 || vs[0].Line != 2 || !strings.Contains(vs[0].Msg, "deploy.yaml puts a secret into a Deployment") {
		t.Errorf(".Shared: got %v", vs)
	}
}

// Consumers are the bundles whose templates read a provider's shares, in
// catalog order: what --rotate re-applies.
func TestCatalogConsumers(t *testing.T) {
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	for provider, want := range map[string][]string{
		"gitea":   {"argocd", "jenkins"},
		"argocd":  nil, // its ci-token is the gateway's own (the change queue's releases)
		"jenkins": nil,
	} {
		got, err := c.Consumers(provider)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("Consumers(%s) = %v, %v; want %v", provider, got, err, want)
		}
	}
	// Requiring a bundle without reading its shares is not consuming them.
	c, err = bundles.NewCatalog(fstest.MapFS{
		"a/hatchyard.yaml": manifest("a", ""),
		"b/hatchyard.yaml": manifest("b", "a"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.Consumers("a"); err != nil || len(got) != 0 {
		t.Errorf("Consumers(a) = %v, %v; want none", got, err)
	}
}
