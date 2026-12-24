package relo

import (
	"path/filepath"
	"testing"
)

func TestCompileRefusesLocalRemoval(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a.go": "package m\nfunc F(x int) int { return x }\n",
	})
	id := findIdentByName(ix.FilesByPath[filepath.Join(dir, "a.go")].Syntax, "x")
	for _, name := range []string{"", "y"} {
		_, err := Compile(ix, []Relo{{Ident: id, Remove: true, Rename: name}}, nil, nil)
		if !errContains(err, "cannot be removed") {
			t.Errorf("removing x with rename %q: got %v, want removal error", name, err)
		}
	}
}
