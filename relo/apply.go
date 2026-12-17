package relo

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// applyStep is one file of a plan being applied.
type applyStep struct {
	name   string // path as given in the plan
	path   string // file to replace, create or delete; name with symlinks resolved for writes
	tmp    string // staged content, renamed to path
	backup string // original file, moved aside
	create bool
	orig   []byte // content the plan was computed from, nil if unknown
}

// String quotes the plan's path, and the resolved path when it differs.
func (s *applyStep) String() string {
	if s.path == s.name {
		return strconv.Quote(s.name)
	}
	return fmt.Sprintf("%q (%q)", s.name, s.path)
}

// applyPlan writes all file edits to disk (phase 9).
//
// Every new or modified file is first written to a temp file next to its
// destination, so a write failure leaves the tree untouched. The temp
// files are then installed, and deletions run last so a moved
// declaration is never removed from its source before the target exists.
// Replaced and deleted files are kept as backups until every step has
// succeeded; when a step fails, the steps taken so far are undone in
// reverse order and the directories the plan created are removed again.
//
// A file whose content no longer matches what the plan was computed
// from is refused, as is a read-only one. A written path that is a
// symlink is followed: the link stays and its target receives the new
// content. A deleted symlink is removed itself. Replaced files keep
// their permission bits but not their owner, extended attributes or
// other hard links; new files get 0666 minus the umask. Directories
// emptied by deletions are left in place.
func applyPlan(plan *Plan) (err error) {
	var steps []*applyStep
	var done []*applyStep // steps that changed the tree, in order
	var dirs []string     // directories created, parents first

	defer func() {
		if err != nil {
			err = errors.Join(err, undo(done))
		}
		for _, s := range steps {
			if s.tmp != "" {
				os.Remove(s.tmp)
			}
			if s.backup != "" && err == nil {
				os.Remove(s.backup)
			}
		}
		if err != nil {
			for i := len(dirs) - 1; i >= 0; i-- {
				os.Remove(dirs[i])
			}
		}
	}()

	// backup checks s.path and moves it aside so that it can be restored.
	backup := func(s *applyStep) error {
		if s.orig != nil {
			cur, err := os.ReadFile(s.path)
			if err != nil {
				return err
			}
			if !bytes.Equal(cur, s.orig) {
				return errors.New("file changed on disk since it was loaded")
			}
		}
		f, err := createTemp(filepath.Dir(s.path), "."+filepath.Base(s.path)+".*.orig", 0600)
		if err != nil {
			return err
		}
		f.Close()
		if err := os.Rename(s.path, f.Name()); err != nil {
			os.Remove(f.Name())
			return err
		}
		s.backup = f.Name()
		return nil
	}

	var deletes []*applyStep
	seen := make(map[string]bool)
	for _, fe := range plan.Edits {
		s := &applyStep{name: fe.Path, path: fe.Path, create: fe.IsNew, orig: fe.orig}
		if real, err := filepath.EvalSymlinks(fe.Path); err == nil && !fe.IsDelete && !fe.IsNew {
			s.path = real
		}
		if seen[s.path] {
			return fmt.Errorf("writing %v: file is edited more than once", s)
		}
		seen[s.path] = true
		fi, statErr := os.Stat(s.path)
		if statErr == nil && fi.IsDir() {
			return fmt.Errorf("writing %v: is a directory", s)
		}
		if statErr == nil && !fe.IsNew && fi.Mode().Perm()&0200 == 0 {
			return fmt.Errorf("writing %v: file is read-only", s)
		}
		steps = append(steps, s)
		if fe.IsDelete {
			deletes = append(deletes, s)
			continue
		}

		dir := filepath.Dir(s.path)
		if fe.IsNew {
			var missing []string
			for d := dir; ; d = filepath.Dir(d) {
				if _, err := os.Stat(d); err == nil || d == filepath.Dir(d) {
					break
				}
				missing = append(missing, d)
			}
			if err := os.MkdirAll(dir, 0755); err != nil {
				return fmt.Errorf("creating directory %q: %w", dir, err)
			}
			for i := len(missing) - 1; i >= 0; i-- {
				dirs = append(dirs, missing[i])
			}
		}
		// A new file gets 0666 minus the umask. A replacement starts
		// with the original's bits, so the umask can only narrow them,
		// and gets them back exactly once written.
		perm := fs.FileMode(0666)
		if statErr == nil {
			perm = fi.Mode().Perm()
		}
		tmp, err := createTemp(dir, "."+filepath.Base(s.path)+".*.tmp", perm)
		if err != nil {
			return fmt.Errorf("writing %v: %w", s, err)
		}
		s.tmp = tmp.Name()
		_, err = tmp.WriteString(fe.Content)
		if err == nil {
			err = tmp.Sync()
		}
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil && statErr == nil {
			err = os.Chmod(s.tmp, fi.Mode().Perm())
		}
		if err != nil {
			return fmt.Errorf("writing %v: %w", s, err)
		}
	}

	for _, s := range steps {
		if s.tmp == "" {
			continue
		}
		if s.create {
			if err := installNew(s.tmp, s.path); err != nil {
				return fmt.Errorf("creating %v: %w", s, err)
			}
			done = append(done, s)
			continue
		}
		if _, err := os.Lstat(s.path); err == nil || s.orig != nil {
			if err := backup(s); err != nil {
				return fmt.Errorf("writing %v: %w", s, err)
			}
			done = append(done, s)
		}
		if err := os.Rename(s.tmp, s.path); err != nil {
			return fmt.Errorf("writing %v: %w", s, err)
		}
		s.tmp = ""
		if s.backup == "" {
			done = append(done, s)
		}
	}

	for _, s := range deletes {
		if err := backup(s); err != nil {
			return fmt.Errorf("deleting %v: %w", s, err)
		}
		done = append(done, s)
	}
	return nil
}

// undo reverts the steps in done, last first. A backup that cannot be
// restored is kept, and the error names it.
func undo(done []*applyStep) error {
	var errs []error
	for i := len(done) - 1; i >= 0; i-- {
		s := done[i]
		if s.backup == "" {
			if err := os.Remove(s.path); err != nil {
				errs = append(errs, fmt.Errorf("removing %v: %w", s, err))
			}
			continue
		}
		if err := os.Rename(s.backup, s.path); err != nil {
			errs = append(errs, fmt.Errorf("restoring %v: %w; original kept at %q", s, err, s.backup))
			continue
		}
		s.backup = ""
	}
	return errors.Join(errs...)
}

// installNew moves the staged file tmp to path without replacing a file
// that appeared there since the plan was made. It links when it can,
// which is atomic, and otherwise checks that path is free and renames,
// for file systems without hard links. The rename can still replace a
// file created between the check and the rename.
func installNew(tmp, path string) error {
	err := os.Link(tmp, path)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	if _, lerr := os.Lstat(path); !errors.Is(lerr, fs.ErrNotExist) {
		if lerr == nil {
			return fmt.Errorf("%w: %w", err, fs.ErrExist)
		}
		return err
	}
	return os.Rename(tmp, path)
}

// createTemp is os.CreateTemp with a chosen permission, which the umask
// then restricts.
func createTemp(dir, pattern string, perm fs.FileMode) (*os.File, error) {
	for range 100 {
		name := filepath.Join(dir, strings.Replace(pattern, "*", strconv.FormatUint(rand.Uint64(), 36), 1))
		f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
		if !errors.Is(err, fs.ErrExist) {
			return f, err
		}
	}
	return nil, fmt.Errorf("creating temp file in %q: too many collisions", dir)
}
