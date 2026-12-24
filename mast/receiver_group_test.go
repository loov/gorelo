package mast_test

import (
	"go/ast"
	"strconv"
	"strings"
	"testing"
)

func TestPointerAliasReceiver(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"base.go":      "package m\ntype T struct{}\ntype P = *T\n",
		"a_linux.go":   "package m\nfunc (P) M(){}\n",
		"a_windows.go": "package m\nfunc (*T) M(){}\n",
	})
	if groupAt(t, ix, "a_linux.go", "M", 0) != groupAt(t, ix, "a_windows.go", "M", 0) {
		t.Fatal("pointer alias split method groups")
	}
}

func TestReceiverGroupsByBuild(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"base.go":      "package m\ntype T struct{}\ntype U struct{}\nvar _=min(1,2)\n",
		"a_linux.go":   "package m\ntype P = T\n",
		"a_windows.go": "package m\ntype P = U\nfunc (P) M(){}\nfunc min(a,b int)int{return a}\n",
	})
	fd := ix.FindDefs("M", "")[0].File.Syntax.Decls[1].(*ast.FuncDecl)
	if got := ix.ReceiverGroup(fd); got != groupAt(t, ix, "base.go", "U", 0) {
		t.Fatal("wrong receiver group")
	}
	use := identsIn(t, ix, "base.go", "min")[0]
	if !ix.MixedUniverseUse(use) || ix.IdentUse(use) == nil || ix.IdentUse(fd.Name) != nil {
		t.Fatal("unexpected use classification")
	}
}

func BenchmarkIdentUse(b *testing.B) {
	for _, n := range []int{1000, 2000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			ix := loadModule(b, map[string]string{"many.go": "package m\ntype T int\n" + strings.Repeat("var _ T\n", n)})
			ids := identsIn(b, ix, "many.go", "T")[1:]
			b.ReportAllocs()
			for b.Loop() {
				for _, id := range ids {
					if ix.IdentUse(id) == nil {
						b.Fatal("missing use")
					}
				}
			}
		})
	}
}

func TestTestOnlyShadow(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"base.go":        "package m\nvar _=min(1,2)\n",
		"helper_test.go": "package m\nfunc min(a,b int)int{return a}\n",
	})
	if !ix.MixedUniverseUse(identsIn(t, ix, "base.go", "min")[0]) {
		t.Fatal("missing production builtin")
	}
}

func TestMultiValueCall(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{"x.go": "package m\nfunc pair()(int,int){return 1,2}\nfunc sum(a,b int)int{return a+b}\nvar _=sum(pair())\n"})
	expr := ix.Pkgs[0].Files[0].Syntax.Decls[2].(*ast.GenDecl).Specs[0].(*ast.ValueSpec).Values[0].(*ast.CallExpr)
	if ix.MultiValueCall(expr) || !ix.MultiValueCall(expr.Args[0].(*ast.CallExpr)) {
		t.Fatal("wrong result arity")
	}
}
