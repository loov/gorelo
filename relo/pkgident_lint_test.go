package relo

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestNoPackageClauseTestSuffix enforces that code deciding whether a
// file belongs to another package than its directory's goes through
// compileCtx.otherPackage. Testing the package clause for a _test
// suffix alone misses ignored generators that declare package main in
// the same directory, which caused false capture and import collision
// errors.
func TestNoPackageClauseTestSuffix(t *testing.T) {
	t.Parallel()

	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == "otherPackage" {
				continue
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 2 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "HasSuffix" {
					return true
				}
				lit, ok := call.Args[1].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				if suffix, _ := strconv.Unquote(lit.Value); suffix != "_test" {
					return true
				}
				arg := string(src[fset.Position(call.Args[0].Pos()).Offset:fset.Position(call.Args[0].End()).Offset])
				if strings.HasSuffix(arg, ".Syntax.Name.Name") {
					t.Errorf("%v: HasSuffix(%s, \"_test\") misses ignored files of another package; use cc.otherPackage",
						fset.Position(call.Pos()), arg)
				}
				return true
			})
		}
	}
}
