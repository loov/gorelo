package relo

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/loov/gorelo/internal/buildtags"
	"github.com/loov/gorelo/mast"
)

func TestConstraintsMayOverlap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		a, b string
		want bool
	}{
		// Empty = always active.
		{"", "", true},
		{"", "linux", true},
		{"linux", "", true},

		// Same constraint.
		{"linux", "linux", true},

		// Negation pairs.
		{"linux", "!linux", false},
		{"!linux", "linux", false},

		// Exclusive OS tags.
		{"linux", "darwin", false},
		{"windows", "linux", false},
		{"freebsd", "openbsd", false},

		// Exclusive arch tags.
		{"amd64", "arm64", false},
		{"386", "wasm", false},

		// Non-exclusive tags.
		{"cgo", "race", true},

		// Compound constraints.
		{"linux && amd64", "darwin", false},
		{"(linux || darwin)", "windows", false},

		// OS vs arch — not mutually exclusive categories.
		{"linux", "amd64", true},

		// Negated tags from exclusive sets may still overlap.
		// !linux and !darwin are both true on FreeBSD → overlap.
		{"!linux", "!darwin", true},
		// !linux and darwin → darwin implies !linux → overlap.
		{"!linux", "darwin", true},
		{"darwin", "!linux", true},

		// ios implies darwin, android implies linux → not exclusive.
		{"ios", "darwin", true},
		{"darwin", "ios", true},
		{"android", "linux", true},
		{"linux", "android", true},
		{"illumos", "solaris", true},
		{"solaris", "illumos", true},
		// ios and android are still exclusive (different OS families).
		{"ios", "android", false},
		// ios and linux are exclusive (ios implies darwin, not linux).
		{"ios", "linux", false},
		// android and darwin are exclusive (android implies linux, not darwin).
		{"android", "darwin", false},

		// unix covers the Unix-like OS tags only.
		{"unix", "windows", false},
		{"plan9", "unix", false},
		{"unix", "linux", true},
		{"darwin", "unix", true},
	}
	for _, tt := range tests {
		t.Run(tt.a+"_vs_"+tt.b, func(t *testing.T) {
			t.Parallel()

			got := buildtags.Overlap(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("buildtags.Overlap(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestHasDirective(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		src       string
		directive string
		ident     string // name of the moved definition; empty checks the whole decl
		want      bool
	}{
		{
			name: "embed on var",
			src: `package p

//go:embed file.txt
var content string
`,
			directive: "go:embed",
			want:      true,
		},
		{
			name: "generate on func",
			src: `package p

//go:generate mockgen -source=foo.go
func Foo() {}
`,
			directive: "go:generate",
			want:      true,
		},
		{
			name: "no directive",
			src: `package p

// Regular comment.
func Bar() {}
`,
			directive: "go:embed",
			want:      false,
		},
		{
			name: "directive in doc comment",
			src: `package p

// Foo does things.
//go:generate echo hello
func Foo() {}
`,
			directive: "go:generate",
			want:      true,
		},
		{
			name: "embed on sibling spec",
			src: `package p

var (
	//go:embed a.txt
	A string
	B int
)
`,
			directive: "go:embed",
			ident:     "B",
			want:      false,
		},
		{
			name: "embed on moved spec",
			src: `package p

var (
	//go:embed a.txt
	A string
	B int
)
`,
			directive: "go:embed",
			ident:     "A",
			want:      true,
		},
		{
			name: "directive in function body",
			src: `package p

func Foo() {
	//go:generate echo hello
}
`,
			directive: "go:generate",
			ident:     "Foo",
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			file, _ := parseSource(t, tt.src)
			decl := firstNonImportDecl(t, file)
			var def *ast.Ident
			for _, id := range topLevelDefIdents(decl) {
				if tt.ident == "" || id.Name == tt.ident {
					def = id
					break
				}
			}
			got := declDirective(decl, def, tt.directive)
			if got != tt.want {
				t.Errorf("declDirective(%q) = %v, want %v", tt.directive, got, tt.want)
			}
		})
	}
}

// firstNonImportDecl returns the first declaration in file that is not
// an import block, failing the test if there is none.
func firstNonImportDecl(t *testing.T, file *ast.File) ast.Decl {
	t.Helper()
	for _, decl := range file.Decls {
		if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
			continue
		}
		return decl
	}
	t.Fatal("no declaration found")
	return nil
}

func TestCheckConstraints(t *testing.T) {
	t.Parallel()

	pkg := &mast.Package{Name: "p", Path: "example.com/p"}
	grp := &mast.Group{Name: "F"}
	relo := func(path, tag, target string) *resolvedRelo {
		return &resolvedRelo{Group: grp, TargetFile: target, File: &mast.File{Path: path, BuildTag: tag, Pkg: pkg}}
	}
	const target = "/tmp/target.go"
	tests := []struct {
		name    string
		relos   []*resolvedRelo
		wantErr string
	}{
		{"mixed", []*resolvedRelo{relo("/tmp/a.go", "linux", target), relo("/tmp/b.go", "darwin", target)},
			`cannot move "F" from "a.go" (build constraint "linux") into "target.go" (build constraint "")`},
		{"tagged and untagged", []*resolvedRelo{relo("/tmp/a.go", "linux", target), relo("/tmp/b.go", "", target)},
			`cannot move "F" from "a.go" (build constraint "linux") into "target.go" (build constraint "")`},
		{"same", []*resolvedRelo{relo("/tmp/a.go", "linux", target), relo("/tmp/b.go", "linux", target)}, ""},
		{"unconstrained", []*resolvedRelo{relo("/tmp/a.go", "", target), relo("/tmp/b.go", "", target)}, ""},
		{"into test file", []*resolvedRelo{relo("/tmp/a.go", "", "/tmp/a_test.go")},
			`cannot move "F" from "a.go" into test file "a_test.go"`},
		{"test into test file", []*resolvedRelo{relo("/tmp/a_test.go", "", "/tmp/b_test.go")}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, rr := range tt.relos {
				initResolvedDirs(rr)
			}
			err := checkConstraints(&compileCtx{ix: &mast.Index{FilesByPath: map[string]*mast.File{}}, resolved: tt.relos, plan: &Plan{}})
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tt.wantErr {
				t.Errorf("got error %q, want %q", got, tt.wantErr)
			}
		})
	}
}

func testResolvedRelo(grp *mast.Group, targetFile, targetName string, file *mast.File) *resolvedRelo {
	fakeIdent := ast.NewIdent(grp.Name)
	return &resolvedRelo{
		Group:      grp,
		DefIdent:   &mast.Ident{Ident: fakeIdent, Kind: mast.IdentDef, File: file},
		TargetFile: targetFile,
		TargetName: targetName,
		File:       file,
	}
}

func TestDetectConflicts_InterReloCollision(t *testing.T) {
	t.Parallel()

	// Two relos with the same TargetName going to the same directory
	// from different groups should produce an error.
	grpA := &mast.Group{Name: "Foo", Kind: mast.ObjectTypeName, Pkg: "example.com/a"}
	grpB := &mast.Group{Name: "Bar", Kind: mast.ObjectTypeName, Pkg: "example.com/b"}

	emptyFile := &ast.File{Name: ast.NewIdent("p")}
	ix := &mast.Index{Fset: token.NewFileSet()}
	plan := &Plan{}

	fileA := &mast.File{Path: "/tmp/a/a.go", Syntax: emptyFile, Pkg: &mast.Package{Path: "example.com/a"}}
	fileB := &mast.File{Path: "/tmp/b/b.go", Syntax: emptyFile, Pkg: &mast.Package{Path: "example.com/b"}}

	resolved := []*resolvedRelo{
		testResolvedRelo(grpA, "/tmp/target/target.go", "Foo", fileA),
		testResolvedRelo(grpB, "/tmp/target/other.go", "Foo", fileB),
	}

	err := detectConflicts(&compileCtx{ix: ix, resolved: resolved, plan: plan})
	if !errContains(err, "name collision") {
		t.Fatalf("expected 'name collision' error for inter-relo collision, got: %v", err)
	}
}

func TestDetectConflicts_InterReloCollision_NonOverlappingConstraints(t *testing.T) {
	t.Parallel()

	// Two relos with the same TargetName but non-overlapping build constraints
	// should NOT produce an error.
	grpA := &mast.Group{Name: "Foo", Kind: mast.ObjectTypeName, Pkg: "example.com/a"}
	grpB := &mast.Group{Name: "Bar", Kind: mast.ObjectTypeName, Pkg: "example.com/b"}

	emptyFile := &ast.File{Name: ast.NewIdent("p")}
	ix := &mast.Index{Fset: token.NewFileSet()}
	plan := &Plan{}

	fileA := &mast.File{Path: "/tmp/a/a.go", BuildTag: "linux", Syntax: emptyFile, Pkg: &mast.Package{Path: "example.com/a"}}
	fileB := &mast.File{Path: "/tmp/b/b.go", BuildTag: "darwin", Syntax: emptyFile, Pkg: &mast.Package{Path: "example.com/b"}}

	resolved := []*resolvedRelo{
		testResolvedRelo(grpA, "/tmp/target/target.go", "Foo", fileA),
		testResolvedRelo(grpB, "/tmp/target/other.go", "Foo", fileB),
	}

	err := detectConflicts(&compileCtx{ix: ix, resolved: resolved, plan: plan})
	if err != nil {
		t.Fatalf("expected no error for non-overlapping constraints, got: %v", err)
	}
}

func TestFindPkgForDir(t *testing.T) {
	t.Parallel()

	// A target file that does not exist yet still belongs to the
	// package found by its directory.

	ix := &mast.Index{Fset: token.NewFileSet()}

	targetSyntax := &ast.File{
		Name:    ast.NewIdent("target"),
		Imports: []*ast.ImportSpec{{Path: &ast.BasicLit{Kind: token.STRING, Value: `"example.com/src"`}}},
	}
	targetPkg := &mast.Package{
		Name:  "target",
		Path:  "example.com/target",
		Files: []*mast.File{{Path: filepath.FromSlash("/proj/target/existing.go"), Syntax: targetSyntax}},
	}
	targetPkg.Files[0].Pkg = targetPkg

	srcSyntax := &ast.File{Name: ast.NewIdent("src")}
	srcPkg := &mast.Package{
		Name:  "src",
		Path:  "example.com/src",
		Files: []*mast.File{{Path: filepath.FromSlash("/proj/src/src.go"), Syntax: srcSyntax}},
	}
	srcPkg.Files[0].Pkg = srcPkg

	ix.Pkgs = []*mast.Package{targetPkg, srcPkg}

	// Verify findPkgForDir finds the package by directory.
	found := findPkgForDir(ix, filepath.FromSlash("/proj/target"))
	if found != targetPkg {
		t.Fatalf("findPkgForDir did not find target package")
	}

	// Verify it returns nil for unknown dirs.
	if findPkgForDir(ix, filepath.FromSlash("/proj/unknown")) != nil {
		t.Fatalf("findPkgForDir should return nil for unknown dir")
	}
}

// TestCompile_DeterministicDiagnostics checks that collision errors and
// constructor warnings do not depend on map iteration order.
func TestCompile_DeterministicDiagnostics(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"p.go": `package testpkg

type T1 struct{}
type T2 struct{}
type T3 struct{}

func NewT1() T1 { return T1{} }
func NewT2() T2 { return T2{} }
func NewT3() T3 { return T3{} }

func A() {}
func B() {}
func C() {}
func D() {}
func E() {}
func F() {}
`,
	})
	dir := filepath.Dir(ix.Pkgs[0].Files[0].Path)
	def := func(name string) *ast.Ident {
		id := findDefIdentInIndex(ix, name)
		if id == nil {
			t.Fatalf("%s not found", name)
		}
		return id
	}

	var warnings []string
	for i := range 20 {
		plan, err := Compile(ix, []Relo{
			{Ident: def("T1"), MoveTo: filepath.Join(dir, "t.go")},
			{Ident: def("T2"), MoveTo: filepath.Join(dir, "t.go")},
			{Ident: def("T3"), MoveTo: filepath.Join(dir, "t.go")},
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, w := range plan.Warnings {
			got = append(got, w.Message)
		}
		if i == 0 {
			warnings = got
		} else if !slices.Equal(got, warnings) {
			t.Fatalf("warnings differ between runs:\n%q\n%q", warnings, got)
		}
	}

	var firstErr string
	for i := range 20 {
		_, err := Compile(ix, []Relo{
			{Ident: def("A"), Rename: "X", MoveTo: filepath.Join(dir, "x", "a.go")},
			{Ident: def("B"), Rename: "X", MoveTo: filepath.Join(dir, "x", "b.go")},
			{Ident: def("C"), Rename: "Y", MoveTo: filepath.Join(dir, "y", "c.go")},
			{Ident: def("D"), Rename: "Y", MoveTo: filepath.Join(dir, "y", "d.go")},
			{Ident: def("E"), Rename: "Z", MoveTo: filepath.Join(dir, "z", "e.go")},
			{Ident: def("F"), Rename: "Z", MoveTo: filepath.Join(dir, "z", "f.go")},
		}, nil, nil)
		if err == nil {
			t.Fatal("expected name collision")
		}
		if i == 0 {
			firstErr = err.Error()
		} else if err.Error() != firstErr {
			t.Fatalf("errors differ between runs:\n%s\n%s", firstErr, err)
		}
	}
}

func TestLocalScopes(t *testing.T) {
	t.Parallel()

	// Each "x" marked IN is in scope of a local x; OUT is not.
	src := `package p

func F(a int) {
	_ = x // OUT
	for x := 0; x < 1; x++ {
		_ = x // IN
	}
	_ = x // OUT
	for _, x := range []int{x /* OUT */} {
		_ = x // IN
	}
	switch x := any(x /* OUT */).(type) {
	case x /* OUT */:
		_ = x // IN
	case int:
		_ = x // IN
	}
	switch x := 0; v := any(x /* IN */).(type) {
	default:
		_, _ = v, x // IN
	}
	func(x int) {
		_ = x // IN
	}(0)
	{
		var x = x // OUT
		_ = x     // IN
	}
	_ = x // OUT
}

func G(x int) { _ = x /* IN */ }
`
	file, fset := parseSource(t, src)
	ranges := localScopes(file, "x", nil)
	inScope := func(pos token.Pos) bool {
		for _, r := range ranges {
			if pos >= r.start && pos < r.end {
				return true
			}
		}
		return false
	}

	lines := strings.Split(src, "\n")
	checked := 0
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || id.Name != "x" {
			return true
		}
		p := fset.Position(id.Pos())
		rest := lines[p.Line-1][p.Column-1:]
		var want bool
		switch {
		case strings.HasPrefix(rest, "x /* OUT */"), strings.HasPrefix(rest, "x // OUT"):
			want = false
		case strings.HasPrefix(rest, "x /* IN */"), strings.HasPrefix(rest, "x // IN"), strings.HasPrefix(rest, "x     // IN"):
			want = true
		default:
			return true
		}
		checked++
		if got := inScope(id.Pos()); got != want {
			t.Errorf("line %d: in scope = %v, want %v", p.Line, got, want)
		}
		return true
	})
	if checked != 16 {
		t.Errorf("checked %d marked idents, want 16", checked)
	}
}

func TestCheckImportCycles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/m\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := FileEdit{Path: filepath.Join(dir, "a", "a.go"), Content: "package a\n\nimport _ \"example.com/m/b\"\n"}
	b := FileEdit{Path: filepath.Join(dir, "b", "b.go"), Content: "package b\n\nimport _ \"example.com/m/a\"\n"}
	linux, windows := a, b
	linux.Path = filepath.Join(dir, "a", "a_linux.go")
	windows.Path = filepath.Join(dir, "b", "b_windows.go")
	debug, release := a, b
	debug.Content = "//go:build debug && !race\n\n" + a.Content
	release.Content = "//go:build !debug\n\n" + b.Content
	at, bt := a, b
	at.Path = filepath.Join(dir, "a", "a_test.go")
	bt.Path = filepath.Join(dir, "b", "b_test.go")
	broken := FileEdit{Path: filepath.Join(dir, "c", "c.go"), Content: "package c\n\nimport (\n"}

	tests := []struct {
		name    string
		edits   []FileEdit
		wantErr string
	}{
		{"no cycle", []FileEdit{a}, ""},
		{"separate platforms", []FileEdit{linux, windows}, ""},
		{"separate tags", []FileEdit{debug, release}, ""},
		{"separate tests", []FileEdit{at, bt}, ""},
		{"one platform", []FileEdit{linux, b}, "import cycle not allowed"},
		{"in-package test", []FileEdit{at, b}, "import cycle not allowed"},
		{"cycle", []FileEdit{a, b}, "import cycle not allowed: example.com/m/a -> example.com/m/b -> example.com/m/a"},
		{"unparsable edit", []FileEdit{a, broken}, "planned edit does not parse"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cc := &compileCtx{
				ix:              &mast.Index{FilesByPath: map[string]*mast.File{}},
				plan:            &Plan{Edits: tt.edits},
				importPathCache: map[string]string{},
				pkgByDir:        map[string]*mast.Package{},
			}
			err := checkImportCycles(cc)
			got := ""
			if err != nil {
				got = err.Error()
			}
			if tt.wantErr == "" && got != "" || !strings.Contains(got, tt.wantErr) {
				t.Errorf("got error %q, want %q", got, tt.wantErr)
			}
		})
	}
}

func TestEnclosingMemberList(t *testing.T) {
	t.Parallel()

	file, _ := parseSource(t, `package p

type T struct{ A int }

type I interface{ M() }

func f() {
	type T struct{ X int }
	_ = T{}
}
`)
	tests := []struct {
		field    string
		wantName string
		isStruct bool
	}{
		{"A", "T", true},
		{"M", "I", false},
		{"X", "", true}, // a local T is not the package-level T
	}
	for _, tt := range tests {
		var ident *ast.Ident
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == tt.field {
				ident = id
			}
			return ident == nil
		})
		name, list, isStruct := enclosingMemberList(file, ident)
		if name != tt.wantName || list == nil || isStruct != tt.isStruct {
			t.Errorf("%s: got (%q, %v, %v), want (%q, non-nil, %v)", tt.field, name, list != nil, isStruct, tt.wantName, tt.isStruct)
		}
	}
}

func TestDetachShadowsBuiltin(t *testing.T) {
	t.Parallel()
	ix := loadTestIndex(t, map[string]string{
		"t.go": `package p
type T []int
func (t T) len() int { return 42 }
func Count(t T) int { return len(t) }
`,
	})
	_, err := Compile(ix, []Relo{{Ident: findDefIdentInIndex(ix, "len"), Detach: true}}, nil, nil)
	if !errContains(err, "would shadow the predeclared") {
		t.Fatalf("detach len: got %v, want builtin collision", err)
	}
}

func TestFinalNameInExternalTestPackage(t *testing.T) {
	t.Parallel()
	ix := loadTestIndex(t, map[string]string{
		"p.go":      "package p\nfunc A() {}\n",
		"p_test.go": "package p_test\nfunc B() {}\n",
	})
	_, err := Compile(ix, []Relo{
		{Ident: findDefIdentInIndex(ix, "A"), Rename: "C"},
		{Ident: findDefIdentInIndex(ix, "B"), Rename: "C"},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestFinalMethodNameFreed(t *testing.T) {
	t.Parallel()
	ix := loadTestIndex(t, map[string]string{
		"t.go": "package p\ntype T int\nfunc (T) Old() {}\nfunc (T) New() {}\n",
	})
	old := findDefIdentInIndex(ix, "Old")
	for _, vacate := range []Relo{{Ident: old, Remove: true}, {Ident: old, Detach: true}} {
		_, err := Compile(ix, []Relo{
			vacate,
			{Ident: findDefIdentInIndex(ix, "New"), Rename: "Old"},
		}, nil, nil)
		if err != nil {
			t.Errorf("detach=%v: %v", vacate.Detach, err)
		}
	}
}

func TestFinalNameAfterAttach(t *testing.T) {
	t.Parallel()
	ix := loadTestIndex(t, map[string]string{
		"t.go": "package p\ntype T int\nfunc F(t T) {}\nfunc G() {}\n",
	})
	_, err := Compile(ix, []Relo{
		{Ident: findDefIdentInIndex(ix, "F"), MethodOf: "T", Rename: "M"},
		{Ident: findDefIdentInIndex(ix, "G"), Rename: "M"},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestInterfaceRenamePromotedMethod(t *testing.T) {
	t.Parallel()
	for _, decl := range []string{
		"type T struct{ U }; func (T) M() {}; type U int; func (U) N() {}",
		"type T struct{ *U; V }; type U int; func (U) N() {}; type V int; func (V) M() {}",
	} {
		ix := loadTestIndex(t, map[string]string{
			"t.go": "package p\ntype I interface{ M(); N() }\n" + decl + "\nfunc F(t T) bool { _,ok := any(t).(I); return ok }\n",
		})
		rename := Relo{Ident: findIdentInIndex(ix, "M"), Rename: "Changed"}
		if _, err := Compile(ix, []Relo{rename}, nil, nil); !errContains(err, "implementing types: example.com/testpkg.T") {
			t.Errorf("%s: got %v, want missed implementation", decl, err)
		}
		impl := Relo{Ident: findDefIdentInIndex(ix, "M"), Rename: "Changed"}
		if _, err := Compile(ix, []Relo{rename, impl}, nil, nil); err != nil {
			t.Errorf("%s: renaming together: %v", decl, err)
		}
	}
}

func TestImportCycleIgnoresRemovedDecl(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"q/d.go": "package q\nimport \"example.com/m/r\"\nfunc Discard(){r.B()}\n",
		"q/q.go": "package q\nfunc Keep(){}\nfunc Move(){ Keep() }\n",
		"r/r.go": "package r\nfunc B(){}\n",
	})
	_, err := Compile(ix, []Relo{
		{Ident: findDefIdentInIndex(ix, "Discard"), Remove: true},
		{Ident: findDefIdentInIndex(ix, "Move"), MoveTo: filepath.Join(dir, "r", "r.go")},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestFileScopeClashesIgnoreOutgoingUses(t *testing.T) {
	t.Parallel()
	for name, src := range map[string]string{
		"len": "package m\nfunc Move(xs []int)int{return len(xs)}\n",
		"fmt": "package m\nimport \"fmt\"\nfunc Move(){fmt.Println(1)}\n",
	} {
		t.Run(name, func(t *testing.T) {
			ix, dir := loadVerifyModule(t, map[string]string{
				"src.go":  src,
				"stay.go": "package m\nfunc Stay(){}\n",
			})
			_, err := Compile(ix, []Relo{
				{Ident: findDefIdentInIndex(ix, "Stay"), Rename: name},
				{Ident: findDefIdentInIndex(ix, "Move"), MoveTo: filepath.Join(dir, "r", "r.go")},
			}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDisjointNameClashes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, other string }{
		{"fmt", "import \"fmt\"\nvar _=fmt.Sprint"},
		{"len", "var _=len(\"\")"},
	} {
		ix, _ := loadVerifyModule(t, map[string]string{
			"a_linux.go":   "package a\nfunc Size(){}\n",
			"b_windows.go": "package a\n" + tc.other + "\n",
		})
		if _, err := Compile(ix, []Relo{{Ident: findDefIdentInIndex(ix, "Size"), Rename: tc.name}}, nil, nil); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a_linux.go":   "package a\nfunc Size(){_=len(\"\")}\n",
		"b/b_windows.go": "package b\nvar len int\n",
	})
	if _, err := Compile(ix, []Relo{{Ident: findDefIdentInIndex(ix, "Size"), MoveTo: filepath.Join(dir, "b", "s_linux.go")}}, nil, nil); err != nil {
		t.Error(err)
	}
}

func TestDotImportFreedName(t *testing.T) {
	t.Parallel()
	ix, _ := loadVerifyModule(t, map[string]string{
		"a/a.go": "package a\nfunc Foo(){}\n",
		"b/b.go": "package b\nimport . \"example.com/m/a\"\nfunc Bar(){Foo()}\n",
	})
	_, err := Compile(ix, []Relo{{Ident: findDefIdentInIndex(ix, "Foo"), Rename: "Bar"}, {Ident: findDefIdentInIndex(ix, "Bar"), Rename: "Baz"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
}

// Simulate looking up one reference per moved declaration in a package
// with an equal number of existing names.
func BenchmarkFinalPackageLookups(b *testing.B) {
	for _, n := range []int{100, 1000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			fset := token.NewFileSet()
			ix := &mast.Index{Fset: fset, FilesByPath: map[string]*mast.File{}}
			for i := range n {
				path := filepath.Join("pkg", fmt.Sprintf("f%d.go", i))
				f, err := parser.ParseFile(fset, path, fmt.Sprintf("package p; var N%d int", i), 0)
				if err != nil {
					b.Fatal(err)
				}
				ix.FilesByPath[path] = &mast.File{Syntax: f, Path: path}
			}
			b.ReportAllocs()
			for b.Loop() {
				cc := compileCtx{ix: ix}
				for range n {
					if cc.finalPackageDecl("pkg", "p", "N0", "") == nil {
						b.Fatal("missing declaration")
					}
				}
			}
		})
	}
}

func TestInitOrderingWithWholeFile(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{"a.go": "package p\nfunc init(){}\n", "z.go": "package p\nfunc init(){}\n"})
	for _, tc := range []struct {
		whole, part string
		warn        bool
	}{{"z.go", "a.go", true}, {"a.go", "z.go", false}} {
		src := ix.FilesByPath[filepath.Join(dir, tc.part)]
		to := filepath.Join(dir, "out.go")
		plan, err := Compile(ix, []Relo{{Ident: findIdentByName(src.Syntax, "init"), MoveTo: to}}, []FileMove{{From: filepath.Join(dir, tc.whole), To: to}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if hasWarning(plan, "execution order") != tc.warn {
			t.Errorf("%s first: %v", tc.whole, plan.Warnings)
		}
	}
}

func TestPrivateFieldFollowsOwner(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go": "package a\ntype T struct{ X int }\nfunc Use(t T) int {return t.X}\n",
	})
	rs := []Relo{
		{Ident: ix.FindFieldDef("T", "X", ""), Rename: "x"},
		{Ident: ix.FindDef("T", ""), MoveTo: filepath.Join(dir, "b", "t.go")},
		{Ident: ix.FindDef("Use", ""), MoveTo: filepath.Join(dir, "b", "use.go")},
	}
	if _, err := Compile(ix, rs, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Compile(ix, rs[:2], nil, &Options{NoVerify: true}); !errContains(err, "outside its package") {
		t.Fatalf("got %v", err)
	}
}

func TestAttachPromotedTarget(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go": "package a\nimport \"example.com/m/b\"\nfunc Start(t b.T) {}\n",
		"b/b.go": "package b\ntype U int\nfunc (U) M(){}\ntype T struct{U}\nfunc Use(t T){t.M()}\n",
	})
	_, err := Compile(ix, []Relo{{Ident: ix.FindDef("Start", ""), Rename: "M", MethodOf: "T", MoveTo: filepath.Join(dir, "b", "m.go")}}, nil, nil)
	if !errContains(err, "promoted") {
		t.Fatalf("got %v", err)
	}
}

func TestDerivedPromotedMember(t *testing.T) {
	t.Parallel()
	for _, typ := range []string{"Base", "(struct{ U })"} {
		ix, _ := loadVerifyModule(t, map[string]string{"a.go": "package a\ntype U int\nfunc (U) M(){}\ntype Base struct{U}\ntype T " + typ + "\nfunc(T) Old(){}\nfunc Use(t T){t.M()}\n"})
		_, err := Compile(ix, []Relo{{Ident: ix.FindFieldDef("T", "Old", ""), Rename: "M"}}, nil, nil)
		if !errContains(err, "promoted") {
			t.Errorf("%s: %v", typ, err)
		}
	}
}

func TestInterfaceAliasReceiver(t *testing.T) {
	t.Parallel()
	ix, _ := loadVerifyModule(t, map[string]string{"a.go": "package a\ntype T int\ntype A=T\nfunc(A) M(){}\ntype I interface{M()}\nvar _=any(T(1)).(I)\n"})
	_, err := Compile(ix, []Relo{{Ident: ix.FindFieldDef("I", "M", ""), Rename: "N"}}, nil, nil)
	if !errContains(err, "implementing types") {
		t.Fatalf("got %v", err)
	}
}

func TestMethodVariantFieldClash(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"a_linux.go", "z_linux.go"} {
		ix, _ := loadVerifyModule(t, map[string]string{
			p:              "package a\ntype T struct{ X int }\n",
			"m_windows.go": "package a\ntype T struct{ Y int }\nfunc(T) F(){}\n",
		})
		for _, name := range []string{"X", "Y"} {
			_, err := Compile(ix, []Relo{{Ident: ix.FindFieldDef("T", "F", ""), Rename: name}}, nil, &Options{NoVerify: true})
			if (err != nil) != (name == "Y") {
				t.Errorf("%s %s: %v", p, name, err)
			}
		}
	}
}
