package mast_test

import (
	"os"
	"path/filepath"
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
