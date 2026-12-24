package relo

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestFileMoveWithRenameByUse(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a.go": "package m\nfunc F() {}\n",
		"b.go": "package m\nfunc G() { F() }\n",
	})
	use := findIdentByName(ix.FilesByPath[filepath.Join(dir, "b.go")].Syntax, "F")
	move := FileMove{From: filepath.Join(dir, "a.go"), To: filepath.Join(dir, "moved.go")}
	plan, err := Compile(ix, []Relo{{Ident: use, Rename: "Renamed"}}, []FileMove{move}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, edit := range plan.Edits {
		if edit.Path == move.To && strings.Contains(edit.Content, "func Renamed()") {
			return
		}
	}
	t.Errorf("renamed definition missing from %s", move.To)
}
