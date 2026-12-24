package mast_test

import (
	"fmt"
	"testing"
)

// TestFieldOwnerIgnoresNamedFieldTypes verifies that a struct field keeps
// its declaring type as owner even when another struct has a field of
// that named type.
func TestFieldOwnerIgnoresNamedFieldTypes(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go":            "package a\n\ntype Config struct{ Host string }\n",
		"a/a_windows.go":    "package a\n\ntype zz struct{ c Config }\n",
		"a/aliases_test.go": "package a\ntype Y Config\ntype Z = Config\n",
		"b/b.go":            "package b\n\nimport \"m/a\"\n\nfunc H(c a.Config) string { return c.Host }\n",
	})
	def := groupAt(t, ix, "a/a.go", "Host", 0)
	use := groupAt(t, ix, "b/b.go", "Host", 0)
	if def != use {
		t.Error("c.Host in b is not in the Config.Host group")
	}
}

// TestAnonymousStructVarFieldAcrossPackages verifies that a field of a
// package-level variable's anonymous struct type is one group across
// packages.
func TestAnonymousStructVarFieldAcrossPackages(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go": "package a\n\nvar Config struct{ Host string }\n",
		"b/b.go": "package b\n\nimport \"m/a\"\n\nvar H = a.Config.Host\n",
	})
	def := groupAt(t, ix, "a/a.go", "Host", 0)
	use := groupAt(t, ix, "b/b.go", "Host", 0)
	if def != use {
		t.Error("a.Config.Host in b is not in the Config.Host group")
	}
}

// TestAnonymousAndLocalReceiverMethodsDistinct verifies that methods of
// distinct anonymous interfaces, and of a function-local type, do not merge
// with same-named methods elsewhere.
func TestAnonymousAndLocalReceiverMethodsDistinct(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a.go": `package m

func F[T interface{ M() }](t T) { t.M() }
func G[T interface{ M() }](t T) { t.M() }

type I struct{}

func (I) N() {}

func L() {
	type I interface{ N() }
	var i I
	i.N()
}
`,
	})
	if groupAt(t, ix, "a.go", "M", 0) == groupAt(t, ix, "a.go", "M", 2) {
		t.Error("M of F's and G's constraints share a group")
	}
	if groupAt(t, ix, "a.go", "N", 0) == groupAt(t, ix, "a.go", "N", 1) {
		t.Error("package-level I.N and local I.N share a group")
	}
	if groupAt(t, ix, "a.go", "N", 1) != groupAt(t, ix, "a.go", "N", 2) {
		t.Error("local I.N use is not linked to its definition")
	}
}

// TestCrossPackageConstrainedReference verifies that a qualified reference
// to a declaration that only exists on another platform joins its group.
func TestCrossPackageConstrainedReference(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go":       "package a\n",
		"a/a_plan9.go": "package a\n\nfunc F() {}\n",
		"b/b_plan9.go": "package b\n\nimport \"m/a\"\n\nfunc G() { a.F() }\n",
		"c/c_plan9.go": "package c\n\nimport \"m/d\"\n\nvar V = d.D\n",
		"d/d_plan9.go": "package d\n\nconst D = 1\n",
		"e/e.go":       "package e\n\nimport \"m/a\"\n\nfunc H() { a.F() }\n",
	})
	if groupAt(t, ix, "a/a_plan9.go", "F", 0) != groupAt(t, ix, "b/b_plan9.go", "F", 0) {
		t.Error("a.F in b is not in a.F's group")
	}
	if groupAt(t, ix, "a/a_plan9.go", "F", 0) != groupAt(t, ix, "e/e.go", "F", 0) {
		t.Error("a.F in e is not in a.F's group")
	}
	if groupAt(t, ix, "d/d_plan9.go", "D", 0) != groupAt(t, ix, "c/c_plan9.go", "D", 0) {
		t.Error("d.D in c is not in d.D's group")
	}
}

// TestBuiltinUseNotLinkedToPackageFunc verifies that a call to the builtin
// min in one build variant does not join a package-level min declared in
// another variant.
func TestBuiltinUseNotLinkedToPackageFunc(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"x_plan9.go":   "package m\n\nfunc F() {}\n\nfunc min(a, b int) int { return a }\n",
		"x_windows.go": "package m\n\nfunc F() {}\n\nvar V = min(1, 2)\n",
	})
	if g := ix.Group(identsIn(t, ix, "x_windows.go", "min")[0]); g != nil {
		t.Errorf("builtin min use joined group %s (%d idents)", g.Name, len(g.Idents))
	}
}

// TestAnonymousInterfaceVarMethodAcrossPackages verifies that a method of
// a package-level variable's anonymous interface type is one group across
// packages.
func TestAnonymousInterfaceVarMethodAcrossPackages(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go": "package a\n\nvar X interface{ M() }\n\nvar Y interface{ M() }\n",
		"b/b.go": "package b\n\nimport \"m/a\"\n\nfunc F() { a.X.M() }\n",
	})
	def := groupAt(t, ix, "a/a.go", "M", 0)
	if def != groupAt(t, ix, "b/b.go", "M", 0) {
		t.Error("a.X.M in b is not in X.M's group")
	}
	if def == groupAt(t, ix, "a/a.go", "M", 1) {
		t.Error("X.M and Y.M share a group")
	}
}

// TestCrossPackageConstrainedSelectors verifies that field and method
// selectors through types or methods that exist only on another platform
// join their definitions' groups.
func TestCrossPackageConstrainedSelectors(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go":         "package a\n\ntype H struct{}\n",
		"a/a_plan9.go":   "package a\n\ntype T struct{ PlanField int }\n\nfunc (T) PlanM() {}\n\nfunc (H) HM() {}\n",
		"a/a_windows.go": "package a\n\ntype T struct{ WinField int }\n\nfunc (T) WinM() {}\n",
		"b/b_plan9.go":   "package b\n\nimport \"m/a\"\n\nvar V = a.T{}.PlanField\n\nfunc F(x a.T, h a.H) { x.PlanM(); h.HM() }\n",
		"b/b_windows.go": "package b\n\nimport \"m/a\"\n\nvar V = a.T{}.WinField\n\nfunc F(x a.T) { x.WinM() }\n",
		"d/d_plan9.go":   "package d\n\nimport \"m/a\"\n\nfunc P(x a.T) { x.PlanM() }\n",
		"d/d_windows.go": "package d\n\nimport \"m/a\"\n\nfunc W(x a.T) { x.WinM() }\n",
	})
	for _, tc := range []struct{ def, use, name string }{
		{"a/a_plan9.go", "b/b_plan9.go", "PlanField"},
		{"a/a_plan9.go", "b/b_plan9.go", "PlanM"},
		{"a/a_plan9.go", "b/b_plan9.go", "HM"},
		{"a/a_windows.go", "b/b_windows.go", "WinField"},
		{"a/a_windows.go", "b/b_windows.go", "WinM"},
		{"a/a_plan9.go", "d/d_plan9.go", "PlanM"},
		{"a/a_windows.go", "d/d_windows.go", "WinM"},
	} {
		def := groupAt(t, ix, tc.def, tc.name, 0)
		if def != groupAt(t, ix, tc.use, tc.name, 0) {
			t.Errorf("%s in %s is not in its definition's group", tc.name, tc.use)
		}
	}
}

// TestAliasReceiverMethodAcrossPackages verifies that a method declared
// on an alias of a named type is one group with its uses through the
// named type in another package.
func TestAliasReceiverMethodAcrossPackages(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go": "package a\n\ntype T struct{}\n\ntype A = T\n\nfunc (A) M() {}\n\nfunc (*A) P() {}\n",
		"b/b.go": "package b\n\nimport \"m/a\"\n\nfunc F(t a.T) { t.M(); t.P() }\n",
	})
	for _, name := range []string{"M", "P"} {
		if groupAt(t, ix, "a/a.go", name, 0) != groupAt(t, ix, "b/b.go", name, 0) {
			t.Errorf("t.%s in b is not in the group of A.%s", name, name)
		}
	}
}

// TestAliasReceiverMethodAcrossVariants verifies that build-tag variants
// of a method, one declared on an alias and one on the named type, are
// one group.
func TestAliasReceiverMethodAcrossVariants(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go":         "package a\n\ntype T struct{}\n\ntype A = T\n",
		"a/a_linux.go":   "package a\n\nfunc (A) M() {}\n",
		"a/a_windows.go": "package a\n\nfunc (T) M() {}\n",
		"b/b.go":         "package b\n\nimport \"m/a\"\n\nfunc F(t a.T) { t.M() }\n",
	})
	use := groupAt(t, ix, "b/b.go", "M", 0)
	for _, file := range []string{"a/a_linux.go", "a/a_windows.go"} {
		if groupAt(t, ix, file, "M", 0) != use {
			t.Errorf("M in %s is not in the group of t.M in b", file)
		}
	}
}

func TestBuiltinInDisjointFile(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"x_plan9.go":   "package m\nfunc min(a, b int) int { return a }\n",
		"x_windows.go": "package m\nvar V = min(1, 2)\n",
	})
	if g := ix.Group(identsIn(t, ix, "x_windows.go", "min")[0]); g != nil {
		t.Errorf("builtin min use joined group %s", g.Name)
	}
}

func TestImportedMethodVariant(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go":       "package a\ntype A struct{}\ntype B struct{}\nfunc (A) M() {}\nfunc (B) M() {}\n",
		"a/normal.go":  "//go:build !plan9\n\npackage a\ntype T struct{ A }\n",
		"a/a_plan9.go": "package a\ntype T struct{ B }\nfunc (T) Plan() {}\n",
		"mid/m.go":     "package mid\nimport \"m/a\"\ntype H struct{ a.T }\n",
		"b/b_plan9.go": "package b\nimport (\"m/a\"; \"m/mid\")\nfunc F(t a.T) { t.M() }\nfunc G(h mid.H) { h.Plan() }\n",
	})
	if groupAt(t, ix, "a/a.go", "M", 0) == groupAt(t, ix, "b/b_plan9.go", "M", 0) {
		t.Error("Plan 9 selector joined the other platforms' A.M group")
	}
	if groupAt(t, ix, "a/a.go", "M", 1) != groupAt(t, ix, "b/b_plan9.go", "M", 0) {
		t.Error("Plan 9 selector missed B.M")
	}
	if groupAt(t, ix, "a/a_plan9.go", "Plan", 0) != groupAt(t, ix, "b/b_plan9.go", "Plan", 0) {
		t.Error("mid.H did not import the Plan 9 method set")
	}
}

func TestExternalTestsDoNotMergeWithSibling(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go":             "package a\n",
		"a/external_test.go": "package a_test\nimport other \"m/a_test\"\nfunc F() { other.F() }\n",
		"a_test/sibling.go":  "package other\nfunc F() {}\n",
	})
	real := groupAt(t, ix, "sibling.go", "F", 0)
	if real == groupAt(t, ix, "external_test.go", "F", 0) {
		t.Error("external test definition joined the sibling package")
	}
	if real != groupAt(t, ix, "external_test.go", "F", 1) {
		t.Error("external test import missed the sibling package")
	}
}

func TestUniverseEmbedding(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{"a.go": "package m\ntype T struct{error}\n"})
	if g := ix.Group(identsIn(t, ix, "a.go", "error")[0]); g != nil {
		t.Errorf("embedded predeclared error has group %v", g)
	}
}

func TestInitMethodVariants(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{"a.go": "package m\ntype T struct{}\n", "t_linux.go": "package m\nfunc (T) init(){}\n", "t_windows.go": "package m\nfunc (T) init(){}\n"})
	if defs := ix.FindFieldDefs("T", "init", ""); len(defs) != 1 {
		t.Errorf("got %d init method groups, want one", len(defs))
	}
}

func TestAnonymousAliasOwner(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"shared.go":    "package m\ntype A = struct { X int }\n",
		"t_linux.go":   "package m\nvar Z A\nvar _ = Z.X\n",
		"t_windows.go": "package m\nvar Z struct{ X int }\n",
	})
	a := groupAt(t, ix, "shared.go", "X", 0)
	if a != groupAt(t, ix, "t_linux.go", "X", 0) {
		t.Error("use lost its declaring alias")
	}
	if a == groupAt(t, ix, "t_windows.go", "X", 0) {
		t.Error("alias merged with an unrelated field")
	}
}

func TestNestedAliasOwner(t *testing.T) {
	t.Parallel()
	src := "package m\ntype A0 = struct{ Value int }\n"
	for i := 1; i <= 25; i++ {
		src += fmt.Sprintf("type A%d = struct { L,R *A%d }\n", i, i-1)
	}
	src += "var Root A25\nvar _ = A0{}.Value\n"
	ix := loadModule(t, map[string]string{"dag.go": src})
	if groupAt(t, ix, "dag.go", "Value", 0) != groupAt(t, ix, "dag.go", "Value", 1) {
		t.Error("unexpected field group")
	}
}

func TestImportedTagVariants(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go":         "package a\ntype A struct{}\ntype B struct{}\nfunc(A) Do(){}\nfunc(B) Do(){}\n",
		"a/default.go":   "//go:build !feature\n\npackage a\ntype T struct{ A }\n",
		"a/feature.go":   "//go:build feature\n\npackage a\ntype T struct{ B }\n",
		"b/use_linux.go": "package b\nimport \"m/a\"\nfunc Call(t a.T){t.Do()}\n",
	})
	for i := range 2 {
		if groupAt(t, ix, "a/a.go", "Do", i) != groupAt(t, ix, "use_linux.go", "Do", 0) {
			t.Errorf("call missing method variant %d", i)
		}
	}
}

func TestReleaseCompatibilityAcrossImports(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"p/base.go": "package p\ntype A struct{}\ntype B struct{}\nfunc(A) M(){}\nfunc(B) M(){}\n",
		"p/old.go":  "//go:build !go1.22\n\npackage p\ntype T struct{A}\n",
		"p/new.go":  "//go:build go1.22\n\npackage p\ntype T struct{B}\n",
		"caller.go": "//go:build go1.23\n\npackage m\nimport \"m/p\"\nfunc F(t p.T){ t.M() }\n",
	})
	if groupAt(t, ix, "p/base.go", "M", 0) == groupAt(t, ix, "caller.go", "M", 0) || groupAt(t, ix, "p/base.go", "M", 1) != groupAt(t, ix, "caller.go", "M", 0) {
		t.Fatal("go1.23 caller linked to pre-go1.22 method")
	}
}

func TestInferredVariableKeepsFieldOwner(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"base.go":      "package m\nvar A struct{ X int }\n",
		"a_linux.go":   "package m\nvar Z=A\nvar _=Z.X\n",
		"a_windows.go": "package m\nvar Z struct{ X int }\n",
	})
	a := groupAt(t, ix, "base.go", "X", 0)
	if a != groupAt(t, ix, "a_linux.go", "X", 0) || a == groupAt(t, ix, "a_windows.go", "X", 0) {
		t.Fatal("inferred variable stole A.X")
	}
}

func TestRepeatedBlankFieldOwner(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{"base.go": "package m\ntype T struct{ _ struct{ X int }; _ struct{ X string } }\n"})
	if groupAt(t, ix, "base.go", "X", 0) == groupAt(t, ix, "base.go", "X", 1) {
		t.Fatal("fields of distinct blank members merged")
	}
}

func TestOppositeImportOrders(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go":   "package a\ntype T struct{}\n",
		"a/fwd.go": "//go:build !reverse\n\npackage a\nimport \"m/b\"\nvar _=b.T{}.M\n",
		"a/rev.go": "//go:build reverse\n\npackage a\nfunc(T) M(){}\n",
		"b/b.go":   "package b\ntype T struct{}\n",
		"b/fwd.go": "//go:build !reverse\n\npackage b\nfunc(T) M(){}\n",
		"b/rev.go": "//go:build reverse\n\npackage b\nimport \"m/a\"\nvar _=a.T{}.M\n",
	})
	if groupAt(t, ix, "a/rev.go", "M", 0) != groupAt(t, ix, "b/rev.go", "M", 0) || groupAt(t, ix, "a/fwd.go", "M", 0) != groupAt(t, ix, "b/fwd.go", "M", 0) {
		t.Fatal("variant-specific import selected the wrong method")
	}
}
