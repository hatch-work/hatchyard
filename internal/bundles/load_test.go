package bundles

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

const validManifest = `name: gitea
version: 1.22.6
revision: 1
summary: Git hosting.
requires: []
install:
  helm:
    repo: https://dl.gitea.com/charts/
    chart: gitea
    version: 10.6.0
    values: values.yaml
  manifests: []
  ingressClass: traefik
secrets:
  - name: admin-password
    length: 32
setup:
  job: setup.yaml
  outputs: [api-token]
health:
  http: https://{{ .Host }}/api/healthz
  timeout: 10m
hosts:
  - name: gitea
    service: gitea-http
    port: 3000
tools:
  openapi:
    url: https://{{ .Host }}/swagger.v1.json
    auth: { header: Authorization, prefix: "token ", secret: api-token }
    include: [repoCreate, repoGet]
scopes:
  read: [repo_get]
  write: [repo_create]
policy:
  scans:
    block_on: critical
`

func TestParseValid(t *testing.T) {
	m, err := Parse("gitea/hatchyard.yaml", []byte(validManifest))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := &Manifest{
		Name:     "gitea",
		Version:  "1.22.6",
		Revision: 1,
		Summary:  "Git hosting.",
		Requires: []string{},
		Secrets:  []SecretSpec{{Name: "admin-password", Length: 32}},
		Setup:    &SetupSpec{Job: "setup.yaml", Outputs: []string{"api-token"}},
		Health:   HealthSpec{HTTP: "https://{{ .Host }}/api/healthz", Timeout: Duration(10 * time.Minute)},
		Hosts:    []HostSpec{{Name: "gitea", Service: "gitea-http", Port: 3000}},
		Tools: ToolsSpec{OpenAPI: &OpenAPISpec{
			URL:     "https://{{ .Host }}/swagger.v1.json",
			Auth:    AuthSpec{Header: "Authorization", Prefix: "token ", Secret: "api-token"},
			Include: []string{"repoCreate", "repoGet"},
		}},
		Scopes: map[string][]string{"read": {"repo_get"}, "write": {"repo_create"}},
		Policy: map[string]any{"scans": map[string]any{"block_on": "critical"}},
	}
	want.Install.Helm = &HelmSpec{Repo: "https://dl.gitea.com/charts/", Chart: "gitea", Version: "10.6.0", Values: "values.yaml"}
	want.Install.Manifests = []string{}
	want.Install.IngressClass = "traefik"
	if !reflect.DeepEqual(m, want) {
		t.Errorf("Parse mismatch:\n got %#v\nwant %#v", m, want)
	}
}

// replace swaps one exact line of validManifest, failing the test if it is absent.
func replace(t *testing.T, old, new string) string {
	t.Helper()
	if !strings.Contains(validManifest, old) {
		t.Fatalf("validManifest has no %q", old)
	}
	return strings.Replace(validManifest, old, new, 1)
}

func parseViolations(t *testing.T, file, src string) Violations {
	t.Helper()
	m, err := Parse(file, []byte(src))
	if err == nil {
		t.Fatalf("Parse succeeded, want violations (manifest %+v)", m)
	}
	var vs Violations
	if !errors.As(err, &vs) {
		t.Fatalf("error is %T (%v), want Violations", err, err)
	}
	return vs
}

func TestParseRules(t *testing.T) {
	cases := []struct {
		name string
		file string
		src  func(t *testing.T) string
		rule string
		line int
	}{
		{"schema wrong type", "gitea/hatchyard.yaml",
			func(t *testing.T) string { return replace(t, "    port: 3000", "    port: web") },
			"schema", 26},
		{"schema missing required", "gitea/hatchyard.yaml",
			func(t *testing.T) string { return replace(t, "summary: Git hosting.\n", "") },
			"schema", 1},
		{"schema bad duration", "gitea/hatchyard.yaml",
			func(t *testing.T) string { return replace(t, "  timeout: 10m", "  timeout: ten minutes") },
			"schema", 22},
		{"name-format", "hatchyard.yaml",
			func(t *testing.T) string { return "name: Gitea\n" + strings.SplitN(validManifest, "\n", 2)[1] },
			"name-format", 1},
		{"name-matches-folder", "forgejo/hatchyard.yaml",
			func(t *testing.T) string { return validManifest },
			"name-matches-folder", 1},
		{"tool-name-unknown", "gitea/hatchyard.yaml",
			func(t *testing.T) string {
				return replace(t, "  write: [repo_create]", "  write:\n    - repo_create\n    - repo_delete")
			},
			"tool-name-unknown", 36},
		{"secret-undeclared in health", "gitea/hatchyard.yaml",
			func(t *testing.T) string {
				return replace(t, "  http: https://{{ .Host }}/api/healthz", `  http: https://{{ .Host }}/api/healthz?t={{ .Secret "probe" }}`)
			},
			"secret-undeclared", 21},
		{"secret-undeclared in openapi url", "gitea/hatchyard.yaml",
			func(t *testing.T) string {
				return replace(t, "    url: https://{{ .Host }}/swagger.v1.json", `    url: https://{{.Secret "spec-key"}}@{{ .Host }}/swagger.v1.json`)
			},
			"secret-undeclared", 29},
		{"secret-undeclared in auth", "gitea/hatchyard.yaml",
			func(t *testing.T) string {
				return replace(t, `    auth: { header: Authorization, prefix: "token ", secret: api-token }`,
					"    auth:\n      header: Authorization\n      secret: missing-token")
			},
			"secret-undeclared", 32},
		{"duplicate-secret", "gitea/hatchyard.yaml",
			func(t *testing.T) string {
				return replace(t, "    length: 32\n", "    length: 32\n  - name: admin-password\n    length: 16\n")
			},
			"duplicate-secret", 17},
		{"host-port-range", "gitea/hatchyard.yaml",
			func(t *testing.T) string { return replace(t, "    port: 3000", "    port: 70000") },
			"host-port-range", 26},
		{"host-port-range zero", "gitea/hatchyard.yaml",
			func(t *testing.T) string { return replace(t, "    port: 3000", "    port: 0") },
			"host-port-range", 26},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := parseViolations(t, tc.file, tc.src(t))
			if len(vs) != 1 {
				t.Fatalf("got %d violations, want 1: %v", len(vs), vs)
			}
			v := vs[0]
			if v.Rule != tc.rule || v.Line != tc.line || v.File != tc.file {
				t.Errorf("got %s (rule %q line %d), want rule %q line %d", v, v.Rule, v.Line, tc.rule, tc.line)
			}
			if v.Msg == "" {
				t.Errorf("violation has an empty message")
			}
		})
	}
}

func TestParseUnknownField(t *testing.T) {
	src := replace(t, "install:\n", "instal: {}\ninstall:\n")
	vs := parseViolations(t, "gitea/hatchyard.yaml", src)
	if len(vs) != 1 || vs[0].Rule != "schema" || vs[0].Line != 6 {
		t.Fatalf("got %v, want one schema violation at line 6", vs)
	}
	if !strings.Contains(vs[0].Msg, "instal") {
		t.Errorf("message %q does not name the unknown key", vs[0].Msg)
	}
}

func TestParseUnknownNestedField(t *testing.T) {
	src := replace(t, "    chart: gitea\n", "    chart: gitea\n    chrat: gitea\n")
	vs := parseViolations(t, "gitea/hatchyard.yaml", src)
	if len(vs) != 1 || vs[0].Rule != "schema" || vs[0].Line != 10 {
		t.Fatalf("got %v, want one schema violation at line 10", vs)
	}
}

func TestParseCollectsAll(t *testing.T) {
	src := "name: Gitea\n" + strings.SplitN(validManifest, "\n", 2)[1]
	src = strings.Replace(src, "    port: 3000", "    port: 0", 1)
	vs := parseViolations(t, "gitea/hatchyard.yaml", src)
	got := map[string]int{}
	for _, v := range vs {
		got[v.Rule] = v.Line
	}
	want := map[string]int{"name-format": 1, "name-matches-folder": 1, "host-port-range": 26}
	if !reflect.DeepEqual(got, want) || len(vs) != 3 {
		t.Errorf("got %v, want rules %v", vs, want)
	}
}

// With tools.custom set, Parse cannot see the tools.yaml names, so the
// unknown-name check for scopes runs in NewCatalog instead.
func TestParseCustomToolsDefersUnknownCheck(t *testing.T) {
	src := replace(t, "  write: [repo_create]", "  write: [repo_create, my_custom_tool]")
	src = strings.Replace(src, "    include: [repoCreate, repoGet]\n", "    include: [repoCreate, repoGet]\n  custom: tools.yaml\n", 1)
	if _, err := Parse("gitea/hatchyard.yaml", []byte(src)); err != nil {
		t.Fatalf("Parse: %v", err)
	}
}

func TestParseRootFolderSkipsNameCheck(t *testing.T) {
	if _, err := Parse("hatchyard.yaml", []byte(validManifest)); err != nil {
		t.Fatalf("Parse: %v", err)
	}
}

func TestParseSyntaxError(t *testing.T) {
	vs := parseViolations(t, "gitea/hatchyard.yaml", "name: gitea\n  bad: [\n")
	if vs[0].Line == 0 {
		t.Errorf("syntax error has no line: %v", vs)
	}
}

func TestViolationError(t *testing.T) {
	v := Violation{File: "gitea/hatchyard.yaml", Line: 12, Rule: "name-format", Msg: "bad name"}
	if got, want := v.Error(), "gitea/hatchyard.yaml:12: name-format: bad name"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	vs := Violations{v, v}
	if got := vs.Error(); got != v.Error()+"\n"+v.Error() {
		t.Errorf("Violations.Error() = %q", got)
	}
}

func TestParseBadTimeoutMessage(t *testing.T) {
	src := replace(t, "  timeout: 10m", "  timeout: ten minutes")
	vs := parseViolations(t, "gitea/hatchyard.yaml", src)
	if len(vs) != 1 || vs[0].Rule != "schema" || vs[0].Line != 22 {
		t.Fatalf("got %v, want one schema violation at line 22", vs)
	}
	if !strings.Contains(vs[0].Msg, "is not a duration such as 10m or 30s") {
		t.Errorf("message %q does not explain the duration format", vs[0].Msg)
	}
	if strings.Contains(vs[0].Msg, "^(") {
		t.Errorf("message %q shows a raw regexp", vs[0].Msg)
	}
}

func TestParseNonStringTimeout(t *testing.T) {
	src := replace(t, "  timeout: 10m", "  timeout: [1]")
	vs := parseViolations(t, "gitea/hatchyard.yaml", src)
	if len(vs) != 1 || vs[0].Rule != "schema" || vs[0].Line != 22 {
		t.Fatalf("got %v, want one schema violation at line 22", vs)
	}
}

func TestParseSharesUndeclared(t *testing.T) {
	src := replace(t, "setup:\n", "shares:\n  - api-token\n  - admin-password\n  - ci-token\nsetup:\n")
	vs := parseViolations(t, "gitea/hatchyard.yaml", src)
	if len(vs) != 1 {
		t.Fatalf("got %v, want one violation", vs)
	}
	v := vs[0]
	if RuleShareUndeclared != "share-undeclared" || v.Rule != RuleShareUndeclared || v.Line != 20 || v.File != "gitea/hatchyard.yaml" {
		t.Errorf("got %+v, want share-undeclared on line 20", v)
	}
	if !strings.Contains(v.Msg, `"ci-token"`) {
		t.Errorf("message %q does not name the entry", v.Msg)
	}

	ok := replace(t, "setup:\n", "shares: [api-token, admin-password]\nsetup:\n")
	m, err := Parse("gitea/hatchyard.yaml", []byte(ok))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !reflect.DeepEqual(m.Shares, []string{"api-token", "admin-password"}) {
		t.Errorf("Shares = %v", m.Shares)
	}
}

func TestParseNameReserved(t *testing.T) {
	for _, name := range []string{"hatchyard", "default", "kube-x"} {
		src := strings.Replace(validManifest, "name: gitea\n", "name: "+name+"\n", 1)
		vs := parseViolations(t, name+"/hatchyard.yaml", src)
		if len(vs) != 1 {
			t.Fatalf("%s: got %v, want one violation", name, vs)
		}
		want := Violation{
			File: name + "/hatchyard.yaml", Line: 1, Rule: "name-reserved",
			Msg: name + " is a name Hatchyard or Kubernetes uses for itself; choose another bundle name",
		}
		if vs[0] != want || RuleNameReserved != want.Rule {
			t.Errorf("%s: got %+v, want %+v", name, vs[0], want)
		}
	}
	src := strings.Replace(validManifest, "name: gitea\n", "name: hatchyard-x\n", 1)
	if _, err := Parse("hatchyard-x/hatchyard.yaml", []byte(src)); err != nil {
		t.Errorf("hatchyard-x should be allowed: %v", err)
	}
}
