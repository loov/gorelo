package mast_test

import "testing"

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
