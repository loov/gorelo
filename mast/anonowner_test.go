package mast_test

import "testing"

// TestAnonymousMembersAcrossPackages verifies that fields and methods of
// anonymous types reached through composite types, function results and
// interface-typed fields are one group across packages.
func TestAnonymousMembersAcrossPackages(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, a, b, ident string
	}{
		{"slice field", "type Config struct{ Items []struct{ Name string } }",
			"func F(c a.Config) string { return c.Items[0].Name }", "Name"},
		{"slice type", "type T []struct{ A int }",
			"func F(t a.T) int { return t[0].A }", "A"},
		{"array type", "type T [2]struct{ A int }",
			"func F(t a.T) int { return t[0].A }", "A"},
		{"map value", "var M map[string]struct{ A int }",
			"var X = a.M[\"\"].A", "A"},
		{"pointer var", "var V *struct{ A int }",
			"var X = a.V.A", "A"},
		{"chan var", "var C chan struct{ A int }",
			"func F() int { return (<-a.C).A }", "A"},
		{"interface field", "type T struct{ L interface{ M() } }",
			"func F(t a.T) { t.L.M() }", "M"},
		{"func result", "func F() struct{ X int } { return struct{ X int }{} }",
			"var Y = a.F().X", "X"},
		{"method result", "type T int\n\nfunc (T) F() struct{ X int } { return struct{ X int }{} }",
			"func G(t a.T) int { return t.F().X }", "X"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ix := loadModule(t, map[string]string{
				"a/a.go": "package a\n\n" + tt.a + "\n",
				"b/b.go": "package b\n\nimport \"m/a\"\n\n" + tt.b + "\n",
			})
			def := groupAt(t, ix, "a/a.go", tt.ident, 0)
			use := groupAt(t, ix, "b/b.go", tt.ident, 0)
			if def != use {
				t.Errorf("%s in b is not in the group of its definition in a", tt.ident)
			}
		})
	}
}
