package webtools

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoRuntimeEventSubscription(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}

	fset := token.NewFileSet()
	var offenders []string

	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			continue
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		path := filepath.Join(".", name)
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}

		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if sel.Sel.Name != "EachEvent" && sel.Sel.Name != "WaitEvent" {
				return true
			}
			for _, arg := range call.Args {
				if usesRuntimeEventType(arg) {
					pos := fset.Position(call.Pos())
					offenders = append(offenders, pos.String())
				}
			}
			return true
		})
	}

	if len(offenders) > 0 {
		t.Fatalf("found Runtime-event subscription(s) — Runtime.enable would leak (CDP fingerprint): %v", offenders)
	}
}

func usesRuntimeEventType(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		if ident.Name == "proto" && strings.HasPrefix(sel.Sel.Name, "Runtime") {
			found = true
			return false
		}
		return true
	})
	return found
}
