package relo

import (
	"go/ast"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/loov/gorelo/mast"
)

// loadVerifyModule writes files into a temp module and indexes it.
func loadVerifyModule(t *testing.T, files map[string]string) (*mast.Index, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files["go.mod"] = "module example.com/m\n\ngo 1.21\n"
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := mast.Load(&mast.Config{Dir: dir}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	return ix, dir
}

func TestCompileAllowsPreexistingTypeErrors(t *testing.T) {
	t.Parallel()

	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go":   "package a\n\nvar broken int = \"x\"\n\nfunc F() int { return 1 }\n",
		"c/c.go":   "package c\n\nimport \"example.com/m/a\"\n\nfunc G() int { return a.F() }\n",
		"c/bad.go": "package c\n\nfunc H() { undefinedFunc() }\n",
	})
	file := ix.FilesByPath[filepath.Join(dir, "a", "a.go")]
	var id *ast.Ident
	for _, decl := range file.Syntax.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == "F" {
			id = fd.Name
		}
	}
	plan, err := Compile(ix, []Relo{{Ident: id, MoveTo: filepath.Join(dir, "b", "f.go")}}, nil, nil)
	if err != nil {
		t.Fatalf("pre-existing errors blocked the plan: %v", err)
	}
	if len(plan.Edits) == 0 {
		t.Fatal("empty plan")
	}
}

func TestVerifyRejectsNewTypeErrors(t *testing.T) {
	t.Parallel()

	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go": "package a\n\nvar broken int = \"x\"\n\nfunc F() int { return 1 }\n",
		"c/c.go": "package c\n\nimport \"example.com/m/a\"\n\nfunc G() int { return a.F() }\n",
	})
	// Renaming F in a alone leaves its importer c broken.
	plan := &Plan{Edits: []FileEdit{{
		Path:    filepath.Join(dir, "a", "a.go"),
		Content: "package a\n\nvar broken int = \"x\"\n\nfunc F2() int { return 1 }\n",
	}}}
	err := Verify(ix, plan)
	if !errContains(err, filepath.Join("c", "c.go")+":5:") || !errContains(err, "a.F") {
		t.Fatalf("got %v, want an error for c/c.go:5 naming a.F", err)
	}
	if errContains(err, "broken") {
		t.Errorf("pre-existing error reported: %v", err)
	}
}

func TestVerifyChecksIndirectImporters(t *testing.T) {
	t.Parallel()

	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go": "package a\n\ntype T struct{}\n\nfunc (T) M() int { return 1 }\n",
		"b/b.go": "package b\n\nimport \"example.com/m/a\"\n\ntype T = a.T\n\ntype I interface{ M() int }\n",
		"c/c.go": "package c\n\nimport \"example.com/m/b\"\n\nvar _ b.I = b.T{}\n",
	})
	// c never imports a, but renaming a.T.M breaks its use of b.T.
	plan := &Plan{Edits: []FileEdit{{
		Path:    filepath.Join(dir, "a", "a.go"),
		Content: "package a\n\ntype T struct{}\n\nfunc (T) N() int { return 1 }\n",
	}}}
	err := Verify(ix, plan)
	if !errContains(err, filepath.Join("c", "c.go")+":5:") {
		t.Fatalf("got %v, want an error for c/c.go:5", err)
	}
}

func TestVerifyReportsNewErrorWithOldMessage(t *testing.T) {
	t.Parallel()

	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go":     "package a\n\nfunc F() {}\n",
		"old/a/a.go": "package a\n",
		"c/c.go":     "package c\n\nimport \"example.com/m/a\"\n\nvar _ = a.F\n",
		"c/bad.go":   "package c\n\nimport \"example.com/m/old/a\"\n\nvar _ = a.F\n",
	})
	// The plan fixes bad.go's "undefined: a.F" and breaks c.go with
	// the same message.
	plan := &Plan{Edits: []FileEdit{
		{Path: filepath.Join(dir, "a", "a.go"), Content: "package a\n\nfunc F2() {}\n"},
		{Path: filepath.Join(dir, "old", "a", "a.go"), Content: "package a\n\nfunc F() {}\n"},
		// Editing both consumers does not move the broken reference.
		{Path: filepath.Join(dir, "c", "c.go"), Content: "package c\n\nimport \"example.com/m/a\"\n\nvar _ = a.F // edited\n"},
		{Path: filepath.Join(dir, "c", "bad.go"), Content: "package c\n\nimport \"example.com/m/old/a\"\n\nvar _ = a.F // edited\n"},
	}}
	err := Verify(ix, plan)
	if !errContains(err, filepath.Join("c", "c.go")+":5:") {
		t.Fatalf("got %v, want an error for c/c.go:5", err)
	}
}

func TestVerifyChecksPlatformOfTouchedFile(t *testing.T) {
	t.Parallel()

	other := "windows"
	if runtime.GOOS == "windows" {
		other = "linux"
	}
	name := "a/a_" + other + ".go"
	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go": "package a\n\nfunc F() int { return g() }\n",
		name:     "package a\n\nfunc g() int { return 1 }\n",
	})
	// The host does not build the edited file; its own platform does.
	plan := &Plan{Edits: []FileEdit{{
		Path:    filepath.Join(dir, filepath.FromSlash(name)),
		Content: "package a\n\nfunc g() int { return h() }\n",
	}}}
	err := Verify(ix, plan)
	if !errContains(err, "undefined: h") || !errContains(err, "GOOS="+other) {
		t.Fatalf("got %v, want undefined: h under GOOS=%s", err, other)
	}
	if strings.Count(err.Error(), "undefined: h") != 1 {
		t.Errorf("want one error, got %v", err)
	}
}

func TestVerifyChecksPlatformOfUntouchedFile(t *testing.T) {
	t.Parallel()

	other := "windows"
	if runtime.GOOS == "windows" {
		other = "linux"
	}
	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go":               "package a\n\ntype T struct{}\n\nfunc (T) String() string { return \"\" }\n",
		"a/a_" + other + ".go": "package a\n\nimport \"fmt\"\n\nvar _ fmt.Stringer = T{}\n",
	})
	// Only the host file changes, but the other platform's file
	// relies on the method it renames.
	plan := &Plan{Edits: []FileEdit{{
		Path:    filepath.Join(dir, "a", "a.go"),
		Content: "package a\n\ntype T struct{}\n\nfunc (T) Str() string { return \"\" }\n",
	}}}
	err := Verify(ix, plan)
	if !errContains(err, "GOOS="+other) {
		t.Fatalf("got %v, want an error under GOOS=%s", err, other)
	}
}

func TestVerifyChecksCustomBuildTags(t *testing.T) {
	t.Parallel()

	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go":     "package a\n\nfunc F() int { return 1 }\n",
		"a/integ.go": "//go:build integration\n\npackage a\n\nvar _ = F()\n",
	})
	plan := &Plan{Edits: []FileEdit{{
		Path:    filepath.Join(dir, "a", "a.go"),
		Content: "package a\n\nfunc G() int { return 1 }\n",
	}}}
	err := Verify(ix, plan)
	if !errContains(err, "undefined: F") || !errContains(err, "-tags=integration") {
		t.Fatalf("got %v, want undefined: F under -tags=integration", err)
	}
}

func TestVerifySkipsUnsupportedPlatform(t *testing.T) {
	t.Parallel()

	// gc has no linux/ppc port, so the file cannot be type-checked.
	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go":           "package a\n\nfunc F() int { return 1 }\n",
		"a/a_linux_ppc.go": "package a\n\nvar x = 1\n",
	})
	plan := &Plan{Edits: []FileEdit{{
		Path:    filepath.Join(dir, "a", "a_linux_ppc.go"),
		Content: "package a\n\nvar y = 1\n",
	}}}
	if err := Verify(ix, plan); err != nil {
		t.Fatalf("got %v, want no error", err)
	}
}

func TestVerifyIgnoresNonGoOverlay(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	overlay := map[string][]byte{filepath.Join(dir, "notes.txt"): []byte("package p\n")}
	names, _, err := goFileNames(dir, overlay)
	if err != nil {
		t.Fatal(err)
	}
	if hasGoFiles(dir, names, nil) {
		t.Error("hasGoFiles counted notes.txt")
	}
	if len(names) != 0 {
		t.Errorf("goFileNames = %v, want none", names)
	}
}

func TestVerifyCountsNewIgnoredFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "gen.go")
	overlay := map[string][]byte{path: []byte("//go:build ignore\n\npackage main\n")}
	names, _, err := goFileNames(dir, overlay)
	if err != nil {
		t.Fatal(err)
	}
	if !hasGoFiles(dir, names, nil) {
		t.Error("hasGoFiles treated a new ignored file as deleted")
	}
	if hasGoFiles(dir, names, map[string]bool{path: true}) {
		t.Error("hasGoFiles counted a deleted file")
	}
}

func TestVerifySeparatesLoadErrors(t *testing.T) {
	t.Parallel()
	typeErrs, loadErrs := splitErrors("/m", buildConfig{}, []packages.Error{
		{Pos: "/m/a.go:3:1", Msg: "undefined: x"},
		{Msg: "loading compiled Go files from cache: cache entry not found"},
	})
	if len(typeErrs) != 1 || typeErrs[0] != "a.go:3:1: undefined: x" {
		t.Errorf("type errors = %q", typeErrs)
	}
	if len(loadErrs) != 1 || !strings.Contains(loadErrs[0], "cache entry not found") {
		t.Errorf("load errors = %q", loadErrs)
	}
}

func TestApplyRefusesFileChangedAfterCompile(t *testing.T) {
	t.Parallel()

	ix, dir := loadVerifyModule(t, map[string]string{
		"a/a.go": "package a\n\nfunc F() int { return 1 }\n\nfunc G() int { return F() }\n",
	})
	path := filepath.Join(dir, "a", "a.go")
	file := ix.FilesByPath[path]
	var id *ast.Ident
	for _, decl := range file.Syntax.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == "F" {
			id = fd.Name
		}
	}
	plan, err := Compile(ix, []Relo{{Ident: id, Rename: "H"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	edited := "package a\n\n// edited after loading\nfunc F() int { return 1 }\n\nfunc G() int { return F() }\n"
	if err := os.WriteFile(path, []byte(edited), 0644); err != nil {
		t.Fatal(err)
	}
	if err := Apply(plan); err == nil || !strings.Contains(err.Error(), "changed on disk") {
		t.Fatalf("Apply = %v, want changed on disk error", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != edited {
		t.Errorf("file was overwritten:\n%s", got)
	}
}

func TestVerifyMovedError(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a.go": "package p\nfunc Broken() { missing() }\n",
		"b.go": "package p\nfunc Other() {}\n",
	})
	plan, err := Compile(ix, []Relo{{
		Ident: findDefIdentInIndex(ix, "Broken"), Rename: "Moved", MoveTo: filepath.Join(dir, "b.go"),
	}}, nil, &Options{NoVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(ix, plan); err != nil {
		t.Fatalf("existing error in moved declaration: %v", err)
	}
	for i := range plan.Edits {
		edit := &plan.Edits[i]
		if filepath.Base(edit.Path) == "b.go" {
			edit.Content = "package p\nfunc Other() { missing() }\nfunc Moved() {}\n"
		}
	}
	if err := Verify(ix, plan); !errContains(err, "undefined: missing") {
		t.Fatalf("got %v, want new error outside moved declaration", err)
	}
}

func TestVerifyMovedErrorEmptiesPackage(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{"a/a.go": "package a\nfunc Broken(){ missing() }\n"})
	_, err := Compile(ix, []Relo{{Ident: findDefIdentInIndex(ix, "Broken"), MoveTo: filepath.Join(dir, "b", "b.go")}}, nil, nil)
	if err != nil {
		t.Fatalf("existing error in moved declaration: %v", err)
	}
}

func TestVerifyDirectoryReadError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ordinary-file")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildConfigs([]string{path}, nil); err == nil {
		t.Fatal("buildConfigs ignored directory read error")
	}
	for _, dir := range []string{path, filepath.Join(path, "child")} {
		plan := &Plan{Edits: []FileEdit{{Path: filepath.Join(dir, "old.go"), IsDelete: true}}}
		if err := Verify(&mast.Index{}, plan); err == nil {
			t.Errorf("Verify ignored directory read error for %q", dir)
		}
	}

	dir := filepath.Join(filepath.Dir(path), "new", "pkg")
	overlay := map[string][]byte{filepath.Join(dir, "new.go"): []byte("package pkg\n")}
	names, before, err := goFileNames(dir, overlay)
	if err != nil || before || len(names) != 1 || names[0] != "new.go" {
		t.Fatalf("new package directory: got %v, %v, %v", names, before, err)
	}
}

func TestVerifyMovedInitErrors(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a.go":   "package p\nfunc init() { missingA() }\n",
		"b.go":   "package p\nfunc init() { missingB() }\n",
		"out.go": "package p\nfunc init() { missingOut() }\n",
	})
	out := filepath.Join(dir, "out.go")
	var rs []Relo
	for _, name := range []string{"b.go", "a.go"} {
		id := ix.FilesByPath[filepath.Join(dir, name)].Syntax.Decls[0].(*ast.FuncDecl).Name
		rs = append(rs, Relo{Ident: id, MoveTo: out})
	}
	plan, err := Compile(ix, rs, nil, &Options{NoVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(ix, plan); err != nil {
		t.Errorf("existing errors in init functions: %v", err)
	}
	for i := range plan.Edits {
		edit := &plan.Edits[i]
		if edit.Path == out {
			edit.Content = strings.NewReplacer("missingA", "missingB", "missingB", "missingA").Replace(edit.Content)
		}
	}
	if err := Verify(ix, plan); !errContains(err, "undefined: missingA") {
		t.Fatalf("got %v, want new error in second moved init", err)
	}
}

func TestVerifyErrorChangesFunctions(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{
		"a.go": "package p\nfunc Bad() { missing() }\nfunc Good() {}\n",
	})
	plan := &Plan{Edits: []FileEdit{{
		Path:    filepath.Join(dir, "a.go"),
		Content: "package p\nfunc Bad() {}\nfunc Good() { missing() }\n",
	}}}
	if err := Verify(ix, plan); !errContains(err, "undefined: missing") {
		t.Fatalf("got %v, want new error in Good", err)
	}
	_, err := Compile(ix, []Relo{{Ident: findDefIdentInIndex(ix, "Bad"), Rename: "Broken"}}, nil, nil)
	if err != nil {
		t.Fatalf("existing error in renamed function: %v", err)
	}
}
