package mast_test

import (
	"go/scanner"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
)

func hasPkg(ix *mast.Index, path string) bool {
	for _, pkg := range ix.Pkgs {
		if pkg.Path == path {
			return true
		}
	}
	return false
}

// TestRelativeDirFindsConstrainedPackages verifies that a relative
// Config.Dir still discovers directories whose files are all excluded on
// the host platform.
func TestRelativeDirFindsConstrainedPackages(t *testing.T) {
	t.Parallel()
	dir := writeModule(t, map[string]string{
		"a.go":         "package m\n",
		"p/p_plan9.go": "package p\n\nfunc P() {}\n",
	})
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(wd, dir)
	if err != nil {
		t.Skip("no relative path to temp dir:", err)
	}
	ix, err := mast.Load(&mast.Config{Dir: rel}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if !hasPkg(ix, "m/p") {
		t.Error("package m/p with only plan9 files was not loaded")
	}
}

// TestNestedModuleSkipped verifies that a subdirectory with its own go.mod
// is not loaded as a package of the outer module.
func TestNestedModuleSkipped(t *testing.T) {
	t.Parallel()
	dir := writeModule(t, map[string]string{
		"a.go":          "package m\n",
		"sub/go.mod":    "module other\n\ngo 1.27\n",
		"sub/s.go":      "package s\n",
		"sub/p/p.go":    "package p\n",
		"testdata/t.go": "package t\n",
		"_skip/x.go":    "package x\n",
		".hidden/y.go":  "package y\n",
		"q/q_plan9.go":  "package q\n",
		"vendor/v/v.go": "package v\n",
	})
	ix, err := mast.Load(&mast.Config{Dir: dir}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if !hasPkg(ix, "m/q") {
		t.Error("m/q not loaded")
	}
	for _, pkg := range ix.Pkgs {
		switch pkg.Path {
		case "m", "m/q":
		default:
			t.Errorf("unexpected package %q", pkg.Path)
		}
	}
}

// TestLegacyPlusBuildConstraint verifies that files constrained only by
// a "// +build" line are partitioned like //go:build files, so conflicting
// declarations get separate type-check passes.
func TestLegacyPlusBuildConstraint(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"x.go": "// +build plan9\n\npackage m\n\ntype T struct{ A int }\n",
		"y.go": "// +build windows\n\npackage m\n\ntype T struct{ B int }\n\nvar _ = T{}.B\n",
	})
	if g := groupAt(t, ix, "y.go", "B", 0); len(g.Idents) != 2 {
		t.Errorf("T.B group has %d idents, want def and use", len(g.Idents))
	}
}

// TestForeignPackageClauseNotAttached verifies that an ignored generator
// file declaring a different package (package main next to a library) is
// not attached to the library package.
func TestForeignPackageClauseNotAttached(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a.go":         "package m\n\nfunc F() {}\n",
		"gen.go":       "//go:build ignore\n\npackage main\n\nfunc main() {}\n",
		"p/gen.go":     "//go:build ignore\n\npackage main\n\nfunc main() {}\n",
		"p/p_plan9.go": "package p\n\nfunc P() {}\n",
	})
	for _, pkg := range ix.Pkgs {
		for _, f := range pkg.Files {
			if f.Syntax.Name.Name != pkg.Name {
				t.Errorf("%s (package %s) attached to package %s", f.Path, f.Syntax.Name.Name, pkg.Name)
			}
		}
	}
	if !hasPkg(ix, "m/p") {
		t.Error("m/p not loaded")
	}
	groupAt(t, ix, "p/p_plan9.go", "P", 0)
}

func hasFile(ix *mast.Index, base string) bool {
	for _, pkg := range ix.Pkgs {
		for _, f := range pkg.Files {
			if filepath.Base(f.Path) == base {
				return true
			}
		}
	}
	return false
}

// TestIgnoredFileNames verifies that files the go tool ignores ("_x.go",
// ".x.go") are not loaded.
func TestIgnoredFileNames(t *testing.T) {
	t.Parallel()
	dir := writeModule(t, map[string]string{
		"a.go":       "package m\n\nfunc F() int { return 1 }\n",
		"_old.go":    "package m\n\nfunc F() string { return \"\" }\n",
		".hidden.go": "package m\n\nfunc F() bool { return true }\n",
	})
	ix, err := mast.Load(&mast.Config{Dir: dir}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if !hasFile(ix, "a.go") {
		t.Fatal("a.go not loaded")
	}
	for _, name := range []string{"_old.go", ".hidden.go"} {
		if hasFile(ix, name) {
			t.Errorf("%s was loaded", name)
		}
	}
}

// TestForeignPackageClauseLinked verifies that an ignored generator with
// its own package clause is loaded as a separate package whose references
// to the library join the library's groups.
func TestForeignPackageClauseLinked(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a.go":   "package m\n\nfunc F() {}\n",
		"gen.go": "//go:build ignore\n\npackage main\n\nimport \"m\"\n\nfunc main() { m.F() }\n",
	})
	if len(ix.Foreign) != 1 || ix.Foreign[0].Path != "m#gen.go" {
		t.Fatalf("Foreign = %v, want one package m#gen.go", ix.Foreign)
	}
	if groupAt(t, ix, "a.go", "F", 0) != groupAt(t, ix, "gen.go", "F", 0) {
		t.Error("m.F in gen.go is not in F's group")
	}
}

// TestLoadPatternScope verifies that the walk for constraint-excluded
// directories stays within the directories the patterns name.
func TestLoadPatternScope(t *testing.T) {
	t.Parallel()
	dir := writeModule(t, map[string]string{
		"a.go":         "package m\n",
		"b/b.go":       "package b\n",
		"p/p_plan9.go": "package p\n",
		"p/q/q.go":     "package q\n",
	})
	for _, tt := range []struct {
		pattern string
		want    []string
	}{
		{".", []string{"m"}},
		{"./p", []string{"m/p"}},
		{"./p/...", []string{"m/p", "m/p/q"}},
		{"./p...", []string{"m/p", "m/p/q"}}, {"./.../q", []string{"m/p/q"}},
		{filepath.Join(dir, "p..."), []string{"m/p", "m/p/q"}},
		{filepath.Join(dir, "p", "..."), []string{"m/p", "m/p/q"}},
		{"./...", []string{"m", "m/b", "m/p", "m/p/q"}},
		{"./nope", nil},
	} {
		ix, err := mast.Load(&mast.Config{Dir: dir}, tt.pattern)
		if err != nil {
			t.Fatalf("Load(%q): %v", tt.pattern, err)
		}
		var got []string
		for _, pkg := range ix.Pkgs {
			got = append(got, pkg.Path)
		}
		slices.Sort(got)
		if !slices.Equal(got, tt.want) {
			t.Errorf("Load(%q) = %v, want %v", tt.pattern, got, tt.want)
		}
	}
}

// TestLoadExcludedDirPattern verifies that a pattern naming a directory
// whose files are all excluded on the host loads them as the package.
func TestLoadExcludedDirPattern(t *testing.T) {
	t.Parallel()
	dir := writeModule(t, map[string]string{
		"p/p_plan9.go": "package p\n\nfunc P() {}\n",
	})
	ix, err := mast.Load(&mast.Config{Dir: dir}, "./p")
	if err != nil {
		t.Fatal(err)
	}
	if len(ix.Pkgs) != 1 || ix.Pkgs[0].Name != "p" || len(ix.Pkgs[0].Files) != 1 {
		t.Fatalf("Pkgs = %+v, want package p with one file", ix.Pkgs)
	}
	if len(ix.Foreign) != 0 {
		t.Errorf("Foreign = %d packages, want none", len(ix.Foreign))
	}
}

// TestLoadEmptyDir verifies that an empty Config.Dir loads from the
// working directory, constraint-excluded directories included.
func TestLoadEmptyDir(t *testing.T) {
	t.Chdir(writeModule(t, map[string]string{
		"a.go":         "package m\n",
		"p/p_plan9.go": "package p\n",
	}))
	ix, err := mast.Load(&mast.Config{}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if !hasPkg(ix, "m") || !hasPkg(ix, "m/p") {
		t.Errorf("Pkgs = %v, want m and m/p", ix.Pkgs)
	}
}

// TestLoadPackageErrors verifies that errors packages.Load reports for an
// initial package reach Index.Errors, apart from the build constraint
// exclusion mast works around.
func TestLoadPackageErrors(t *testing.T) {
	t.Parallel()
	dir := writeModule(t, map[string]string{
		"a.go":         "package m\n",
		"p/p_plan9.go": "package p\n",
	})
	ix, err := mast.Load(&mast.Config{Dir: dir}, "./nope", "./p")
	if err != nil {
		t.Fatal(err)
	}
	if len(ix.Errors) != 1 || !strings.Contains(ix.Errors[0].Error(), "directory not found") {
		t.Errorf("Errors = %v, want one directory not found error", ix.Errors)
	}
}

// TestDiscoveredPackageGoVersion verifies that a package found by the
// walk for constraint-excluded directories takes the go.mod's version.
func TestDiscoveredPackageGoVersion(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"go.mod":       "module m\n\ngo 1.23\n",
		"a.go":         "package m\n",
		"p/p_plan9.go": "package p\n",
	})
	for _, pkg := range ix.Pkgs {
		if pkg.GoVersion != "1.23" {
			t.Errorf("%s: GoVersion = %q, want 1.23", pkg.Path, pkg.GoVersion)
		}
	}
}

// TestBackquotedImportPath verifies that a backquoted import of a module
// package resolves like a double-quoted one.
func TestBackquotedImportPath(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a.go":           "package m\n",
		"b_windows.go":   "package m\n\nimport `m/w`\n\nvar _ = w.T{}.F\n",
		"w/w.go":         "package w\n\ntype T struct{}\n",
		"w/w_windows.go": "package w\n\nfunc (T) F() {}\n",
	})
	if g := groupAt(t, ix, "b_windows.go", "F", 0); g != groupAt(t, ix, "w/w_windows.go", "F", 0) {
		t.Error("F in b_windows.go is not linked to its definition")
	}
}

// TestEmptyGoFileSkipped verifies that a .go file without a package
// clause does not become a foreign package.
func TestEmptyGoFileSkipped(t *testing.T) {
	t.Parallel()
	ix, err := mast.Load(&mast.Config{Dir: writeModule(t, map[string]string{
		"a.go":     "package m\n",
		"empty.go": "",
	})}, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(ix.Foreign) != 0 {
		t.Errorf("Foreign = %d packages, want none", len(ix.Foreign))
	}
}

// TestMalformedGoBuildReported verifies that a //go:build line go/build
// rejects is reported rather than skipped.
func TestMalformedGoBuildReported(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a.go": "package m\n",
		"b.go": "//go:build linux &&\n\npackage m\n",
	})
	if len(ix.Errors) != 1 || !strings.Contains(ix.Errors[0].Error(), "b.go:1:1: parsing //go:build line") {
		t.Errorf("Errors = %v, want one //go:build parse error", ix.Errors)
	}
}

// TestDiscoverPkgNameSkipsIgnoreConjunction verifies that a generator
// built only with the ignore tag does not name a directory the walk
// discovers.
func TestDiscoverPkgNameSkipsIgnoreConjunction(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a.go":         "package m\n",
		"p/gen.go":     "//go:build ignore && tools\n\npackage main\n",
		"p/p_plan9.go": "package p\n",
	})
	for _, pkg := range ix.Pkgs {
		if pkg.Path == "m/p" && pkg.Name != "p" {
			t.Errorf("m/p: Name = %q, want p", pkg.Name)
		}
	}
	if !hasPkg(ix, "m/p") {
		t.Error("m/p not loaded")
	}
}

func TestSyntaxErrorPhysicalLocation(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"broken.go": "package m\n//line other.go:42\nvar A = )\n",
	})
	for _, err := range ix.Errors {
		if list, ok := err.(scanner.ErrorList); ok {
			pos := list[0].Pos
			if filepath.Base(pos.Filename) != "broken.go" || pos.Line != 3 {
				t.Errorf("syntax error reported at %v, want broken.go:3", pos)
			}
			return
		}
	}
	t.Fatalf("no syntax errors in %v", ix.Errors)
}

func TestIgnoredGeneratorDirectory(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a.go":         "package m\nfunc F() {}\n",
		"tools/gen.go": "//go:build ignore\n\npackage main\nimport \"m\"\nfunc main(){m.F()}\n",
	})
	if len(ix.Pkgs) != 1 || len(ix.Foreign) != 1 {
		t.Fatalf("got %d packages and %d foreign files, want one of each", len(ix.Pkgs), len(ix.Foreign))
	}
	if groupAt(t, ix, "a.go", "F", 0) != groupAt(t, ix, "gen.go", "F", 0) {
		t.Error("generator call missing from F group")
	}
}

func TestReleaseTagSelection(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a.go": "//go:build go1.21\n\npackage m\ntype T struct { F int }\n",
		"b.go": "//go:build go1.22\n\npackage m\nvar _ = T{}.F\n",
		"c.go": "//go:build go1.23\n\npackage m\nvar _ = T{}.F\n",
	})
	for _, file := range []string{"b.go", "c.go"} {
		if groupAt(t, ix, "a.go", "F", 0) != groupAt(t, ix, file, "F", 0) {
			t.Errorf("T.F in %s is not linked", file)
		}
	}
}
