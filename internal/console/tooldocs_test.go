package console

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/tools/openapi"
)

// openAPIFixtures are the pinned upstream OpenAPI documents of the bundles
// whose tools are generated from one, by bundle. The gitea document is the
// one Gitea 1.22.6 serves (the version the bundle pins).
var openAPIFixtures = map[string]string{
	"gitea": "../tools/gitea/testdata/swagger.v1.json",
}

// The marketplace documents generated tools from tooldocs/<bundle>.json,
// made from the pinned upstream document with the same generator the
// installer runs. This test fails when the file and the generator (or the
// manifest's include list) disagree. To write the file again:
//
//	HATCHYARD_UPDATE_TOOLDOCS=1 go test ./internal/console -run TestToolDocsMatchOpenAPI
func TestToolDocsMatchOpenAPI(t *testing.T) {
	e := newEnv(t, "")
	for _, name := range e.srv.catalog.Names() {
		m, _, err := e.srv.catalog.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		if m.Tools.OpenAPI == nil {
			continue
		}
		fixture, ok := openAPIFixtures[name]
		if !ok {
			t.Fatalf("%s generates its tools from OpenAPI, but this test has no pinned document for it", name)
		}
		doc, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		ops, err := openapi.Generate(doc, m.Tools.OpenAPI.Include)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]docTool, 0, len(ops))
		for _, o := range ops {
			out = append(out, docTool{Name: o.Name, Description: o.Description, InputSchema: o.InputSchema})
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", " ")
		if err := enc.Encode(out); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join("tooldocs", name+".json")
		if os.Getenv("HATCHYARD_UPDATE_TOOLDOCS") == "1" {
			if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		have, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v (write it with HATCHYARD_UPDATE_TOOLDOCS=1)", path, err)
		}
		if !bytes.Equal(bytes.ReplaceAll(have, []byte("\r\n"), []byte("\n")), buf.Bytes()) {
			t.Errorf("%s is out of date; write it again with HATCHYARD_UPDATE_TOOLDOCS=1", path)
		}
	}
}

func TestExampleCallFromSchema(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},"wait":{"type":"integer"},"size":{"type":"string","enum":["small","large"]},"tags":{"type":"array","items":{"type":"string"}}},"required":["name"]}`)
	got := exampleCall("argocd.deploy_and_wait", raw)
	var v struct {
		Method string `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(got), &v); err != nil {
		t.Fatalf("the example is not JSON: %v\n%s", err, got)
	}
	if v.Method != "tools/call" || v.Params.Name != "argocd.deploy_and_wait" {
		t.Fatalf("example: %s", got)
	}
	if v.Params.Arguments["name"] != "<name>" || v.Params.Arguments["wait"] != float64(1) || v.Params.Arguments["size"] != "small" {
		t.Fatalf("placeholders: %s", got)
	}
	// Required inputs come first.
	if strings.Index(got, `"name"`) > strings.Index(got, `"size"`) {
		t.Errorf("required input not first: %s", got)
	}
	in := schemaInputs(raw)
	if len(in) != 4 || in[0].Name != "name" || !in[0].Required || in[1].Required || in[2].Type != "array of string" {
		t.Errorf("inputs: %+v", in)
	}
}
