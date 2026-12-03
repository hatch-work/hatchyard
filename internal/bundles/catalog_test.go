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

const consumerValues = "image: x\ntoken: {{ .Shared \"b\" \"ci-token\" | quote }}\n"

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
		"a/job.yaml":       file("env:\n  - value: {{ .Shared \"b\" \"admin\" | quote }}\n"),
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
				"a/values.yaml":    file("image: x\ntoken: " + form + "\n"),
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
			"a/values.yaml":    file("image: x\ntoken: " + form + "\n"),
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
