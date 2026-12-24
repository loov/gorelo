package relo

import (
	"fmt"
	"go/ast"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ed "github.com/loov/gorelo/edit"
	"github.com/loov/gorelo/mast"
)

func TestAddImports(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		src     string
		entries []importEntry
		want    string
	}{
		{
			name:    "grouped block",
			src:     "package p\n\nimport (\n\t\"fmt\"\n)\n\nfunc Foo() { fmt.Println() }\n",
			entries: []importEntry{{Path: "strings"}},
			want:    "package p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Foo() { fmt.Println() }\n",
		},
		{
			name:    "single import",
			src:     "package p\n\nimport \"fmt\"\n\nfunc Foo() { fmt.Println() }\n",
			entries: []importEntry{{Path: "strings"}},
			want:    "package p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Foo() { fmt.Println() }\n",
		},
		{
			name:    "no existing import",
			src:     "package p\n\nfunc Foo() {}\n",
			entries: []importEntry{{Path: "fmt"}},
			want:    "package p\n\nimport (\n\t\"fmt\"\n)\n\nfunc Foo() {}\n",
		},
		{
			name:    "with alias",
			src:     "package p\n\nimport (\n\t\"fmt\"\n)\n",
			entries: []importEntry{{Path: "math/rand", Alias: "mathrand"}},
			want:    "package p\n\nimport (\n\t\"fmt\"\n\tmathrand \"math/rand\"\n)\n",
		},
		{
			name:    "already exists",
			src:     "package p\n\nimport (\n\t\"fmt\"\n)\n",
			entries: []importEntry{{Path: "fmt"}},
			want:    "package p\n\nimport (\n\t\"fmt\"\n)\n",
		},
		{
			name:    "dup of a shadowed import",
			src:     "package p\n\nimport (\n\t\"fmt\"\n)\n",
			entries: []importEntry{{Path: "fmt", Alias: "fmt2", Dup: true}},
			want:    "package p\n\nimport (\n\t\"fmt\"\n\tfmt2 \"fmt\"\n)\n",
		},
		{
			name:    "dup already present",
			src:     "package p\n\nimport (\n\t\"fmt\"\n\tfmt2 \"fmt\"\n)\n",
			entries: []importEntry{{Path: "fmt", Alias: "fmt2", Dup: true}},
			want:    "package p\n\nimport (\n\t\"fmt\"\n\tfmt2 \"fmt\"\n)\n",
		},
		{
			name:    "single import C",
			src:     "package p\n\n// int one() { return 1; }\nimport \"C\"\n",
			entries: []importEntry{{Path: "fmt"}},
			want:    "package p\n\nimport (\n\t\"fmt\"\n)\n\n// int one() { return 1; }\nimport \"C\"\n",
		},
		{
			name:    "parenthesized import C",
			src:     "package p\n\n// #include <stdio.h>\nimport (\n\t\"C\"\n)\n",
			entries: []importEntry{{Path: "fmt"}},
			want:    "package p\n\nimport (\n\t\"fmt\"\n)\n\n// #include <stdio.h>\nimport (\n\t\"C\"\n)\n",
		},
		{
			name:    "import comment stays on the package clause",
			src:     "package p // import \"example.com/p\"\n\nfunc Foo() {}\n",
			entries: []importEntry{{Path: "fmt"}},
			want:    "package p // import \"example.com/p\"\n\nimport (\n\t\"fmt\"\n)\n\nfunc Foo() {}\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, warnings, err := addImports(tt.src, tt.entries)
			if err != nil {
				t.Fatal(err)
			}
			if len(warnings) != 0 {
				t.Errorf("unexpected warnings: %v", warnings)
			}
			if got != tt.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func TestAddImports_AliasMismatchWarning(t *testing.T) {
	t.Parallel()

	src := "package p\n\nimport (\n\tfoo \"example.com/bar\"\n)\n"
	got, warnings, err := addImports(src, []importEntry{{Path: "example.com/bar", Alias: "baz"}})
	if err != nil {
		t.Fatal(err)
	}
	if got != src {
		t.Errorf("got:\n%s\nwant the source unchanged", got)
	}
	want := `import "example.com/bar" exists with alias "foo" but moved code expects "baz"`
	if len(warnings) != 1 || warnings[0].Message != want {
		t.Errorf("warnings = %v, want [%s]", warnings, want)
	}
}

func TestAddImports_ParseError(t *testing.T) {
	t.Parallel()

	_, _, err := addImports("package p\n\nimport (\n", []importEntry{{Path: "fmt"}})
	if err == nil {
		t.Fatal("expected an error for source that does not parse")
	}
}

func TestRemoveUnusedImportsText(t *testing.T) {
	t.Parallel()

	all := map[string]bool{"embed": true, "fmt": true, "strings": true, "example.com/dot": true}
	tests := []struct {
		name string
		src  string
		p    importPruning
		want string
	}{
		{
			name: "embed directive remains",
			src:  "package p\nimport \"embed\"\n//go:embed x\nvar Text string\n",
			p:    importPruning{prunable: all},
			want: "package p\nimport _ \"embed\"\n//go:embed x\nvar Text string\n",
		},
		{
			name: "linkname directive remains",
			src:  "package p\nimport u \"unsafe\"\n//go:linkname f g\nfunc f()\n",
			p:    importPruning{prunable: map[string]bool{"unsafe": true}},
			want: "package p\nimport _ \"unsafe\"\n//go:linkname f g\nfunc f()\n",
		},
		{
			name: "unused removed",
			src:  "package p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Foo() { fmt.Println() }\n",
			p:    importPruning{prunable: all},
			want: "package p\n\nimport (\n\t\"fmt\"\n)\n\nfunc Foo() { fmt.Println() }\n",
		},
		{
			name: "blank import kept",
			src:  "package p\n\nimport (\n\t_ \"embed\"\n\t\"fmt\"\n)\n\nfunc Foo() { fmt.Println() }\n",
			p:    importPruning{prunable: all},
			want: "package p\n\nimport (\n\t_ \"embed\"\n\t\"fmt\"\n)\n\nfunc Foo() { fmt.Println() }\n",
		},
		{
			name: "all used",
			src:  "package p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Foo() { fmt.Println(); strings.Contains(\"a\", \"b\") }\n",
			p:    importPruning{prunable: all},
			want: "package p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Foo() { fmt.Println(); strings.Contains(\"a\", \"b\") }\n",
		},
		{
			name: "not prunable kept",
			src:  "package p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Foo() { fmt.Println() }\n",
			p:    importPruning{prunable: map[string]bool{"fmt": true}},
			want: "package p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Foo() { fmt.Println() }\n",
		},
		{
			name: "dead dot import removed",
			src:  "package p\n\nimport (\n\t. \"example.com/dot\"\n\t\"fmt\"\n)\n\nfunc Foo() { fmt.Println() }\n",
			p:    importPruning{prunable: all, deadDot: map[string]bool{"example.com/dot": true}},
			want: "package p\n\nimport (\n\t\"fmt\"\n)\n\nfunc Foo() { fmt.Println() }\n",
		},
		{
			name: "live dot import kept",
			src:  "package p\n\nimport . \"example.com/dot\"\n\nfunc Foo() { D() }\n",
			p:    importPruning{prunable: all},
			want: "package p\n\nimport . \"example.com/dot\"\n\nfunc Foo() { D() }\n",
		},
		{
			name: "last import removes the block",
			src:  "package p\n\nimport (\n\t\"strings\"\n)\n\nfunc Foo() {}\n",
			p:    importPruning{prunable: all},
			want: "package p\n\nfunc Foo() {}\n",
		},
		{
			// The blank line before the removed import stays; gofmt drops it.
			name: "single import with doc",
			src:  "package p\n\n// strings is for F.\nimport \"strings\"\n\nimport \"fmt\"\n\nfunc F() { fmt.Println() }\n",
			p:    importPruning{prunable: all},
			want: "package p\n\n\nimport \"fmt\"\n\nfunc F() { fmt.Println() }\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := removeUnusedImportsText(tt.src, tt.p)
			if got != tt.want {
				t.Errorf("got:\n%q\nwant:\n%q", got, tt.want)
			}
		})
	}
}

func TestRemoveEmptyDeclBlocks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "empty import block",
			src:  "package p\n\nimport (\n)\n\nfunc F() {}\n",
			want: "package p\n\nfunc F() {}\n",
		},
		{
			name: "empty const block",
			src:  "package p\n\nconst (\n)\n\nfunc F() {}\n",
			want: "package p\n\nfunc F() {}\n",
		},
		{
			name: "empty var block with blank line",
			src:  "package p\n\nvar (\n\n)\n\nfunc F() {}\n",
			want: "package p\n\nfunc F() {}\n",
		},
		{
			name: "consecutive empty blocks",
			src:  "package p\n\ntype (\n)\n\nvar (\n)\n\nfunc F() {}\n",
			want: "package p\n\nfunc F() {}\n",
		},
		{
			name: "non-empty preserved",
			src:  "package p\n\nimport (\n\t\"fmt\"\n)\n\nfunc F() { fmt.Println() }\n",
			want: "package p\n\nimport (\n\t\"fmt\"\n)\n\nfunc F() { fmt.Println() }\n",
		},
		{
			name: "inside raw string preserved",
			src:  "package p\n\nvar s = `\nvar (\n)\n`\n",
			want: "package p\n\nvar s = `\nvar (\n)\n`\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := removeEmptyDeclBlocks(tt.src)
			if got != tt.want {
				t.Errorf("got:\n%q\nwant:\n%q", got, tt.want)
			}
		})
	}
}

func TestCleanBlankLines(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "three blank lines collapsed to two",
			src:  "a\n\n\n\nb",
			want: "a\n\n\nb",
		},
		{
			name: "two blank lines kept",
			src:  "a\n\n\nb",
			want: "a\n\n\nb",
		},
		{
			name: "no blank lines unchanged",
			src:  "a\nb\nc",
			want: "a\nb\nc",
		},
		{
			name: "many blank lines collapsed",
			src:  "a\n\n\n\n\n\nb",
			want: "a\n\n\nb",
		},
		{
			name: "raw string kept",
			src:  "var s = `\n\n\n\n`\n\n\n\nb",
			want: "var s = `\n\n\n\n`\n\n\nb",
		},
		{
			name: "block comment kept",
			src:  "/*\n\n\n\n*/\nb",
			want: "/*\n\n\n\n*/\nb",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := cleanBlankLines(tt.src)
			if got != tt.want {
				t.Errorf("cleanBlankLines(%q) = %q, want %q", tt.src, got, tt.want)
			}
		})
	}
}

func TestLiteralLines(t *testing.T) {
	t.Parallel()

	src := "a\nx := `one\ntwo\nthree`\n/* c\nd */\nb"
	got := literalLines(src)
	want := []bool{false, false, true, true, false, true, false}
	if !slices.Equal(got, want) {
		t.Errorf("literalLines = %v, want %v", got, want)
	}
}

func TestSourceFileIsEmpty(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want bool
	}{
		{
			name: "package only",
			src:  "package p\n",
			want: true,
		},
		{
			name: "package with import",
			src:  "package p\n\nimport \"fmt\"\n",
			want: true,
		},
		{
			name: "has func",
			src:  "package p\n\nfunc F() {}\n",
			want: false,
		},
		{
			name: "has type",
			src:  "package p\n\ntype T struct{}\n",
			want: false,
		},
		{
			name: "has var",
			src:  "package p\n\nvar X = 1\n",
			want: false,
		},
		{
			name: "has const",
			src:  "package p\n\nconst Y = 2\n",
			want: false,
		},
		{
			name: "build constraint only",
			src:  "//go:build linux\n\npackage p\n",
			want: true,
		},
		{
			name: "other comment",
			src:  "// Package p does things.\npackage p\n",
			want: false,
		},
		{
			name: "blank embed import",
			src:  "package p\n\nimport _ \"embed\"\n",
			want: true,
		},
		{
			name: "blank side-effect import",
			src:  "package p\n\nimport _ \"image/png\"\n",
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := sourceFileIsEmpty(tt.src)
			if got != tt.want {
				t.Errorf("sourceFileIsEmpty() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGuessPackageName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		dir  string
		want string
	}{
		{"/home/user/project/pkg", "pkg"},
		{"/home/user/project/my-pkg", "mypkg"},
		{"/home/user/project/my.pkg", "mypkg"},
		{"/home/user/project", "project"},
		{"/home/user/project/go-util", "util"},
		{"/home/user/project/foo/v2", "foo"},
	}
	for _, tt := range tests {
		t.Run(tt.dir, func(t *testing.T) {
			t.Parallel()

			got := guessPackageName(tt.dir)
			if got != tt.want {
				t.Errorf("guessPackageName(%q) = %q, want %q", tt.dir, got, tt.want)
			}
		})
	}
}

func TestCollectBuildConstraint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		tags []string
		want string
	}{
		{
			name: "all unconstrained",
			tags: []string{"", ""},
			want: "",
		},
		{
			name: "all same constraint",
			tags: []string{"//go:build linux", "//go:build linux"},
			want: "//go:build linux",
		},
		{
			name: "mixed constraints",
			tags: []string{"//go:build linux", "//go:build darwin"},
			want: "",
		},
		{
			name: "constrained and unconstrained",
			tags: []string{"//go:build linux", ""},
			want: "",
		},
		{
			name: "single constrained",
			tags: []string{"//go:build amd64"},
			want: "//go:build amd64",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var rrs []*resolvedRelo
			for _, tag := range tt.tags {
				rrs = append(rrs, &resolvedRelo{
					File: mastFileWithTag(tag),
				})
			}
			got := collectBuildConstraint(rrs)
			if got != tt.want {
				t.Errorf("collectBuildConstraint() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDetermineTargetPkgName_SameDir(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	pkgDir := filepath.Join(base, "pkg")

	file := mastFileWithSyntax(filepath.Join(pkgDir, "source.go"), "mypkg")
	file.Pkg = &mast.Package{
		Name:  "mypkg",
		Files: []*mast.File{file},
	}
	rrs := []*resolvedRelo{
		{
			File:       file,
			TargetFile: filepath.Join(pkgDir, "target.go"),
		},
	}
	ctx := &compileCtx{ix: &mast.Index{}, pkgByDir: buildPkgByDir(&mast.Index{})}
	got := determineTargetPkgName(ctx, rrs)
	if got != "mypkg" {
		t.Errorf("determineTargetPkgName = %q, want %q", got, "mypkg")
	}
}

func TestDetermineTargetPkgName_DifferentDir(t *testing.T) {
	t.Parallel()

	base := t.TempDir()

	rrs := []*resolvedRelo{
		{
			File:       mastFileWithSyntax(filepath.Join(base, "src", "source.go"), "srcpkg"),
			TargetFile: filepath.Join(base, "dst", "target.go"),
		},
	}
	ctx := &compileCtx{ix: &mast.Index{}, pkgByDir: buildPkgByDir(&mast.Index{})}
	got := determineTargetPkgName(ctx, rrs)
	if got != "dst" {
		t.Errorf("determineTargetPkgName = %q, want %q", got, "dst")
	}
}

func TestDetermineTargetPkgName_SkipsTestPackage(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	targetDir := filepath.Join(base, "lib")

	// Simulate a directory where the _test package appears before the
	// main package in ix.Pkgs. determineTargetPkgName should skip it.
	testFile := mastFileWithSyntax(filepath.Join(targetDir, "lib_test.go"), "mylib_test")
	testPkg := &mast.Package{
		Name:  "mylib_test",
		Files: []*mast.File{testFile},
	}
	testFile.Pkg = testPkg

	mainFile := mastFileWithSyntax(filepath.Join(targetDir, "lib.go"), "mylib")
	mainPkg := &mast.Package{
		Name:  "mylib",
		Files: []*mast.File{mainFile},
	}
	mainFile.Pkg = mainPkg

	ix := &mast.Index{
		Pkgs: []*mast.Package{testPkg, mainPkg},
	}
	ctx := &compileCtx{ix: ix, pkgByDir: buildPkgByDir(ix)}

	rrs := []*resolvedRelo{
		{
			File:       mastFileWithSyntax(filepath.Join(base, "src", "source.go"), "srcpkg"),
			TargetFile: filepath.Join(targetDir, "new.go"),
		},
	}
	got := determineTargetPkgName(ctx, rrs)
	if got != "mylib" {
		t.Errorf("determineTargetPkgName = %q, want %q (should skip _test package)", got, "mylib")
	}
}

func TestSortedKeys(t *testing.T) {
	t.Parallel()

	m := map[string]int{
		"cherry": 3,
		"apple":  1,
		"banana": 2,
	}
	got := sortedKeys(m)
	want := []string{"apple", "banana", "cherry"}
	if !slices.Equal(got, want) {
		t.Errorf("sortedKeys = %q, want %q", got, want)
	}
}

func TestAssemble_SourceTargetOverlap(t *testing.T) {
	t.Parallel()

	// Scenario: File B.go has declaration Y. We move X from A.go → B.go and
	// move Y from B.go → C.go. B.go is both a source (Y leaves) and a target
	// (X arrives). The result should be a single consistent edit for B.go that
	// contains X but not Y.
	ix := loadTestIndex(t, map[string]string{
		"a.go": "package p\n\nfunc X() {}\n",
		"b.go": "package p\n\nfunc Y() {}\n",
	})

	identX := findDefIdentInIndex(ix, "X")
	identY := findDefIdentInIndex(ix, "Y")
	if identX == nil || identY == nil {
		t.Fatal("could not find X or Y idents")
	}

	// Build the target paths using the actual temp directory.
	pkgDir := filepath.Dir(ix.Pkgs[0].Files[0].Path)
	bPath := filepath.Join(pkgDir, "b.go")
	cPath := filepath.Join(pkgDir, "c.go")

	plan, err := Compile(ix, []Relo{
		{Ident: identX, MoveTo: bPath},
		{Ident: identY, MoveTo: cPath},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Check that B.go has exactly one edit that contains X but not Y.
	bEditCount := 0
	for _, fe := range plan.Edits {
		if fe.Path == bPath {
			bEditCount++
			if fe.IsDelete {
				t.Error("B.go should not be deleted")
				continue
			}
			if !strings.Contains(fe.Content, "func X()") {
				t.Errorf("B.go should contain func X, got:\n%s", fe.Content)
			}
			if strings.Contains(fe.Content, "func Y()") {
				t.Errorf("B.go should not contain func Y, got:\n%s", fe.Content)
			}
		}
	}
	if bEditCount != 1 {
		t.Errorf("expected exactly 1 edit for B.go, got %d", bEditCount)
	}

	// Check that C.go exists and contains Y.
	foundC := false
	for _, fe := range plan.Edits {
		if fe.Path == cPath {
			foundC = true
			if !strings.Contains(fe.Content, "func Y()") {
				t.Errorf("C.go should contain func Y, got:\n%s", fe.Content)
			}
		}
	}
	if !foundC {
		t.Error("expected C.go edit to be created")
	}
}

// TestAssemble_SamePackageMoveRemovesFromSource tests that moving a
// declaration to a different file within the same package removes it
// from the source file. This was a bug where same-package moves created
// the target file but left the declaration duplicated in the source.
func TestAssemble_SamePackageMoveRemovesFromSource(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"source.go": "package p\n\nvar x = 1\n\nvar y = 2\n",
	})

	identX := findDefIdentInIndex(ix, "x")
	if identX == nil {
		t.Fatal("var x not found")
	}

	pkgDir := filepath.Dir(ix.Pkgs[0].Files[0].Path)
	targetPath := filepath.Join(pkgDir, "target.go")
	sourcePath := filepath.Join(pkgDir, "source.go")

	plan, err := Compile(ix, []Relo{
		{Ident: identX, MoveTo: targetPath},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// target.go should contain x.
	targetFound := false
	for _, fe := range plan.Edits {
		if fe.Path == targetPath {
			targetFound = true
			if !strings.Contains(fe.Content, "var x") {
				t.Errorf("target.go should contain var x, got:\n%s", fe.Content)
			}
		}
	}
	if !targetFound {
		t.Error("expected target.go edit to be created")
	}

	// source.go should no longer contain x, but should still contain y.
	for _, fe := range plan.Edits {
		if fe.Path == sourcePath {
			if strings.Contains(fe.Content, "var x") {
				t.Errorf("source.go should not contain var x after move, got:\n%s", fe.Content)
			}
			if !strings.Contains(fe.Content, "var y") {
				t.Errorf("source.go should still contain var y, got:\n%s", fe.Content)
			}
		}
	}
}

// mastFileWithTag creates a minimal mast.File with the given build tag.
func mastFileWithTag(tag string) *mast.File {
	return &mast.File{BuildTag: tag}
}

// mastFileWithSyntax creates a mast.File with path and a parsed package name.
func mastFileWithSyntax(path, pkgName string) *mast.File {
	return &mast.File{
		Path: path,
		Syntax: &ast.File{
			Name: ast.NewIdent(pkgName),
		},
	}
}

// TestAssemble_ApplyErrorIsReturned checks that a failure to apply the
// edit plan surfaces as an error instead of an empty plan with a warning.
func TestAssemble_ApplyErrorIsReturned(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"a.go": "package p\n\nfunc X() {}\n",
	})
	path := ix.Pkgs[0].Files[0].Path

	cc := &compileCtx{
		ix:              ix,
		plan:            &Plan{},
		edits:           &ed.Plan{},
		imports:         &importSet{byFile: make(map[string]*importChange)},
		importPathCache: make(map[string]string),
		pkgByDir:        buildPkgByDir(ix),
	}
	cc.edits.Insert(ed.Anchor{Path: path, Offset: 1 << 20}, "x", ed.SideBefore, "test")

	if err := assemble(cc); err == nil {
		t.Fatal("expected error from out-of-range edit")
	}
}

func TestPruneShadowedImport(t *testing.T) {
	t.Parallel()
	for _, used := range []bool{false, true} {
		src := "package p\nimport \"fmt\"\nfunc F(fmt struct{X int}) { _ = fmt.X }\n"
		if used {
			src += "func G(){fmt.Println()}\n"
		}
		got := removeUnusedImportsText(src, importPruning{prunable: map[string]bool{"fmt": true}})
		if strings.Contains(got, "\"fmt\"") != used {
			t.Errorf("used=%v: %s", used, got)
		}
	}
}

func BenchmarkLiteralLines(b *testing.B) {
	for _, n := range []int{10000, 20000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			src := "package p\nconst X = `" + strings.Repeat("data\n", n) + "`"
			b.ReportAllocs()
			for b.Loop() {
				literalLines(src)
			}
		})
	}
}
