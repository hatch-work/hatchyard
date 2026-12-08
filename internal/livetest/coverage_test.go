package livetest

// This file has no build tag: it runs with go test ./... and checks the live
// test's source without running it. The rule (docs/specs/2026-12-08-
// hatchyard-catalog.md, section 8.4): a tool that isn't tested isn't shipped.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	shipped "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/tools/openapi"
)

// notLive lists shipped tools the nightly live test cannot call, each with
// the reason. Keep it empty if at all possible: a tool here ships untested
// against a real instance.
var notLive = map[string]string{}

// callMethods are the aiClient methods that make a tools/call; the tool's
// name is their second argument.
var callMethods = map[string]bool{"call": true, "mustCall": true}

// TestEveryShippedToolHasALiveCall fails when a tool of a shipped bundle
// (its tools.yaml names and its openapi include list, as the gateway names
// them) is not called anywhere in the live test, or sits in no scope group.
func TestEveryShippedToolHasALiveCall(t *testing.T) {
	tools, groups := shippedTools(t)
	called := liveCalls(t)
	if len(called) == 0 {
		t.Fatal("found no tool calls in the live test's source; did the aiClient's call methods change name?")
	}
	var missing []string
	for _, name := range tools {
		if len(groups[name]) == 0 {
			t.Errorf("%s sits in no scope group of its bundle: every tool needs one (catalog spec, section 8.1)", name)
		}
		for _, s := range groups[name] {
			if blanket[s] {
				t.Errorf("%s is in the group %q: there is no blanket group; put it in read, a named write group or admin", name, s)
			}
		}
		isCalled := called[name]
		reason, excused := notLive[name]
		switch {
		case isCalled && excused:
			t.Errorf("%s is on the notLive list but the live test calls it: take it off the list", name)
		case excused && strings.TrimSpace(reason) == "":
			t.Errorf("%s is on the notLive list without a reason", name)
		case !isCalled && !excused:
			missing = append(missing, name)
		}
	}
	for name := range notLive {
		if !slices.Contains(tools, name) {
			t.Errorf("the notLive list names %s, which no shipped bundle has", name)
		}
	}
	if len(missing) > 0 {
		t.Errorf("%d shipped tools have no live call in internal/livetest: %s.\nCall each through the aiClient (ai.call or ai.mustCall with the tool's name as a string literal) on real data or a throwaway resource, or, if it truly cannot run in the nightly, add it to notLive with the reason.",
			len(missing), strings.Join(missing, ", "))
	}
}

// blanket are group names the scope rule forbids.
var blanket = map[string]bool{"advanced": true, "all": true, "raw": true, "passthrough": true, "any": true}

// shippedTools returns every tool of every shipped bundle by its gateway
// name, sorted, and the scope groups each sits in.
func shippedTools(t *testing.T) ([]string, map[string][]string) {
	t.Helper()
	cat, err := bundles.NewCatalog(shipped.FS)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	groups := map[string][]string{}
	for _, b := range cat.Names() {
		m, fsys, err := cat.Get(b)
		if err != nil {
			t.Fatal(err)
		}
		var local []string
		if f := m.Tools.Custom; f != "" {
			data, err := fs.ReadFile(fsys, f)
			if err != nil {
				t.Fatalf("%s: %v", b, err)
			}
			list, err := bundles.ParseTools(b+"/"+f, data)
			if err != nil {
				t.Fatal(err)
			}
			for _, tool := range list {
				local = append(local, tool.Name)
			}
		}
		if m.Tools.OpenAPI != nil {
			for _, op := range m.Tools.OpenAPI.Include {
				local = append(local, openapi.SnakeCase(op))
			}
		}
		for _, n := range local {
			names = append(names, b+"."+n)
		}
		for scope, list := range m.Scopes {
			for _, n := range list {
				groups[b+"."+n] = append(groups[b+"."+n], scope)
			}
		}
	}
	sort.Strings(names)
	return names, groups
}

// liveCalls reads the live test's source (the files with the live build
// tag; the parser ignores build tags) and returns the tool names passed to
// the aiClient's call methods, as string literals or package constants.
func liveCalls(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var parsed []*ast.File
	for _, f := range files {
		file, err := parser.ParseFile(fset, f, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if !hasLiveTag(file) {
			continue
		}
		parsed = append(parsed, file)
	}
	consts := map[string]string{}
	for _, file := range parsed {
		for _, d := range file.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) {
						if s, ok := stringLit(vs.Values[i]); ok {
							consts[n.Name] = s
						}
					}
				}
			}
		}
	}
	called := map[string]bool{}
	for _, file := range parsed {
		ast.Inspect(file, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok || len(ce.Args) < 2 {
				return true
			}
			sel, ok := ce.Fun.(*ast.SelectorExpr)
			if !ok || !callMethods[sel.Sel.Name] {
				return true
			}
			if s, ok := stringLit(ce.Args[1]); ok {
				called[s] = true
			} else if id, ok := ce.Args[1].(*ast.Ident); ok && consts[id.Name] != "" {
				called[consts[id.Name]] = true
			}
			return true
		})
	}
	return called
}

func hasLiveTag(f *ast.File) bool {
	for _, cg := range f.Comments {
		if cg.Pos() >= f.Package {
			break
		}
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:build") && strings.Contains(c.Text, "live") {
				return true
			}
		}
	}
	return false
}

func stringLit(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	return s, err == nil
}
