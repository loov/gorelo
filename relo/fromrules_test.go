package relo_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/relo"
	"github.com/loov/gorelo/rules"
)

// loadFromRulesIndex writes files into a temporary module and loads it.
func loadFromRulesIndex(t *testing.T, files map[string]string) (*mast.Index, string) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := mast.Load(&mast.Config{Dir: tmp}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	return ix, tmp
}

func TestFromRules_AbsoluteDest(t *testing.T) {
	t.Parallel()

	ix, tmp := loadFromRulesIndex(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.21\n",
		"a.go":   "package m\n\nfunc F() {}\n",
	})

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

// An attach names a function, so a field or local after it is a typo
// rather than something to drop.
func TestFromRules_AttachRejectsField(t *testing.T) {
	t.Parallel()

	ix, tmp := loadFromRulesIndex(t, map[string]string{
		"go.mod":       "module example.com/m\n\ngo 1.21\n",
		"util/util.go": "package util\n\ntype Server struct{}\n\nfunc Serve(s *Server) {\n\tw := 1\n\t_ = w\n}\n",
	})
	rf, err := rules.Parse("test", []byte("./util.Serve.w=Server.Start\n"))
	if err != nil {
		t.Fatal(err)
	}
	relos, _, err := relo.FromRules(ix, rf.Rules, tmp)
	if err == nil || !strings.Contains(err.Error(), "Serve.w") {
		t.Fatalf("FromRules = %+v, %v; want an error naming Serve.w", relos, err)
	}
}
