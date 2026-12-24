package mast_test

import (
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
