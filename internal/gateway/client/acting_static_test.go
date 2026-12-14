package client

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

// Every call this package makes to a route that takes acting goes through
// act or doActing, so the Acting (or WithOperator) on its context is
// sent: a plain do on such a route would reach a linked gateway without
// it and be answered 428. The route is the call's path with every part
// that is not a literal read as "x".
func TestActingRoutesGoThroughAct(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, n, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(x ast.Node) bool {
			call, ok := x.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || len(call.Args) < 3 {
				return true
			}
			method, ok := literal(call.Args[1])
			if !ok {
				method = methodConst(call.Args[1])
			}
			if method == "" {
				return true
			}
			path, ok := pathOf(call.Args[2])
			if !ok || !strings.HasPrefix(path, "/api/") {
				return true
			}
			checked++
			if actingRoute(method, path) && sel.Sel.Name != "act" && sel.Sel.Name != "doActing" {
				t.Errorf("%s: %s %s goes through %s, not act: it would go without acting", fset.Position(call.Pos()), method, path, sel.Sel.Name)
			}
			return true
		})
	}
	if checked < 20 {
		t.Fatalf("only %d calls read: the check does not see the client's calls", checked)
	}
}

func literal(e ast.Expr) (string, bool) {
	b, ok := e.(*ast.BasicLit)
	if !ok || b.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(b.Value)
	return s, err == nil
}

// methodConst reads http.MethodX.
func methodConst(e ast.Expr) string {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || !strings.HasPrefix(sel.Sel.Name, "Method") {
		return ""
	}
	return strings.ToUpper(strings.TrimPrefix(sel.Sel.Name, "Method"))
}

// pathOf is a path expression with its non-literal parts as "x".
func pathOf(e ast.Expr) (string, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		return literal(v)
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return "", false
		}
		l, ok1 := pathOf(v.X)
		r, ok2 := pathOf(v.Y)
		return l + r, ok1 && ok2
	case *ast.CallExpr:
		if sel, ok := v.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "envPath" && len(v.Args) == 3 {
			rest, _ := literal(v.Args[2])
			return "/api/apps/x/env" + rest, true
		}
		return "x", true
	case *ast.Ident, *ast.SelectorExpr, *ast.IndexExpr:
		return "x", true
	}
	return "", false
}
