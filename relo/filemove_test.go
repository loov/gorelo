package relo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loov/gorelo/edit"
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

func TestFileMoveDanglingTarget(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{"a.go": "package p\nfunc F() {}\n"})
	move := FileMove{From: filepath.Join(dir, "a.go"), To: filepath.Join(dir, "b.go")}
	if err := os.Symlink("missing.go", move.To); err != nil {
		t.Skip(err)
	}
	if _, err := Compile(ix, nil, []FileMove{move}, &Options{NoVerify: true}); !errContains(err, "already exists") {
		t.Fatalf("expected destination conflict, got %v", err)
	}
}

func TestFileMoveLateTarget(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{"a.go": "package p\nfunc F() {}\n"})
	src, dst := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")
	a := assembler{compileCtx: &compileCtx{ix: ix, edits: &edit.Plan{}, byTarget: map[string][]*resolvedRelo{dst: nil}}, moveSource: map[string]string{dst: src}}
	if err := os.WriteFile(dst, []byte("// user file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, originals, err := a.gatherInputs()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := originals[dst]; ok {
		t.Fatal("late target adopted as original")
	}
}
