package gateway

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// toolNameRe finds an MCP tool's name (scans.latest, apps.remove) or an
// input's (source_ref) in a text.
var toolNameRe = regexp.MustCompile(`\b[a-z]+\.[a-z_]+\b|\bsource_(repo|ref)\b|(?i:\bcall\b)`)

// Every reason a template run stops with is in the customer's words: the
// literal text of each failed step's detail, and each stopRun's reason,
// names no tool and asks nobody to call one. What the AI does about it
// goes in next. The reasons are read from the package's source, so a new
// one is checked too.
func TestTemplateRunReasonsNameNoTools(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	check := func(where string, e ast.Expr) {
		ast.Inspect(e, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("%s: %v", where, err)
			}
			checked++
			if m := toolNameRe.FindString(s); m != "" {
				t.Errorf("%s: the customer's reason %q has %q; put what the AI does in next", fset.Position(lit.Pos()), s, m)
			}
			return true
		})
	}
	for _, en := range entries {
		name := en.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CompositeLit:
				if id, ok := x.Type.(*ast.Ident); !ok || id.Name != "runResult" {
					return true
				}
				var detail ast.Expr
				failed := false
				for _, el := range x.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					switch k, _ := kv.Key.(*ast.Ident); {
					case k == nil:
					case k.Name == "state":
						v, ok := kv.Value.(*ast.Ident)
						failed = ok && v.Name == "runFailed"
					case k.Name == "detail":
						detail = kv.Value
					}
				}
				if failed && detail != nil {
					check(name, detail)
				}
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "stopRun" && len(x.Args) >= 3 {
					check(name, x.Args[2])
				}
			}
			return true
		})
	}
	if checked < 25 {
		t.Fatalf("only %d reasons were found in the source; the check reads too little", checked)
	}
}

// A template install whose build failed shows in apps.get as needing the
// customer's input, with a message in their words, and next, the AI's
// instruction: which tools to read the build with, and to call
// templates.install again. The answer of the tool that tries it again
// has both.
func TestTemplatesFailedBuildSplitsMessageAndNext(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	f.mu.Lock()
	f.built = false
	f.mu.Unlock()
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr {
		t.Fatalf("install: %s", text)
	}
	a, _ := h.g.AppByName(ctx, "acme")
	buildRef := func() string {
		run, err := h.g.loadRun(a.ID)
		if err != nil || run == nil {
			t.Fatalf("run: %+v %v", run, err)
		}
		i := slices.IndexFunc(run.Steps, func(s templateStep) bool { return s.Kind == stepBuild })
		if i < 0 {
			t.Fatalf("no build step: %+v", run.Steps)
		}
		return run.Steps[i].Ref
	}
	for range 20 {
		h.g.TemplateTick(ctx)
		h.serveAgent(t)
		if strings.HasPrefix(buildRef(), "sha:") {
			break
		}
	}
	starter, ok := strings.CutPrefix(buildRef(), "sha:")
	if !ok {
		t.Fatalf("the build step follows no commit: %q", buildRef())
	}
	f.mu.Lock()
	f.buildOf = map[string]string{starter: "failure"}
	f.mu.Unlock()
	run := h.ticksUntil(t, a.ID, runFailed)
	if !strings.Contains(run.Detail, "did not pass") || !strings.Contains(run.Next, "builds.log") {
		t.Fatalf("run: detail %q, next %q", run.Detail, run.Next)
	}

	text, isErr := callText(t, ai, "apps.get", map[string]any{"name": "acme"})
	var v struct {
		State    string `json:"state"`
		Message  string `json:"message"`
		Next     string `json:"next"`
		Progress *struct {
			Detail string `json:"detail"`
			Next   string `json:"next"`
		} `json:"progress"`
	}
	if isErr || json.Unmarshal([]byte(text), &v) != nil {
		t.Fatalf("apps.get: %s", text)
	}
	if v.State != appNeedsInput || v.Message != run.Detail || !strings.Contains(v.Message, "The build of") {
		t.Fatalf("apps.get: %s", text)
	}
	if m := toolNameRe.FindString(v.Message); m != "" {
		t.Fatalf("the customer's message %q names %q", v.Message, m)
	}
	for _, want := range []string{"builds.list", "builds.log", "templates.install again"} {
		if !strings.Contains(v.Next, want) {
			t.Fatalf("next %q lacks %q", v.Next, want)
		}
	}
	if v.Progress == nil || v.Progress.Detail != v.Message || v.Progress.Next != v.Next {
		t.Fatalf("progress: %s", text)
	}

	// The console's reads carry the customer's reason, never the AI's
	// next step.
	for _, path := range []string{"/api/apps", "/api/apps/" + a.ID} {
		code, _, raw := h.do(t, h.operator, "GET", path, nil)
		var one App
		var list []App
		if path == "/api/apps" {
			if json.Unmarshal([]byte(raw), &list) != nil || len(list) != 1 {
				t.Fatalf("GET %s: %d %s", path, code, raw)
			}
			one = list[0]
		} else if json.Unmarshal([]byte(raw), &one) != nil {
			t.Fatalf("GET %s: %d %s", path, code, raw)
		}
		if code != 200 || one.SetupStopped != run.Detail || strings.Contains(raw, "builds.log") {
			t.Fatalf("GET %s: %d %s", path, code, raw)
		}
	}

	// Tried again: the run is running, with neither its old reason nor
	// its next.
	f.mu.Lock()
	f.buildOf = nil
	f.built = true
	f.mu.Unlock()
	if text, isErr := callText(t, ai, "templates.install", map[string]any{"template": "website", "name": "acme"}); isErr {
		t.Fatalf("again: %s", text)
	}
	if run, _ := h.g.loadRun(a.ID); run.State != runRunning || run.Next != "" || slices.ContainsFunc(run.Steps, func(s templateStep) bool { return s.Next != "" }) {
		t.Fatalf("a run tried again keeps its next: %+v", run)
	}
	if _, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+a.ID, nil); strings.Contains(raw, "setup_stopped") {
		t.Fatalf("a run tried again still shows stopped: %s", raw)
	}
	if run := h.ticksUntil(t, a.ID, runDone); run.Next != "" {
		t.Fatalf("finished run: %+v", run)
	}
}

// A run saved before next existed still loads, with all of its reason in
// detail.
func TestTemplateRunWithoutNextLoads(t *testing.T) {
	var run templateRun
	old := `{"app":"x","key":"k","action":"install","steps":[{"kind":"build","title":"Build","state":"failed","detail":"The build did not pass. Call templates.install again."}],"state":"failed","detail":"The build did not pass. Call templates.install again.","started":"2026-12-01T00:00:00Z","updated":"2026-12-01T00:00:00Z"}`
	if err := json.Unmarshal([]byte(old), &run); err != nil || run.Next != "" || run.Steps[0].Next != "" || !strings.Contains(run.Detail, "Call templates.install") {
		t.Fatalf("run: %+v %v", run, err)
	}
}
