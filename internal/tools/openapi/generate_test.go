package openapi

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const giteaFixture = "../gitea/testdata/swagger.v1.json"

func loadFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(giteaFixture)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFixtureIsValidJSON(t *testing.T) {
	if !json.Valid(loadFixture(t)) {
		t.Fatal("fixture is not valid JSON")
	}
}

func TestGenerateGitea(t *testing.T) {
	ops, err := Generate(loadFixture(t), []string{"repoGet", "createOrgRepo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 {
		t.Fatalf("got %d ops", len(ops))
	}
	if ops[0].Name != "repo_get" || ops[0].Method != "GET" || ops[0].Path != "/repos/{owner}/{repo}" {
		t.Errorf("op0 = %+v", ops[0])
	}
	if ops[1].Name != "create_org_repo" || ops[1].Method != "POST" || ops[1].Path != "/orgs/{org}/repos" {
		t.Errorf("op1 = %+v", ops[1])
	}
	var s struct {
		Type                 string                     `json:"type"`
		Properties           map[string]json.RawMessage `json:"properties"`
		Required             []string                   `json:"required"`
		AdditionalProperties *bool                      `json:"additionalProperties"`
	}
	if err := json.Unmarshal(ops[0].InputSchema, &s); err != nil {
		t.Fatal(err)
	}
	if s.Type != "object" || s.AdditionalProperties == nil || *s.AdditionalProperties {
		t.Errorf("schema = %s", ops[0].InputSchema)
	}
	if strings.Join(s.Required, ",") != "owner,repo" {
		t.Errorf("required = %v", s.Required)
	}
	if _, ok := s.Properties["owner"]; !ok {
		t.Errorf("missing owner property")
	}
	var s2 struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(ops[1].InputSchema, &s2); err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.Properties["body"]; !ok {
		t.Errorf("missing body property: %s", ops[1].InputSchema)
	}
	if strings.Join(s2.Required, ",") != "org" { // the spec does not mark the body required
		t.Errorf("required = %v", s2.Required)
	}
	if bytes.Contains(ops[1].InputSchema, []byte(`"$ref"`)) && !bytes.Contains(ops[1].InputSchema, []byte(`"$defs"`)) {
		t.Errorf("unresolved $ref: %s", ops[1].InputSchema)
	}
}

func TestGenerateDeterministic(t *testing.T) {
	inc := []string{"repoGet", "createOrgRepo", "repoCreatePullRequest"}
	a, err := Generate(loadFixture(t), inc)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Generate(loadFixture(t), inc)
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if !bytes.Equal(ja, jb) {
		t.Fatal("output differs between runs")
	}
}

func TestGenerateUnknownOp(t *testing.T) {
	_, err := Generate(loadFixture(t), []string{"nope"})
	if err == nil || err.Error() != `operation "nope" is not in the OpenAPI document` {
		t.Fatalf("err = %v", err)
	}
}

const formDoc = `{"swagger":"2.0","info":{"title":"t","version":"1"},"paths":{"/up":{"post":{"operationId":"upload","consumes":["multipart/form-data"],"parameters":[{"name":"f","in":"formData","type":"file","required":true}],"responses":{"200":{"description":"ok"}}}}}}`

func TestGenerateSkipsFormData(t *testing.T) {
	_, err := Generate([]byte(formDoc), []string{"upload"})
	want := `operation "upload" uses file upload, which is not supported; remove it from include`
	if err == nil || !strings.Contains(err.Error(), "uses file upload, which is not supported; remove it from include") {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

const v3Doc = `{"openapi":"3.0.3","info":{"title":"t","version":"1"},"paths":{"/things/{id}":{"post":{"operationId":"thingUpdate","summary":"Update a thing","parameters":[{"name":"id","in":"path","required":true,"schema":{"type":"integer","format":"int64"}},{"name":"mode","in":"query","schema":{"type":"string","enum":["a","b"]}},{"name":"X-Trace","in":"header","schema":{"type":"string"}}],"requestBody":{"required":true,"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Thing"}}}},"responses":{"200":{"description":"ok"}}}}},"components":{"schemas":{"Thing":{"type":"object","properties":{"name":{"type":"string"}}}}}}`

func TestGenerateOpenAPI3(t *testing.T) {
	ops, err := Generate([]byte(v3Doc), []string{"thingUpdate"})
	if err != nil {
		t.Fatal(err)
	}
	o := ops[0]
	if o.Name != "thing_update" || o.Method != "POST" || o.Path != "/things/{id}" || o.Description != "Update a thing" {
		t.Errorf("op = %+v", o)
	}
	if len(o.Params) != 3 {
		t.Errorf("params = %+v", o.Params)
	}
	var s struct {
		Properties map[string]map[string]any `json:"properties"`
		Required   []string                  `json:"required"`
		Defs       map[string]map[string]any `json:"$defs"`
	}
	if err := json.Unmarshal(o.InputSchema, &s); err != nil {
		t.Fatal(err)
	}
	if s.Properties["id"]["type"] != "integer" || s.Properties["id"]["format"] != "int64" {
		t.Errorf("id = %v", s.Properties["id"])
	}
	if _, ok := s.Properties["mode"]["enum"]; !ok {
		t.Errorf("mode lacks enum")
	}
	if _, ok := s.Properties["X-Trace"]; ok {
		t.Errorf("header param should be ignored")
	}
	if s.Properties["body"]["$ref"] != "#/$defs/Thing" {
		t.Errorf("body = %v", s.Properties["body"])
	}
	if _, ok := s.Defs["Thing"]["properties"]; !ok {
		t.Errorf("Thing missing from $defs: %s", o.InputSchema)
	}
}
