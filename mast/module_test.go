package mast_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/loov/gorelo/mast"
)

func TestReadModulePathSyntax(t *testing.T) {
	t.Parallel()
	for _, gomod := range []string{
		"module example.com/m\n",
		"module \"example.com/m\" // comment\n",
		"module\texample.com/m\n",
		"// header\nmodule example.com/m\n\ngo 1.27\n",
	} {
		dir := writeModule(t, map[string]string{"go.mod": gomod})
		if got := mast.ReadModulePath(dir); got != "example.com/m" {
			t.Errorf("ReadModulePath(%q) = %q, want example.com/m", gomod, got)
		}
	}
}

func TestImportPath(t *testing.T) {
	t.Parallel()
	dir := writeModule(t, map[string]string{
		"go.mod":          "module \"example.com/m\"\n",
		"a/b/b.go":        "package b\n",
		"ws/go.work":      "go 1.27\n",
		"ws/inner/x.go":   "package inner\n",
		"ws/mod/go.mod":   "module example.com/mod\n",
		"ws/mod/sub/s.go": "package sub\n",
	})
	for _, tt := range []struct{ rel, want string }{
		{".", "example.com/m"},
		{"a/b", "example.com/m/a/b"},
		// The search does not climb out of a workspace.
		{"ws/inner", ""},
		{"ws/mod/sub", "example.com/mod/sub"},
	} {
		if got := mast.ImportPath(filepath.Join(dir, filepath.FromSlash(tt.rel))); got != tt.want {
			t.Errorf("ImportPath(%s) = %q, want %q", tt.rel, got, tt.want)
		}
	}
}

func TestImportPathRelative(t *testing.T) {
	dir := writeModule(t, map[string]string{"a/b/x.go": "package b\n"})
	t.Chdir(filepath.Join(dir, "a", "b"))
	if got := mast.ImportPath("."); got != "m/a/b" {
		t.Errorf("ImportPath(.) = %q, want m/a/b", got)
	}
}

func TestImportPathInvalidModule(t *testing.T) {
	t.Parallel()
	for _, src := range []string{"go 1.27\n", "module (\n", "module invalid\nmalformed\n"} {
		dir := writeModule(t, map[string]string{"inner/go.mod": src})
		if got := mast.ImportPath(filepath.Join(dir, "inner", "leaf")); got != "" {
			t.Errorf("%q resolved as %q", src, got)
		}
	}
}

func TestWorkspaceExcludedMember(t *testing.T) {
	t.Parallel()
	dir := writeModule(t, map[string]string{
		"go.work":      "go 1.27\nuse (\n .\n ./inner\n)\n",
		"x.go":         "package m\n",
		"inner/go.mod": "module inner\n\ngo 1.27\n",
		"inner/x.go":   "//go:build nonhost\n\npackage inner\n",
	})
	for _, mode := range []string{"auto", filepath.Join(dir, "go.work"), "off"} {
		ix, err := mast.Load(&mast.Config{Dir: dir, Env: append(os.Environ(), "GOWORK="+mode)}, "./...")
		if err != nil {
			t.Fatal(err)
		}
		if hasPkg(ix, "inner") != (mode != "off") {
			t.Errorf("wrong workspace membership with GOWORK=%s", mode)
		}
	}
}

func TestIgnoreDirectories(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"go.mod":                "module m\n\ngo 1.27\nignore ./fixtures\nignore hidden\n",
		"x.go":                  "package m\n",
		"fixtures/x.go":         "package fixtures\n",
		"other/fixtures/x.go":   "//go:build nonhost\n\npackage fixtures\n",
		"other/hidden/pkg/x.go": "//go:build nonhost\n\npackage pkg\n",
		"hidden/x.go":           "package hidden\n",
		"hidden2/x.go":          "//go:build nonhost\n\npackage hidden2\n",
	})
	for _, p := range []string{"m/fixtures", "m/other/hidden/pkg", "m/hidden"} {
		if hasPkg(ix, p) {
			t.Errorf("ignored package %s included", p)
		}
	}
	for _, p := range []string{"m/other/fixtures", "m/hidden2"} {
		if !hasPkg(ix, p) {
			t.Errorf("missing package %s", p)
		}
	}
}
