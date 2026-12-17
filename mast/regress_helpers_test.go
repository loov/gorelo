package mast_test

import (
	"go/ast"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
)

// writeModule writes files (slash-separated relative path to content) into
// a fresh temporary directory and returns its absolute path. A go.mod for
// module "m" is added unless files provides one.
func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files = maps.Clone(files)
	if _, ok := files["go.mod"]; !ok {
		files["go.mod"] = "module m\n\ngo 1.27\n"
	}
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// loadModule writes files as a module and loads "./..." from it.
func loadModule(t *testing.T, files map[string]string) *mast.Index {
	t.Helper()
	ix, err := mast.Load(&mast.Config{Dir: writeModule(t, files)}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	return ix
}

// identsIn returns the idents named name in the file whose slash path ends
// with suffix, in source order.
func identsIn(t *testing.T, ix *mast.Index, suffix, name string) []*ast.Ident {
	t.Helper()
	var out []*ast.Ident
	for _, pkg := range slices.Concat(ix.Pkgs, ix.Foreign) {
		for _, f := range pkg.Files {
			if !strings.HasSuffix(filepath.ToSlash(f.Path), suffix) {
				continue
			}
			ast.Inspect(f.Syntax, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == name {
					out = append(out, id)
				}
				return true
			})
		}
	}
	if len(out) == 0 {
		t.Fatalf("no %q idents in %s", name, suffix)
	}
	return out
}

// groupAt returns the group of the i-th ident named name in the file
// ending with suffix, failing if the ident is untracked.
func groupAt(t *testing.T, ix *mast.Index, suffix, name string, i int) *mast.Group {
	t.Helper()
	ids := identsIn(t, ix, suffix, name)
	if i >= len(ids) {
		t.Fatalf("only %d %q idents in %s", len(ids), name, suffix)
	}
	g := ix.Group(ids[i])
	if g == nil {
		t.Fatalf("%s: %q ident %d is untracked", suffix, name, i)
	}
	return g
}
