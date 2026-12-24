package relo

import (
	"go/ast"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
)

func resolveTest(ix *mast.Index, plan *Plan, relos []Relo) ([]*resolvedRelo, error) {
	cc := compileCtx{ix: ix, plan: plan}
	return cc.resolve(relos)
}

func TestIsSamePackageDir(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	pkgDir := filepath.Join(base, "project", "pkg")

	pkg := &mast.Package{
		Name: "pkg",
		Files: []*mast.File{
			{Path: filepath.Join(pkgDir, "foo.go")},
		},
	}

	tests := []struct {
		target string
		want   bool
	}{
		{filepath.Join(pkgDir, "bar.go"), true},
		{filepath.Join(pkgDir, "sub", "baz.go"), false},
		{filepath.Join(base, "project", "other", "baz.go"), false},
	}

	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			t.Parallel()

			got := isSamePackageDir(pkg, tt.target)
			if got != tt.want {
				t.Errorf("isSamePackageDir(%q) = %v, want %v", tt.target, got, tt.want)
			}
		})
	}
}

func TestIsSamePackageDir_AbsoluteTarget(t *testing.T) {
	t.Parallel()

	pkg := &mast.Package{
		Name: "pkg",
		Files: []*mast.File{
			{Path: "/proj/pkg/existing.go"},
		},
	}

	tests := []struct {
		name   string
		target string
		want   bool
	}{
		{"same directory", "/proj/pkg/new_file.go", true},
		{"different directory", "/proj/other/new_file.go", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := isSamePackageDir(pkg, tt.target)
			if got != tt.want {
				t.Errorf("isSamePackageDir(%q) = %v, want %v", tt.target, got, tt.want)
			}
		})
	}
}

func TestIsSamePackageDir_EmptyPackage(t *testing.T) {
	t.Parallel()

	pkg := &mast.Package{Name: "pkg"}
	if isSamePackageDir(pkg, "/any/path.go") {
		t.Error("expected false for empty package")
	}
}

// TestResolve_RejectsUntrackedIdent tests that resolve returns an error
// for an ident not tracked by the index.
func TestResolve_RejectsUntrackedIdent(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\nvar X = 1\n",
	})

	// Create a fake ident not in the index.
	fakeIdent := &ast.Ident{Name: "NotInIndex"}
	plan := &Plan{}
	_, err := resolveTest(ix, plan, []Relo{{Ident: fakeIdent}})
	if !errContains(err, "not tracked") {
		t.Fatalf("expected 'not tracked' error, got: %v", err)
	}
}

// TestResolve_RejectsFieldMove tests that fields cannot be moved.
func TestResolve_RejectsFieldMove(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\ntype T struct { F int }\n",
	})

	// Find the field ident.
	fieldIdent := findIdentInIndex(ix, "F")
	if fieldIdent == nil {
		t.Fatal("field F not found")
	}

	plan := &Plan{}
	_, err := resolveTest(ix, plan, []Relo{{Ident: fieldIdent, MoveTo: filepath.Join(filepath.Dir(ix.Pkgs[0].Files[0].Path), "target.go")}})
	if !errContains(err, "cannot be moved") {
		t.Fatalf("expected 'cannot be moved' error, got: %v", err)
	}
}

// TestResolve_FieldRenameAllowed tests that fields can be renamed.
func TestResolve_FieldRenameAllowed(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\ntype T struct { F int }\n",
	})

	fieldIdent := findIdentInIndex(ix, "F")
	if fieldIdent == nil {
		t.Fatal("field F not found")
	}

	plan := &Plan{}
	resolved, err := resolveTest(ix, plan, []Relo{{Ident: fieldIdent, Rename: "G"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 1 {
		t.Fatalf("expected 1 resolved relo, got %d", len(resolved))
	}
	if resolved[0].TargetName != "G" {
		t.Errorf("expected target name G, got %q", resolved[0].TargetName)
	}
}

// TestResolve_DeduplicateByGroup tests that duplicate relos for the same
// group are deduplicated.
func TestResolve_DeduplicateByGroup(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\nvar X = 1\nfunc F() { _ = X }\n",
	})

	// Find the var X ident — there's a def and a use, both in the same group.
	varIdent := findDefIdentInIndex(ix, "X")
	if varIdent == nil {
		t.Fatal("var X not found")
	}

	plan := &Plan{}
	relos := []Relo{
		{Ident: varIdent, MoveTo: filepath.Join(filepath.Dir(ix.Pkgs[0].Files[0].Path), "target.go")},
		{Ident: varIdent, MoveTo: filepath.Join(filepath.Dir(ix.Pkgs[0].Files[0].Path), "target.go")},
	}
	resolved, err := resolveTest(ix, plan, relos)
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 1 {
		t.Errorf("expected 1 resolved relo after dedup, got %d", len(resolved))
	}
}

// TestResolve_ConstructorWarning tests that moving a type without its
// constructor generates a warning.
func TestResolve_ConstructorWarning(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\ntype Foo struct{}\n\nfunc NewFoo() *Foo { return &Foo{} }\n\ntype Bar struct{}\n\ntype Baz struct{}\n\nfunc (Baz) NewBar() {}\n",
	})
	foo := findDefIdentInIndex(ix, "Foo")
	bar := findDefIdentInIndex(ix, "Bar")
	if foo == nil || bar == nil {
		t.Fatal("types not found")
	}
	pkgDir := filepath.Dir(ix.Pkgs[0].Files[0].Path)

	tests := []struct {
		name string
		relo Relo
		want bool
	}{
		{"cross-package move", Relo{Ident: foo, MoveTo: filepath.Join(pkgDir, "sub", "target.go")}, true},
		{"same-package move", Relo{Ident: foo, MoveTo: filepath.Join(pkgDir, "target.go")}, false},
		{"rename", Relo{Ident: foo, Rename: "Qux"}, false},
		{"method named like a constructor", Relo{Ident: bar, MoveTo: filepath.Join(pkgDir, "sub", "target.go")}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			plan := &Plan{}
			if _, err := resolveTest(ix, plan, []Relo{tt.relo}); err != nil {
				t.Fatal(err)
			}
			if got := hasWarning(plan, "constructor"); got != tt.want {
				t.Errorf("constructor warning = %v, want %v: %v", got, tt.want, plan.Warnings)
			}
		})
	}
}

// TestResolve_MethodAutoSynthesis tests that moving a type automatically
// adds its methods.
func TestResolve_MethodAutoSynthesis(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\ntype T struct{}\n\nfunc (t T) M() {}\n\nfunc (t *T) N() {}\n",
	})

	typeIdent := findDefIdentInIndex(ix, "T")
	if typeIdent == nil {
		t.Fatal("type T not found")
	}

	pkgDir := filepath.Dir(ix.Pkgs[0].Files[0].Path)
	plan := &Plan{}
	resolved, err := resolveTest(ix, plan, []Relo{{
		Ident:  typeIdent,
		MoveTo: filepath.Join(pkgDir, "target.go"),
	}})
	if err != nil {
		t.Fatal(err)
	}

	// Should have T + M + N = 3 resolved relos.
	if len(resolved) != 3 {
		names := make([]string, len(resolved))
		for i, rr := range resolved {
			names[i] = rr.Group.Name
		}
		t.Errorf("expected 3 resolved relos (T + methods), got %d: %v", len(resolved), names)
	}

	// Check that methods are marked as synthesized.
	synthCount := 0
	for _, rr := range resolved {
		if rr.Synthesized {
			synthCount++
		}
	}
	if synthCount != 2 {
		t.Errorf("expected 2 synthesized methods, got %d", synthCount)
	}
}

// TestResolve_ConflictingExplicitRelos tests that two explicit relos
// for the same group that disagree produce an error.
func TestResolve_ConflictingExplicitRelos(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\nvar X = 1\n\ntype T struct{}\n\ntype U struct{}\n\nfunc F(t T) {}\n\nfunc (T) M() {}\n",
	})
	dir := filepath.Dir(ix.Pkgs[0].Files[0].Path)
	x := findDefIdentInIndex(ix, "X")
	f := findDefIdentInIndex(ix, "F")
	m := findDefIdentInIndex(ix, "M")
	if x == nil || f == nil || m == nil {
		t.Fatal("declarations not found")
	}

	tests := []struct {
		name string
		a, b Relo
	}{
		{"targets", Relo{Ident: x, MoveTo: filepath.Join(dir, "a.go")}, Relo{Ident: x, MoveTo: filepath.Join(dir, "b.go")}},
		{"attaches", Relo{Ident: f, MethodOf: "T"}, Relo{Ident: f, MethodOf: "U"}},
		{"detach", Relo{Ident: m, Detach: true}, Relo{Ident: m}},
		{"remove", Relo{Ident: x, Remove: true}, Relo{Ident: x}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := resolveTest(ix, &Plan{}, []Relo{tt.a, tt.b})
			if !errContains(err, "conflicting relos") {
				t.Fatalf("expected 'conflicting relos' error, got: %v", err)
			}
		})
	}
}

// TestResolve_InvalidRenameTarget tests that invalid Go identifiers
// are rejected as rename targets.
func TestResolve_InvalidRenameTarget(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\nvar X = 1\n",
	})

	varIdent := findDefIdentInIndex(ix, "X")
	if varIdent == nil {
		t.Fatal("var X not found")
	}

	tests := []struct {
		name   string
		rename string
	}{
		{"starts with digit", "123bad"},
		{"keyword", "func"},
		{"blank", "_"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			plan := &Plan{}
			_, err := resolveTest(ix, plan, []Relo{{Ident: varIdent, Rename: tt.rename}})
			if !errContains(err, "not a valid Go identifier") {
				t.Errorf("expected 'not a valid Go identifier' error, got: %v", err)
			}
		})
	}
}

// TestResolve_ValidRenameTarget tests that valid Go identifiers (and the
// empty string, which means no rename) are accepted as rename targets.
func TestResolve_ValidRenameTarget(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\nvar X = 1\n",
	})

	varIdent := findDefIdentInIndex(ix, "X")
	if varIdent == nil {
		t.Fatal("var X not found")
	}

	tests := []struct {
		name   string
		rename string
	}{
		{"valid", "Y"},
		{"empty", ""}, // empty means no rename
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			plan := &Plan{}
			_, err := resolveTest(ix, plan, []Relo{{Ident: varIdent, Rename: tt.rename}})
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

// TestResolve_NilIdent tests that resolve returns a clear error for nil Ident.
func TestResolve_NilIdent(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\nvar X = 1\n",
	})

	plan := &Plan{}
	_, err := resolveTest(ix, plan, []Relo{{Ident: nil}})
	if !errContains(err, "nil Ident") {
		t.Fatalf("expected 'nil Ident' error, got: %v", err)
	}
}

// TestResolve_RenameInitWarning tests that renaming an init function
// produces a warning about losing auto-execution semantics.
func TestResolve_RenameInitWarning(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\nfunc init() {}\n",
	})

	initIdent := findDefIdentInIndex(ix, "init")
	if initIdent == nil {
		t.Fatal("init not found")
	}

	plan := &Plan{}
	_, err := resolveTest(ix, plan, []Relo{{Ident: initIdent, Rename: "Setup"}})
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarning(plan, "loses automatic execution") {
		t.Errorf("expected warning about losing init semantics, got: %v", plan.Warnings)
	}
}

// TestResolve_RenameToInitWarning tests that renaming a function to "init"
// produces a warning about gaining auto-execution semantics.
func TestResolve_RenameToInitWarning(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\nfunc Setup() {}\n",
	})

	ident := findDefIdentInIndex(ix, "Setup")
	if ident == nil {
		t.Fatal("Setup not found")
	}

	plan := &Plan{}
	_, err := resolveTest(ix, plan, []Relo{{Ident: ident, Rename: "init"}})
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarning(plan, "gains automatic execution") {
		t.Errorf("expected warning about gaining init semantics, got: %v", plan.Warnings)
	}
}

// TestResolve_RenameMainWarning tests that renaming the main function in a
// main package produces a warning about losing entry-point semantics.
func TestResolve_RenameMainWarning(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package main\n\nfunc main() {}\n",
	})

	mainIdent := findDefIdentInIndex(ix, "main")
	if mainIdent == nil {
		t.Fatal("main not found")
	}

	plan := &Plan{}
	_, err := resolveTest(ix, plan, []Relo{{Ident: mainIdent, Rename: "Run"}})
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarning(plan, "entry-point") {
		t.Errorf("expected warning about entry-point semantics, got: %v", plan.Warnings)
	}
}

// TestResolve_RenameToMainWarning tests that renaming a function to "main"
// in a main package produces a warning about gaining entry-point semantics.
func TestResolve_RenameToMainWarning(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package main\n\nfunc Run() {}\n",
	})

	ident := findDefIdentInIndex(ix, "Run")
	if ident == nil {
		t.Fatal("Run not found")
	}

	plan := &Plan{}
	_, err := resolveTest(ix, plan, []Relo{{Ident: ident, Rename: "main"}})
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarning(plan, "gains entry-point") {
		t.Errorf("expected warning about gaining entry-point semantics, got: %v", plan.Warnings)
	}
}

// TestResolve_SynthesizedUnexportedMethodCrossPackage tests that synthesized
// unexported methods are moved with the type cross-package. Methods with no
// external callers stay unexported; methods called from outside the type's
// own methods are auto-exported.
func TestResolve_SynthesizedUnexportedMethodCrossPackage(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\ntype T struct{}\n\nfunc (t T) Exported() {}\n\nfunc (t T) helper() {}\n\nfunc CallHelper(v T) { v.helper() }\n",
	})

	typeIdent := findDefIdentInIndex(ix, "T")
	if typeIdent == nil {
		t.Fatal("type T not found")
	}

	// Move cross-package (different directory).
	plan := &Plan{}
	resolved, err := resolveTest(ix, plan, []Relo{{
		Ident:  typeIdent,
		MoveTo: filepath.Join(filepath.Dir(ix.Pkgs[0].Files[0].Path), "otherpkg/target.go"),
	}})
	if err != nil {
		t.Fatal(err)
	}

	// helper is called from CallHelper (a standalone func, not a sibling
	// method), so it should be auto-exported.
	found := false
	for _, rr := range resolved {
		if rr.Group.Name == "helper" {
			found = true
			if rr.TargetName != "Helper" {
				t.Errorf("unexported method 'helper' should be auto-exported to 'Helper', got %q", rr.TargetName)
			}
		}
	}
	if !found {
		t.Errorf("unexported method 'helper' should have been synthesized for cross-package move")
	}
}

// TestResolve_SynthesizedUnexportedMethodNoExternalUse tests that an
// unexported method with no callers outside the type stays unexported.
func TestResolve_SynthesizedUnexportedMethodNoExternalUse(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\ntype T struct{}\n\nfunc (t T) Exported() { t.helper() }\n\nfunc (t T) helper() {}\n",
	})

	typeIdent := findDefIdentInIndex(ix, "T")
	if typeIdent == nil {
		t.Fatal("type T not found")
	}

	plan := &Plan{}
	resolved, err := resolveTest(ix, plan, []Relo{{
		Ident:  typeIdent,
		MoveTo: filepath.Join(filepath.Dir(ix.Pkgs[0].Files[0].Path), "otherpkg/target.go"),
	}})
	if err != nil {
		t.Fatal(err)
	}

	// helper is only called from Exported (a sibling method), so it
	// should stay unexported.
	for _, rr := range resolved {
		if rr.Group.Name == "helper" {
			if rr.TargetName != "helper" {
				t.Errorf("unexported method 'helper' should stay unexported, got %q", rr.TargetName)
			}
			return
		}
	}
	t.Errorf("unexported method 'helper' should have been synthesized")
}

// TestResolve_UnexportedSamePackageMove tests that unexported declarations
// can be moved to a different file within the same package, even when the
// target path is relative (the common case from rules files).
func TestResolve_UnexportedSamePackageMove(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\nvar secret = 42\n\nfunc use() int { return secret }\n",
	})

	varIdent := findDefIdentInIndex(ix, "secret")
	if varIdent == nil {
		t.Fatal("var secret not found")
	}

	// Use a path in the same directory as the package files — simulating
	// what FromRules produces with filepath.Join(".", "target.go").
	pkgDir := filepath.Dir(ix.Pkgs[0].Files[0].Path)
	target := filepath.Join(pkgDir, "target.go")

	plan := &Plan{}
	resolved, err := resolveTest(ix, plan, []Relo{{Ident: varIdent, MoveTo: target}})
	if err != nil {
		t.Fatalf("unexported same-package move should succeed, got: %v", err)
	}
	if len(resolved) != 1 {
		t.Fatalf("expected 1 resolved relo, got %d", len(resolved))
	}
	if resolved[0].TargetName != "secret" {
		t.Errorf("name should stay unexported, got %q", resolved[0].TargetName)
	}
}

// loadTestIndex creates a temporary Go module from the given files,
// loads it with mast.Load, and returns the index.
func loadTestIndex(t *testing.T, files map[string]string) *mast.Index {
	t.Helper()

	dir := t.TempDir()

	// Write go.mod.
	modContent := "module example.com/testpkg\n\ngo 1.21\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(modContent), 0644); err != nil {
		t.Fatal(err)
	}

	// Write source files.
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	ix, err := mast.Load(&mast.Config{Dir: dir}, ".")
	if err != nil {
		t.Fatal("mast.Load:", err)
	}
	return ix
}

// findIdentInIndex finds any *ast.Ident with the given name that is tracked by the index.
func findIdentInIndex(ix *mast.Index, name string) *ast.Ident {
	for _, pkg := range ix.Pkgs {
		for _, file := range pkg.Files {
			var found *ast.Ident
			ast.Inspect(file.Syntax, func(n ast.Node) bool {
				if found != nil {
					return false
				}
				id, ok := n.(*ast.Ident)
				if !ok || id.Name != name {
					return true
				}
				if ix.Group(id) != nil {
					found = id
					return false
				}
				return true
			})
			if found != nil {
				return found
			}
		}
	}
	return nil
}

// findDefIdentInIndex finds a definition *ast.Ident by name.
func findDefIdentInIndex(ix *mast.Index, name string) *ast.Ident {
	for _, pkg := range ix.Pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Syntax.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if d.Name.Name == name {
						return d.Name
					}
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.TypeSpec:
							if s.Name.Name == name {
								return s.Name
							}
						case *ast.ValueSpec:
							for _, n := range s.Names {
								if n.Name == name {
									return n
								}
							}
						}
					}
				}
			}
		}
	}
	return nil
}

func TestCompileReusesIndex(t *testing.T) {
	t.Parallel()
	ix, _ := loadVerifyModule(t, map[string]string{
		"a.go": "package p\ntype T int\nfunc (t T) F() {}\nfunc G(t T) {}\n",
	})
	relos := []Relo{
		{Ident: ix.FindFieldDef("T", "F", ""), Detach: true},
		{Ident: ix.FindDef("G", ""), MethodOf: "T", Rename: "H"},
	}
	for i := range 2 {
		if _, err := Compile(ix, relos, nil, nil); err != nil {
			t.Fatalf("compile %d: %v", i+1, err)
		}
	}
}

// Compile validates what the CLI validates, since callers can build
// Relos without going through rules.
func TestCompileRejectsInvalidRelos(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a.go": "package p\ntype T int\nfunc (t T) F() {}\nfunc G(t T) {}\n",
	})
	g := ix.FindDef("G", "")
	f := ix.FindFieldDef("T", "F", "")
	tests := []struct {
		name string
		relo Relo
		want string
	}{
		{"non-go destination", Relo{Ident: g, MoveTo: filepath.Join(dir, "b.txt")}, "not a .go file"},
		{"remove and move", Relo{Ident: g, Remove: true, MoveTo: filepath.Join(dir, "b.go")}, "cannot both be removed"},
		{"remove and rename", Relo{Ident: g, Remove: true, Rename: "H"}, "cannot both be removed"},
		{"remove and attach", Relo{Ident: g, Remove: true, MethodOf: "T"}, "cannot both be removed"},
		{"remove and detach", Relo{Ident: f, Remove: true, Detach: true}, "cannot both be removed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Compile(ix, []Relo{tt.relo}, nil, &Options{NoVerify: true})
			if !errContains(err, tt.want) {
				t.Errorf("Compile error = %v, want one containing %q", err, tt.want)
			}
		})
	}
}

// Without a go.mod there is no import path to qualify references to a
// declaration moved to another package.
func TestCompileRejectsUnknownImportPath(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a.go": "package p\nfunc G() {}\nfunc H() { G() }\n",
	})
	if err := os.Remove(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	relos := []Relo{{Ident: ix.FindDef("G", ""), MoveTo: filepath.Join(dir, "sub", "b.go")}}
	_, err := Compile(ix, relos, nil, &Options{NoVerify: true})
	if !errContains(err, "cannot determine import path") {
		t.Errorf("Compile error = %v, want one about the import path", err)
	}
}

// Detach and attach change whether a declaration is func init or main
// just as a rename does.
func TestResolve_DetachAttachInitMainWarnings(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package main\n\ntype T struct{}\n\nfunc (T) init() {}\n\nfunc main() {}\n",
	})
	method := findDefIdentInIndex(ix, "init")
	mainFn := findDefIdentInIndex(ix, "main")
	if method == nil || mainFn == nil {
		t.Fatal("declarations not found")
	}
	tests := []struct {
		name string
		relo Relo
		want string
	}{
		{"detach init method", Relo{Ident: method, Detach: true}, "detaching \"init\" to init gains automatic execution"},
		{"attach main", Relo{Ident: mainFn, MethodOf: "T", Rename: "Run"}, "attaching main function in main package loses entry-point"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			plan := &Plan{}
			if _, err := resolveTest(ix, plan, []Relo{tt.relo}); err != nil {
				t.Fatal(err)
			}
			if !hasWarning(plan, tt.want) {
				t.Errorf("expected warning %q, got: %v", tt.want, plan.Warnings)
			}
		})
	}
}

func TestConstructorDestination(t *testing.T) {
	t.Parallel()
	ix := loadTestIndex(t, map[string]string{
		"t.go": "package p\ntype T int\nfunc NewT() T {return 1}\n",
	})
	dir := filepath.Dir(ix.Pkgs[0].Files[0].Path)
	dst := filepath.Join(dir, "sub", "t.go")
	for _, tc := range []struct {
		to   string
		warn bool
	}{
		{"", true},
		{filepath.Join(dir, "ctor.go"), true},
		{filepath.Join(dir, "elsewhere", "ctor.go"), true},
		{filepath.Join(dir, "sub", "ctor.go"), false},
	} {
		plan := &Plan{}
		_, err := resolveTest(ix, plan, []Relo{
			{Ident: findDefIdentInIndex(ix, "T"), MoveTo: dst},
			{Ident: findDefIdentInIndex(ix, "NewT"), Rename: "MakeT", MoveTo: tc.to},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := hasWarning(plan, "constructor"); got != tc.warn {
			t.Errorf("constructor to %q: warning = %v, want %v", tc.to, got, tc.warn)
		}
	}
}

func TestSharedMethodFollowsAllVariants(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a/yes.go":    "//go:build feature\n\npackage a\ntype Shared struct{}\n",
		"a/no.go":     "//go:build !feature\n\npackage a\ntype Shared struct{}\n",
		"a/common.go": "package a\nfunc (Shared) Hello(){}\n",
	})
	var moves []Relo
	for _, file := range []string{"yes.go", "no.go"} {
		f := ix.FilesByPath[filepath.Join(dir, "a", file)]
		moves = append(moves, Relo{Ident: findIdentByName(f.Syntax, "Shared"), MoveTo: filepath.Join(dir, "b", file)})
	}
	plan, err := Compile(ix, moves, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, edit := range plan.Edits {
		if edit.Path == filepath.Join(dir, "b", "common.go") && strings.Contains(edit.Content, "func (Shared) Hello()") && !strings.Contains(edit.Content, "go:build") {
			return
		}
	}
	t.Fatal("missing unconditional method in b/common.go")
}

func TestSameModuleThroughSymlink(t *testing.T) {
	t.Parallel()
	_, dir := loadVerifyModule(t, map[string]string{"a/a.go": "package a\nfunc F(){}\n"})
	src := filepath.Join(dir, "a", "a.go")
	for _, tt := range []struct {
		name, target string
		outside      bool
	}{
		{"inside", filepath.Dir(src), false},
		{"outside", t.TempDir(), true},
	} {
		link := filepath.Join(dir, tt.name)
		if err := os.Symlink(tt.target, link); err != nil {
			t.Skip("symlinks not supported:", err)
		}
		err := checkSameModule(src, filepath.Join(link, "new", "b.go"))
		if (err != nil) != tt.outside {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

func TestMainWarningUsesFinalPackage(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, src, dst, want string }{
		{"move out", "main", "lib", "loses entry-point"},
		{"move in", "lib", "main", "gains entry-point"},
		{"remove", "main", "", "loses entry-point"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{"a/a.go": "package " + tt.src + "\nfunc main(){}\nfunc Stay(){}\n"}
			if tt.dst != "" {
				files["b/b.go"] = "package " + tt.dst + "\nfunc Other(){}\n"
			}
			ix, dir := loadVerifyModule(t, files)
			r := Relo{Ident: findDefIdentInIndex(ix, "main")}
			if tt.dst == "" {
				r.Remove = true
			} else {
				r.MoveTo = filepath.Join(dir, "b", "new.go")
			}
			plan, err := Compile(ix, []Relo{r}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !hasWarning(plan, tt.want) {
				t.Errorf("want warning %q, got %v", tt.want, plan.Warnings)
			}
		})
	}
}

func TestMixedBuiltinRename(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"a_windows.go", "a_test.go"} {
		ix, dir := loadVerifyModule(t, map[string]string{
			"go.mod":  "module example.com/m\n\ngo 1.27\n",
			"base.go": "package a\nvar _=min(1,2)\n",
			path:      "package a\nfunc min(a,b int)int{return a}\n",
		})
		f := ix.FilesByPath[filepath.Join(dir, path)]
		_, err := Compile(ix, []Relo{{Ident: findIdentByName(f.Syntax, "min"), Rename: "least"}}, nil, &Options{NoVerify: true})
		if !errContains(err, "predeclared") {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestRemoveReceiverVariants(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a_linux.go":   "package a\ntype T struct{}\n",
		"a_windows.go": "package a\ntype T struct{}\n",
		"shared.go":    "package a\nfunc(T) M(){}\nfunc Stay(){}\n",
	})
	var rs []Relo
	for _, p := range []string{"a_linux.go", "a_windows.go"} {
		f := ix.FilesByPath[filepath.Join(dir, p)]
		rs = append(rs, Relo{Ident: findIdentByName(f.Syntax, "T"), Remove: true})
	}
	if _, err := Compile(ix, rs[:1], nil, &Options{NoVerify: true}); err == nil {
		t.Error("one variant must not remove the shared method")
	}
	plan, err := Compile(ix, rs, nil, &Options{NoVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Edits) != 3 {
		t.Fatalf("expected shared method to be removed: %+v", plan.Edits)
	}
}

func TestRemoveTypeRenameMethod(t *testing.T) {
	t.Parallel()
	ix, _ := loadVerifyModule(t, map[string]string{"a.go": "package a\ntype T int\nfunc(T) M(){}\n"})
	a := Relo{Ident: findDefIdentInIndex(ix, "T"), Remove: true}
	b := Relo{Ident: findDefIdentInIndex(ix, "M"), Rename: "N"}
	for _, rs := range [][]Relo{{a, b}, {b, a}} {
		if _, err := Compile(ix, rs, nil, nil); !errContains(err, "removed") {
			t.Errorf("got %v", err)
		}
	}
}

func TestMovePrivateVariantWithCaller(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a_linux.go":   "package a\nfunc f(){}\nfunc L(){f()}\n",
		"a/a_windows.go": "package a\nfunc f(){}\nfunc W(){f()}\n",
	})
	f := ix.FilesByPath[filepath.Join(dir, "a", "a_linux.go")]
	target := filepath.Join(dir, "b", "b_linux.go")
	rs := []Relo{{Ident: findIdentByName(f.Syntax, "f"), MoveTo: target}, {Ident: findIdentByName(f.Syntax, "L"), MoveTo: target}}
	if _, err := Compile(ix, rs, nil, nil); err != nil {
		t.Fatal(err)
	}
}
