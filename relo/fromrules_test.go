package relo_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/relo"
	"github.com/loov/gorelo/rules"
)

func TestFromRules_AbsoluteDest(t *testing.T) {
	t.Parallel()

	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.21\n",
		"a.go":   "package m\n\nfunc F() {}\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := mast.Load(&mast.Config{Dir: tmp}, "./...")
	if err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(tmp, "b.go")
	rf, err := rules.Parse("test", []byte("F -> "+filepath.ToSlash(dest)+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	relos, _, err := relo.FromRules(ix, rf.Rules, tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(relos) != 1 || relos[0].MoveTo != dest {
		t.Fatalf("relos = %+v, want one with MoveTo %q", relos, dest)
	}
}
