package mast_test

import "testing"

// TestFieldOwnerIgnoresNamedFieldTypes verifies that a struct field keeps
// its declaring type as owner even when another struct has a field of
// that named type.
func TestFieldOwnerIgnoresNamedFieldTypes(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go":         "package a\n\ntype Config struct{ Host string }\n",
		"a/a_windows.go": "package a\n\ntype zz struct{ c Config }\n",
		"b/b.go":         "package b\n\nimport \"m/a\"\n\nfunc H(c a.Config) string { return c.Host }\n",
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
