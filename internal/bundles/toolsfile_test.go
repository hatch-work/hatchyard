package bundles

import (
	"errors"
	"strings"
	"testing"
)

const goodTools = `
- name: jobs_list
  description: List the jobs.
  upstream:
    kind: http
    method: GET
    url: "https://{{ .Host }}/api/json?tree=jobs[name,color]"
    auth: { header: Authorization, prefix: "Basic ", secret: admin-basic }
- name: build_start
  description: Start a build.
  input_schema:
    type: object
    properties:
      job: { type: string }
    required: [job]
  upstream:
    kind: http
    method: POST
    url: "https://{{ .Host }}/job/{job}/buildWithParameters"
    body: none
`

func TestParseToolsReadsAList(t *testing.T) {
	tools, err := ParseTools("bundles/jenkins/tools.yaml", []byte(goodTools))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0].Name != "jobs_list" || tools[1].Name != "build_start" {
		t.Fatalf("tools = %+v", tools)
	}
	if string(tools[0].InputSchema) != `{"type":"object"}` {
		t.Fatalf("default schema = %s", tools[0].InputSchema)
	}
	if !strings.Contains(string(tools[1].InputSchema), `"required":["job"]`) || !strings.Contains(string(tools[1].Upstream), `"kind":"http"`) || !strings.Contains(string(tools[1].Upstream), `{{ .Host }}`) {
		t.Fatalf("second tool = %+v", tools[1])
	}
}

func TestParseToolsReportsEveryBrokenEntryWithItsLine(t *testing.T) {
	bad := `
- name: Bad-Name
  description: x
  upstream: { kind: http }
- name: no_desc
  upstream: { kind: http }
- name: no_kind
  description: x
  upstream: { url: "https://x" }
- name: bad_schema
  description: x
  input_schema: { type: string }
  upstream: { kind: http }
- name: fine
  description: x
  upstream: { kind: http }
- name: fine
  description: again
  upstream: { kind: http }
`
	_, err := ParseTools("t.yaml", []byte(bad))
	var vs Violations
	if !errors.As(err, &vs) || len(vs) != 5 {
		t.Fatalf("violations = %v", err)
	}
	for _, v := range vs {
		if v.Rule != RuleToolsFile || v.File != "t.yaml" || v.Line == 0 {
			t.Fatalf("violation = %+v", v)
		}
	}
	msgs := err.Error()
	for _, want := range []string{"snake_case", "no description", `needs a "kind"`, "type: object", "listed twice"} {
		if !strings.Contains(msgs, want) {
			t.Fatalf("missing %q in %s", want, msgs)
		}
	}
	if vs[0].Line > vs[1].Line {
		t.Fatal("violations not sorted by line")
	}
}

func TestParseToolsRejectsNonListAndBadYAML(t *testing.T) {
	_, err := ParseTools("t.yaml", []byte("name: x\n"))
	var vs Violations
	if !errors.As(err, &vs) || !strings.Contains(err.Error(), "must be a list") {
		t.Fatalf("mapping root: %v", err)
	}
	_, err = ParseTools("t.yaml", []byte("- name: [unclosed\n"))
	if !errors.As(err, &vs) || vs[0].Rule != RuleYAML {
		t.Fatalf("bad yaml: %v", err)
	}
	tools, err := ParseTools("t.yaml", []byte(""))
	if err != nil || len(tools) != 0 {
		t.Fatalf("empty file: %v %v", tools, err)
	}
}
