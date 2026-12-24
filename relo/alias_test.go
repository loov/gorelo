package relo

import (
	"go/ast"
	"go/token"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
)

func generateAliases(rrs []*resolvedRelo, targetPath string, fset *token.FileSet) aliasResult {
	cc := compileCtx{ix: &mast.Index{Fset: fset}, imports: &importSet{byFile: make(map[string]*importChange)}}
	return cc.generateAliases(rrs, targetPath)
}

// makeRR builds a resolvedRelo for the declaration of identName in file.
func makeRR(t *testing.T, file *ast.File, identName string, kind mast.ObjectKind) *resolvedRelo {
	t.Helper()
	ident := findIdentByName(file, identName)
	if ident == nil {
		t.Fatalf("ident %q not found in source", identName)
	}
	f := &mast.File{Syntax: file}
	return &resolvedRelo{
		Group:      &mast.Group{Name: identName, Kind: kind},
		DefIdent:   &mast.Ident{Ident: ident, Kind: mast.IdentDef, File: f},
		File:       f,
		TargetName: identName,
	}
}

func TestGenerateFuncAlias_Generic(t *testing.T) {
	t.Parallel()

	src := `package p

func Map[T any](s []T) []T { return nil }
`
	file, fset := parseSource(t, src)
	rr := makeRR(t, file, "Map", mast.ObjectFunc)

	ar := generateAliases([]*resolvedRelo{rr}, "newpkg", fset)
	if len(ar.Stubs) != 1 {
		t.Fatalf("expected 1 stub, got %d", len(ar.Stubs))
	}
	stub := ar.Stubs[0]

	// The stub must include type parameters in the signature.
	if !strings.Contains(stub, "Map[T any]") {
		t.Errorf("stub missing type params in signature:\n%s", stub)
	}
	// The forwarding call must include type arguments.
	if !strings.Contains(stub, "newpkg.Map[T]") {
		t.Errorf("stub missing type args in forwarding call:\n%s", stub)
	}
}

func TestGenerateFuncAlias_GenericMultiParam(t *testing.T) {
	t.Parallel()

	src := `package p

func Zip[K comparable, V any](keys []K, vals []V) map[K]V { return nil }
`
	file, fset := parseSource(t, src)
	rr := makeRR(t, file, "Zip", mast.ObjectFunc)

	ar := generateAliases([]*resolvedRelo{rr}, "pkg", fset)
	stub := ar.Stubs[0]

	if !strings.Contains(stub, "Zip[K comparable, V any]") {
		t.Errorf("stub missing multi type params:\n%s", stub)
	}
	if !strings.Contains(stub, "pkg.Zip[K, V]") {
		t.Errorf("stub missing multi type args in call:\n%s", stub)
	}
}

func TestGenerateFuncAlias_NonGeneric(t *testing.T) {
	t.Parallel()

	src := `package p

func Add(a, b int) int { return a + b }
`
	file, fset := parseSource(t, src)
	rr := makeRR(t, file, "Add", mast.ObjectFunc)

	ar := generateAliases([]*resolvedRelo{rr}, "math", fset)
	stub := ar.Stubs[0]

	// Non-generic func should NOT have brackets.
	if strings.Contains(stub, "[") {
		t.Errorf("non-generic stub should not have type params:\n%s", stub)
	}
	if !strings.Contains(stub, "math.Add(a, b)") {
		t.Errorf("unexpected forwarding call:\n%s", stub)
	}
}

func TestGenerateVarAlias_NoStub(t *testing.T) {
	t.Parallel()

	src := `package p

var ErrFoo = "foo"
`
	file, fset := parseSource(t, src)
	rr := makeRR(t, file, "ErrFoo", mast.ObjectVar)

	// A var stub would copy the value and split state between the
	// old and new var, so none is generated.
	ar := generateAliases([]*resolvedRelo{rr}, "newpkg", fset)
	if len(ar.Stubs) != 0 {
		t.Errorf("var should get no stub, got:\n%s", strings.Join(ar.Stubs, "\n"))
	}
	if len(ar.Warnings) != 1 || !strings.Contains(ar.Warnings[0].Message, "no stub for var") {
		t.Errorf("want a no-stub warning, got %v", ar.Warnings)
	}
}

func TestGenerateFuncAlias_ParamShadowsTargetPkg(t *testing.T) {
	t.Parallel()

	// Parameter "newpkg" shadows the target package name.
	src := `package p

func Send(newpkg string) error { return nil }
`
	file, fset := parseSource(t, src)
	rr := makeRR(t, file, "Send", mast.ObjectFunc)

	ar := generateAliases([]*resolvedRelo{rr}, "newpkg", fset)
	stub := ar.Stubs[0]

	// The forwarding call must use "_newpkg.Send" not bare "newpkg.Send".
	if !strings.Contains(stub, "_newpkg.Send") {
		t.Errorf("stub should use aliased import name _newpkg:\n%s", stub)
	}
	// Make sure the bare (non-aliased) "newpkg.Send" is not used.
	withoutAlias := strings.ReplaceAll(stub, "_newpkg.Send", "")
	if strings.Contains(withoutAlias, "newpkg.Send") {
		t.Errorf("stub uses shadowed package name in forwarding call:\n%s", stub)
	}

	// Should have a warning.
	if len(ar.Warnings) == 0 {
		t.Error("expected warning about shadowed package name")
	}
	found := false
	for _, w := range ar.Warnings {
		if strings.Contains(w.Message, "shadows") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected warning containing 'shadows', got: %v", ar.Warnings)
	}
}

func TestGenerateFuncAlias_NoShadow(t *testing.T) {
	t.Parallel()

	src := `package p

func Send(msg string) error { return nil }
`
	file, fset := parseSource(t, src)
	rr := makeRR(t, file, "Send", mast.ObjectFunc)

	ar := generateAliases([]*resolvedRelo{rr}, "newpkg", fset)

	if len(ar.Warnings) != 0 {
		t.Errorf("expected no warnings, got: %v", ar.Warnings)
	}
	if !strings.Contains(ar.Stubs[0], "newpkg.Send") {
		t.Errorf("stub should use original package name:\n%s", ar.Stubs[0])
	}
}

func TestGenerateAliases_Shapes(t *testing.T) {
	t.Parallel()

	src := `package p

func F(int, string) {}

func G(_ int, p0 string) {}

func R() (n int, err error) { return 0, nil }

const C = 1

type List[E any] []E
`
	file, fset := parseSource(t, src)
	rrs := []*resolvedRelo{
		makeRR(t, file, "F", mast.ObjectFunc),
		makeRR(t, file, "G", mast.ObjectFunc),
		makeRR(t, file, "R", mast.ObjectFunc),
		makeRR(t, file, "C", mast.ObjectConst),
		makeRR(t, file, "List", mast.ObjectTypeName),
	}
	ar := generateAliases(rrs, "newpkg", fset)
	want := []string{
		"//go:fix inline\nfunc F(p0 int, p1 string) { newpkg.F(p0, p1) }",
		"//go:fix inline\nfunc G(_p0 int, p0 string) { newpkg.G(_p0, p0) }",
		"//go:fix inline\nfunc R() (n int, err error) { return newpkg.R() }",
		"//go:fix inline\nconst C = newpkg.C",
		"//go:fix inline\ntype List[E any] = newpkg.List[E]",
	}
	if len(ar.Stubs) != len(want) {
		t.Fatalf("got %d stubs, want %d:\n%s", len(ar.Stubs), len(want), strings.Join(ar.Stubs, "\n"))
	}
	for i, w := range want {
		if ar.Stubs[i] != w {
			t.Errorf("stub %d:\ngot:  %q\nwant: %q", i, ar.Stubs[i], w)
		}
	}
}

func TestStubBlankTypeParams(t *testing.T) {
	t.Parallel()
	file, fset := parseSource(t, "package p\ntype Box[_ any] int\nfunc F[_, T0 any](x T0) {}")
	for name, kind := range map[string]mast.ObjectKind{"Box": mast.ObjectTypeName, "F": mast.ObjectFunc} {
		rr := makeRR(t, file, name, kind)
		stub := generateAliases([]*resolvedRelo{rr}, "dst", fset).Stubs[0]
		if !strings.Contains(stub, name+"[") || strings.Contains(stub, "[_ ") || strings.Contains(stub, "[_,") || strings.Contains(stub, "[_]") || strings.Contains(stub, "[T0, T0") {
			t.Errorf("invalid type parameters: %s", stub)
		}
	}
}

func TestGenericAliasSyntax(t *testing.T) {
	t.Parallel()
	file, fset := parseSource(t, "package p\ntype T[dst *Q,] struct{}")
	rr := makeRR(t, file, "T", mast.ObjectTypeName)
	stub := generateAliases([]*resolvedRelo{rr}, "dst", fset).Stubs[0]
	if strings.Contains(stub, "= dst.") {
		t.Errorf("type parameter shadows import in %s", stub)
	}
	syntax, _ := parseSource(t, "package p\n"+stub)
	if syntax.Decls[0].(*ast.GenDecl).Specs[0].(*ast.TypeSpec).TypeParams == nil {
		t.Fatalf("missing type parameters in %s", stub)
	}
}
