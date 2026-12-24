package relo

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestApplyPlan_WriteNewFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "new.go")

	plan := &Plan{
		Edits: []FileEdit{
			{Path: path, IsNew: true, Content: "package p\n"},
		},
	}
	if err := applyPlan(plan); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "package p\n" {
		t.Errorf("file content = %q, want %q", string(data), "package p\n")
	}
}

func TestApplyPlan_WriteNewFileCreatesDir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "dir", "new.go")

	plan := &Plan{
		Edits: []FileEdit{
			{Path: path, IsNew: true, Content: "package p\n"},
		},
	}
	if err := applyPlan(plan); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("new file does not exist: %v", err)
	}
}

func TestApplyPlan_ModifyExistingFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "existing.go")
	if err := os.WriteFile(path, []byte("package old\n"), 0644); err != nil {
		t.Fatal(err)
	}

	plan := &Plan{
		Edits: []FileEdit{
			{Path: path, Content: "package new\n"},
		},
	}
	if err := applyPlan(plan); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "package new\n" {
		t.Errorf("file content = %q, want %q", string(data), "package new\n")
	}
}

func TestApplyPlan_DeleteFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "todelete.go")
	if err := os.WriteFile(path, []byte("package p\n"), 0644); err != nil {
		t.Fatal(err)
	}

	plan := &Plan{
		Edits: []FileEdit{
			{Path: path, IsDelete: true},
		},
	}
	if err := applyPlan(plan); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("expected file to be deleted, but it still exists")
	}
}

func TestApplyPlan_DeleteNonexistent(t *testing.T) {
	t.Parallel()

	plan := &Plan{
		Edits: []FileEdit{
			{Path: filepath.Join(t.TempDir(), "nonexistent.go"), IsDelete: true},
		},
	}
	err := applyPlan(plan)
	if err == nil {
		t.Error("expected error when deleting non-existent file")
	}
}

func TestApplyPlan_EmptyPlan(t *testing.T) {
	t.Parallel()

	plan := &Plan{}
	if err := applyPlan(plan); err != nil {
		t.Errorf("empty plan should not error: %v", err)
	}
}

func TestApplyPlan_MultipleEdits(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path1 := filepath.Join(dir, "a.go")
	path2 := filepath.Join(dir, "b.go")
	path3 := filepath.Join(dir, "c.go")
	if err := os.WriteFile(path3, []byte("package old\n"), 0644); err != nil {
		t.Fatal(err)
	}

	plan := &Plan{
		Edits: []FileEdit{
			{Path: path1, IsNew: true, Content: "package a\n"},
			{Path: path2, IsNew: true, Content: "package b\n"},
			{Path: path3, IsDelete: true},
		},
	}
	if err := applyPlan(plan); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(path1); err != nil {
		t.Error("a.go should exist")
	}
	if _, err := os.Stat(path2); err != nil {
		t.Error("b.go should exist")
	}
	if _, err := os.Stat(path3); !os.IsNotExist(err) {
		t.Error("c.go should be deleted")
	}
}

func TestApplyPlan_FailedWriteLeavesTreeUntouched(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	src := filepath.Join(dir, "a.go")
	modified := filepath.Join(dir, "b.go")
	if err := os.WriteFile(src, []byte("package p\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modified, []byte("package old\n"), 0644); err != nil {
		t.Fatal(err)
	}

	plan := &Plan{
		Edits: []FileEdit{
			{Path: src, IsDelete: true},
			{Path: modified, Content: "package new\n"},
			{Path: filepath.Join(dir, "missing", "c.go"), Content: "package p\n"},
		},
	}
	if err := applyPlan(plan); err == nil {
		t.Fatal("expected error writing into a missing directory")
	}

	if _, err := os.Stat(src); err != nil {
		t.Errorf("source deleted despite failed apply: %v", err)
	}
	data, err := os.ReadFile(modified)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "package old\n" {
		t.Errorf("b.go = %q, want it unchanged", data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("temp files left behind: %v", entries)
	}
}

func TestApplyPlan_FailedDeleteRollsBack(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	modified := filepath.Join(dir, "a.go")
	deleted := filepath.Join(dir, "b.go")
	for _, p := range []string{modified, deleted} {
		if err := os.WriteFile(p, []byte("package old\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	plan := &Plan{
		Edits: []FileEdit{
			{Path: modified, Content: "package new\n"},
			{Path: filepath.Join(dir, "sub", "dir", "c.go"), IsNew: true, Content: "package p\n"},
			{Path: deleted, IsDelete: true},
			{Path: filepath.Join(dir, "missing.go"), IsDelete: true},
		},
	}
	if err := applyPlan(plan); err == nil {
		t.Fatal("expected error deleting a missing file")
	}

	for _, p := range []string{modified, deleted} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "package old\n" {
			t.Errorf("%s = %q, want it restored", filepath.Base(p), data)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("rollback left files behind: %v", entries)
	}
}

func TestApplyPlan_DirectoryDestination(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	src := filepath.Join(dir, "a.go")
	if err := os.WriteFile(src, []byte("package old\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "z.go", "inner"), 0755); err != nil {
		t.Fatal(err)
	}

	plan := &Plan{
		Edits: []FileEdit{
			{Path: src, Content: "package new\n"},
			{Path: filepath.Join(dir, "z.go"), IsNew: true, Content: "package p\n"},
		},
	}
	if err := applyPlan(plan); err == nil {
		t.Fatal("expected error writing over a directory")
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "package old\n" {
		t.Errorf("a.go = %q, want it unchanged", data)
	}
}

func TestApplyPlan_WritesThroughSymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "real.go")
	link := filepath.Join(dir, "link.go")
	if err := os.WriteFile(target, []byte("package old\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.go", link); err != nil {
		t.Skip("symlinks not supported:", err)
	}

	plan := &Plan{Edits: []FileEdit{{Path: link, Content: "package new\n"}}}
	if err := applyPlan(plan); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Error("link.go was replaced by a regular file")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "package new\n" {
		t.Errorf("real.go = %q, want the new content", data)
	}
}

func TestApplyNewFileAlreadyExists(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target.go")
	if err := os.WriteFile(path, []byte("package original\n"), 0644); err != nil {
		t.Fatal(err)
	}
	err := Apply(&Plan{Edits: []FileEdit{{Path: path, IsNew: true, Content: "package replaced\n"}}})
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("got %v, want existing file error", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "package original\n" {
		t.Fatalf("destination changed: %q, %v", data, err)
	}
}

func TestCompileUnreadableTarget(t *testing.T) {
	t.Parallel()
	ix, dir := loadVerifyModule(t, map[string]string{"a.go": "package p\nfunc G() {}\n"})
	path := filepath.Join(dir, "private.go")
	if err := os.WriteFile(path, []byte("package p\nfunc H() {}\n"), 0000); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); !errors.Is(err, os.ErrPermission) {
		t.Skip("cannot simulate unreadable file")
	}
	_, err := Compile(ix, []Relo{{Ident: ix.FindDef("G", ""), MoveTo: path}}, nil, nil)
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("got %v, want permission error", err)
	}
}

// writeFiles creates each file in files with content "package old\n".
func writeFiles(t *testing.T, files ...string) {
	t.Helper()
	for _, p := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("package old\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// checkContent fails unless path holds want.
func checkContent(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Errorf("%s = %q, want %q", filepath.Base(path), data, want)
	}
}

func TestApplyPlan_ChangedOnDisk(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	first, changed := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")
	writeFiles(t, first, changed)
	if err := os.WriteFile(changed, []byte("package saved\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, del := range []bool{false, true} {
		plan := &Plan{Edits: []FileEdit{
			{Path: first, Content: "package new\n", orig: []byte("package old\n")},
			{Path: changed, Content: "package new\n", IsDelete: del, orig: []byte("package old\n")},
		}}
		err := applyPlan(plan)
		if err == nil || !strings.Contains(err.Error(), "changed on disk") {
			t.Fatalf("delete=%v: got %v, want changed on disk error", del, err)
		}
		checkContent(t, first, "package old\n")
		checkContent(t, changed, "package saved\n")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("files left behind: %v", entries)
	}
}

func TestApplyPlan_SameFileThroughSymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	real := filepath.Join(dir, "y", "b.go")
	writeFiles(t, real)
	if err := os.Mkdir(filepath.Join(dir, "x"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "y", "b.go"), filepath.Join(dir, "x", "a.go")); err != nil {
		t.Skip("symlinks not supported:", err)
	}
	plan := &Plan{Edits: []FileEdit{
		{Path: filepath.Join(dir, "x", "a.go"), Content: "package one\n"},
		{Path: real, Content: "package two\n"},
	}}
	err := applyPlan(plan)
	if err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("got %v, want duplicate file error", err)
	}
	checkContent(t, real, "package old\n")
}

func TestApplyPlan_RollbackAfterPartialInstall(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	modified := filepath.Join(dir, "a.go")
	real := filepath.Join(dir, "real.go")
	link := filepath.Join(dir, "link.go")
	late := filepath.Join(dir, "z.go")
	writeFiles(t, modified, real)
	if err := os.Symlink("real.go", link); err != nil {
		t.Skip("symlinks not supported:", err)
	}

	plan := &Plan{Edits: []FileEdit{
		{Path: modified, Content: "package new\n"},
		{Path: link, Content: "package new\n"},
		{Path: filepath.Join(dir, "sub", "c.go"), IsNew: true, Content: "package p\n"},
		{Path: late, IsNew: true, Content: "package p\n"},
	}}
	// Create the last file after the plan was made.
	if err := os.WriteFile(late, []byte("package late\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := applyPlan(plan); !errors.Is(err, os.ErrExist) {
		t.Fatalf("got %v, want existing file error", err)
	}

	checkContent(t, modified, "package old\n")
	checkContent(t, real, "package old\n")
	checkContent(t, late, "package late\n")
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("link.go is no longer a symlink: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 4 {
		t.Errorf("rollback left files behind: %v", entries)
	}
}

func TestApplyPlan_FailedRestoreKeepsBackup(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	backup := filepath.Join(dir, ".a.go.orig")
	writeFiles(t, backup)
	s := &applyStep{name: "a.go", path: filepath.Join(dir, "gone", "a.go"), backup: backup}
	err := undo([]*applyStep{s})
	if err == nil || !strings.Contains(err.Error(), "original kept at "+strconv.Quote(backup)) {
		t.Fatalf("got %v, want an error naming %s", err, backup)
	}
	if s.backup != backup {
		t.Errorf("backup cleared after failed restore")
	}
	checkContent(t, backup, "package old\n")
}

func TestApplyPlan_PreservesMode(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no permission bits beyond read-only")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte("package old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := applyPlan(&Plan{Edits: []FileEdit{{Path: path, Content: "package new\n"}}}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestApplyPlan_ReadOnlyTarget(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte("package old\n"), 0444); err != nil {
		t.Fatal(err)
	}
	err := applyPlan(&Plan{Edits: []FileEdit{{Path: path, Content: "package new\n"}}})
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("got %v, want read-only error", err)
	}
	checkContent(t, path, "package old\n")
}

func TestApplySaveAtBackup(t *testing.T) {
	t.Parallel()
	for _, del := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "a.go")
		writeFiles(t, path)
		plan := &Plan{Edits: []FileEdit{{Path: path, orig: []byte("package old\n"), Content: "package new\n", IsDelete: del}}}
		err := applyWithBackup(plan, func(src, dst string) error {
			if err := os.WriteFile(src, []byte("package saved\n"), 0644); err != nil {
				return err
			}
			return os.Rename(src, dst)
		})
		if err == nil || !strings.Contains(err.Error(), "changed on disk") {
			t.Fatalf("delete=%v: got %v, want changed on disk error", del, err)
		}
		checkContent(t, path, "package saved\n")
	}
}

func TestSaveAfterBackup(t *testing.T) {
	t.Parallel()
	for _, duringUndo := range []bool{false, true} {
		dir := t.TempDir()
		a, b := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")
		writeFiles(t, a, b)
		plan := &Plan{Edits: []FileEdit{{Path: a, Content: "package new\n"}, {Path: b, IsDelete: true}}}
		err := applyWithBackup(plan, func(src, dst string) error {
			// Apply resolves symlinks and Windows short paths before writing.
			if duringUndo && filepath.Base(src) == "b.go" {
				if err := os.WriteFile(a, []byte("package saved\n"), 0644); err != nil {
					t.Fatal(err)
				}
				return errors.New("stop")
			}
			if err := os.Rename(src, dst); err != nil {
				return err
			}
			if !duringUndo && filepath.Base(src) == "a.go" {
				return os.WriteFile(a, []byte("package saved\n"), 0644)
			}
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "original kept") {
			t.Errorf("duringUndo=%t: %v", duringUndo, err)
		}
		checkContent(t, a, "package saved\n")
		matches, err := filepath.Glob(filepath.Join(dir, ".gorelo.*.orig"))
		if err != nil || len(matches) != 1 {
			t.Errorf("expected a backup, got %v, %v", matches, err)
			continue
		}
		checkContent(t, matches[0], "package old\n")
	}
}

func TestApplyPartialDirectoryCreation(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "new")
	path := filepath.Join(dir, strings.Repeat("x", 300), "file.go")
	if err := applyPlan(&Plan{Edits: []FileEdit{{Path: path, IsNew: true}}}); err == nil {
		t.Skip("filesystem supports long path components")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new directory remained after rollback: %v", err)
	}
}

func TestApplyReplacedWithSameContent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b, other := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go"), filepath.Join(dir, "saved.go")
	writeFiles(t, a, b, other)
	// Stat the handle so Windows records the file ID before the rename.
	// os.Stat can defer looking up the ID until os.SameFile.
	f, err := os.Open(other)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := f.Stat()
	if closeErr := f.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	plan := &Plan{Edits: []FileEdit{{Path: a, Content: "package old\n"}, {Path: b, IsDelete: true}}}
	err = applyWithBackup(plan, func(src, dst string) error {
		if filepath.Base(src) == "b.go" {
			if err := os.Rename(other, a); err != nil {
				t.Fatal(err)
			}
			return errors.New("stop")
		}
		return os.Rename(src, dst)
	})
	if err == nil || !strings.Contains(err.Error(), "original kept") {
		t.Errorf("expected a retained backup, got %v", err)
	}
	got, err := os.Stat(a)
	if err != nil || !os.SameFile(saved, got) {
		t.Errorf("lost replacement: %v", err)
	}
}

func TestApplyCopyFailure(t *testing.T) {
	t.Parallel()
	fail := errors.New("copy failed")
	for _, create := range []bool{false, true} {
		for _, syncFail := range []bool{false, true} {
			path := filepath.Join(t.TempDir(), "a.go")
			if !create {
				writeFiles(t, path)
			}
			ops := fileOps()
			ops.link = func(string, string) error { return errors.ErrUnsupported }
			if syncFail {
				ops.sync = func(*os.File) error { return fail }
			} else {
				ops.write = func(f *os.File, data []byte) (int, error) { n, _ := f.Write(data[:1]); return n, fail }
			}
			err := ops.apply(&Plan{Edits: []FileEdit{{Path: path, Content: "package new\n", IsNew: create}}}, os.Rename)
			if !errors.Is(err, fail) {
				t.Fatalf("expected copy failure, got %v", err)
			}
			if !create {
				checkContent(t, path, "package old\n")
			} else if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("partial file remained: %v", err)
			}
		}
	}
}

func TestApplyLongBase(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), strings.Repeat("x", 250)+".go")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Skip(err)
	}
	if err := applyPlan(&Plan{Edits: []FileEdit{{Path: path, Content: "package new\n"}}}); err != nil {
		t.Fatal(err)
	}
	checkContent(t, path, "package new\n")
}

func TestApplyCleanupFailure(t *testing.T) {
	t.Parallel()
	a := filepath.Join(t.TempDir(), "a.go")
	writeFiles(t, a)
	ops := fileOps()
	fail := errors.New("cleanup failed")
	var removed []string
	ops.remove = func(path string) error { removed = append(removed, path); return fail }
	err := ops.apply(&Plan{Edits: []FileEdit{{Path: a, Content: "package new\n"}}}, os.Rename)
	if !errors.Is(err, fail) || len(removed) != 2 {
		t.Fatalf("removed %v, error %v", removed, err)
	}
	checkContent(t, a, "package new\n")
}

func TestApplyCopyInterruptedBySave(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "a.go")
	writeFiles(t, path)
	ops := fileOps()
	ops.link = func(string, string) error { return errors.ErrUnsupported }
	fail := errors.New("sync failed")
	ops.sync = func(*os.File) error {
		if err := os.WriteFile(path, []byte("package saved\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return fail
	}
	err := ops.apply(&Plan{Edits: []FileEdit{{Path: path, Content: "package new\n"}}}, os.Rename)
	if !errors.Is(err, fail) || !strings.Contains(err.Error(), "original kept") {
		t.Fatalf("expected backup after write failure: %v", err)
	}
	checkContent(t, path, "package saved\n")
}
