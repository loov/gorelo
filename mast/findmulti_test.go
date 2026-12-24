package mast_test

import (
	"reflect"
	"testing"

	"github.com/loov/gorelo/mast"
)

// TestFindDefsSeveral verifies that FindDefs returns one definition per
// group: same-named declarations in two packages are two results, and
// build-tag copies of one declaration are one.
func TestFindDefsSeveral(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go":         "package a\n\nfunc Helper() {}\n\ntype T struct{}\n\nfunc (T) M() {}\n\ntype U struct{}\n\nfunc (U) M() {}\n",
		"b/b_linux.go":   "package b\n\nfunc Helper() {}\n",
		"b/b_windows.go": "package b\n\nfunc Helper() {}\n",
	})
	if got := len(ix.FindDefs("Helper", "")); got != 2 {
		t.Errorf("FindDefs(Helper) = %d results, want 2", got)
	}
	if got := len(ix.FindDefs("Helper", "m/b")); got != 1 {
		t.Errorf("FindDefs(Helper, m/b) = %d results, want 1", got)
	}
	var recvs []string
	for _, d := range ix.FindDefs("M", "") {
		recvs = append(recvs, d.Recv)
	}
	if !reflect.DeepEqual(recvs, []string{"T", "U"}) {
		t.Errorf("FindDefs(M) receivers = %v, want [T U]", recvs)
	}
}

// TestFindLocalDefs covers locals of functions and methods, build-tag
// copies, and the errors for duplicate and ambiguous locals.
func TestFindLocalDefs(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a_linux.go":   "package a\n\nfunc F(w int) { _ = w }\n",
		"a/a_windows.go": "package a\n\nfunc F(w int) { _ = w }\n",
		"a/t.go": `package a

type T struct{}

func (t T) M() { v := 1; _ = v }

func D() {
	x := 1
	{
		x := 2
		_ = x
	}
	_ = x
}
`,
		"b/b.go": "package b\n\nfunc F() { w := 1; _ = w }\n",
	})
	defs, err := ix.FindLocalDefs("", "F", "w", "m/a")
	if err != nil || len(defs) != 2 {
		t.Errorf("FindLocalDefs(F, w, m/a) = %d, %v; want 2 defs", len(defs), err)
	}
	defs, err = ix.FindLocalDefs("T", "M", "v", "")
	if err != nil || len(defs) != 1 {
		t.Errorf("FindLocalDefs(T.M, v) = %d, %v; want 1 def", len(defs), err)
	}
	if defs, err := ix.FindLocalDefs("", "D", "x", ""); err == nil {
		t.Errorf("FindLocalDefs(D, x) = %d defs, want an error", len(defs))
	}
	if defs, err := ix.FindLocalDefs("", "F", "w", ""); err == nil {
		t.Errorf("FindLocalDefs(F, w) = %d defs, want an ambiguity error", len(defs))
	}
}

// TestMethodSel covers promoted method paths, pointer operands and method
// expressions.
func TestMethodSel(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a.go": `package m

type T struct{}

func (T) M() {}

type U struct{ T }

type V struct{ *U }

func F(t T, p *T, v V) {
	t.M()
	p.M()
	v.M()
	_ = T.M
	_ = (*T).M
	_ = t.M
}
`,
	})
	ids := identsIn(t, ix, "a.go", "M")
	want := []mast.MethodSel{
		{},                 // t.M()
		{PtrOperand: true}, // p.M()
		{Path: []string{"U", "T"}, PathGroups: []*mast.Group{groupAt(t, ix, "a.go", "U", 0), groupAt(t, ix, "a.go", "T", 0)}}, // v.M() through *U, then T
		{Expr: true},                   // T.M
		{Expr: true, PtrOperand: true}, // (*T).M
		{},                             // t.M
	}
	ids = ids[1:] // skip the declaration
	if len(ids) != len(want) {
		t.Fatalf("got %d M idents, want %d", len(ids), len(want))
	}
	for i, id := range ids {
		got := ix.MethodSel(id)
		if got == nil {
			t.Errorf("use %d: MethodSel = nil", i)
			continue
		}
		if !reflect.DeepEqual(*got, want[i]) {
			t.Errorf("use %d: MethodSel = %+v, want %+v", i, *got, want[i])
		}
	}
}

func TestMethodSelInconsistentPromotion(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"shared.go":    "package m\ntype T struct{}\nfunc (T) M(){}\nfunc Call(o O){o.M()}\n",
		"t_linux.go":   "package m\ntype O struct{ T }\n",
		"t_windows.go": "package m\ntype O struct{ *T }\n",
	})
	if got := ix.MethodSel(identsIn(t, ix, "shared.go", "M")[1]); got != nil {
		t.Fatalf("inconsistent promotion yielded %+v", got)
	}
}

func TestMethodSelFunctionField(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"shared.go": "package m\nfunc Call(t T){t.M()}\n",
		"a.go":      "//go:build feature\n\npackage m\ntype T struct{}\nfunc(T) M(){}\n",
		"b.go":      "//go:build !feature\n\npackage m\ntype T struct{ M func() }\n",
	})
	if got := ix.MethodSel(identsIn(t, ix, "shared.go", "M")[0]); got != nil {
		t.Errorf("method selection for a call that can also use a field: %+v", got)
	}
}
