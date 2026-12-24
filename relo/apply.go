package relo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// applyStep is one file of a plan being applied.
type applyStep struct {
	name      string // path as given in the plan
	path      string // file to replace, create or delete; name with symlinks resolved for writes
	tmp       string // staged content
	backup    string // original file, moved aside
	create    bool
	installed fs.FileInfo
	content   string
	orig      []byte // content the plan was computed from, nil if unknown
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
func applyPlan(plan *Plan) error { return applyWithBackup(plan, os.Rename) }

type applyOps struct {
	link   func(string, string) error
	write  func(*os.File, []byte) (int, error)
	sync   func(*os.File) error
	remove func(string) error
}

func fileOps() applyOps {
	return applyOps{link: os.Link, write: (*os.File).Write, sync: (*os.File).Sync, remove: os.Remove}
}

func applyWithBackup(plan *Plan, moveAside func(string, string) error) error {
	return fileOps().apply(plan, moveAside)
}

func (ops applyOps) apply(plan *Plan, moveAside func(string, string) error) (err error) {
	var steps []*applyStep
	var done []*applyStep // steps that changed the tree, in order
	var dirs []string     // directories created, parents first

	defer func() {
		// Once committed, a cleanup error must not trigger rollback
		// or prevent cleanup of subsequent backups.
		failed := err != nil
		var cleanup []error
		remove := func(path string) {
			if e := ops.remove(path); e != nil && !errors.Is(e, fs.ErrNotExist) {
				cleanup = append(cleanup, fmt.Errorf("cleaning up %q: %w", path, e))
			}
		}
		if failed {
			err = errors.Join(err, undo(done))
		}
		for _, s := range steps {
			if s.tmp != "" {
				remove(s.tmp)
			}
			if s.backup != "" && !failed {
				remove(s.backup)
			}
		}
		if failed {
			for i := len(dirs) - 1; i >= 0; i-- {
				remove(dirs[i])
			}
		}
		if len(cleanup) > 0 {
			if !failed {
				cleanup = append([]error{errors.New("changes applied but cleanup failed")}, cleanup...)
			}
			err = errors.Join(err, errors.Join(cleanup...))
		}
	}()

	// Check the file we actually moved aside. A save just before the
	// rename must be restored along with earlier steps on failure.
	backup := func(s *applyStep) error {
		f, err := createTemp(filepath.Dir(s.path), ".gorelo.*.orig", 0600)
		if err != nil {
			return err
		}
		f.Close()
		if err := moveAside(s.path, f.Name()); err != nil {
			return errors.Join(err, ops.remove(f.Name()))
		}
		s.backup = f.Name()
		done = append(done, s)
		if s.orig != nil {
			cur, err := os.ReadFile(s.backup)
			if err != nil {
				return err
			}
			if !bytes.Equal(cur, s.orig) {
				return errors.New("file changed on disk since it was loaded")
			}
		}
		return nil
	}

	var deletes []*applyStep
	seen := make(map[string]bool)
	for _, fe := range plan.Edits {
		s := &applyStep{name: fe.Path, path: fe.Path, create: fe.IsNew, orig: fe.orig, content: fe.Content}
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
			for i := len(missing) - 1; i >= 0; i-- {
				if err := os.Mkdir(missing[i], 0755); err != nil {
					if errors.Is(err, fs.ErrExist) {
						continue
					}
					return fmt.Errorf("creating directory %q: %w", missing[i], err)
				}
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
		tmp, err := createTemp(dir, ".gorelo.*.tmp", perm)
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
		if _, err := os.Lstat(s.path); !s.create && (err == nil || s.orig != nil) {
			if err := backup(s); err != nil {
				return fmt.Errorf("writing %v: %w", s, err)
			}
		}
		s.installed, err = ops.installNew(s.tmp, s.path)
		if err != nil {
			return fmt.Errorf("installing %v: %w", s, err)
		}
		if s.backup == "" {
			done = append(done, s)
		}
	}

	for _, s := range deletes {
		if err := backup(s); err != nil {
			return fmt.Errorf("deleting %v: %w", s, err)
		}
	}
	return nil
}

// undo reverts the steps in done, last first. A backup that cannot be
// restored is kept, and the error names it.
func undo(done []*applyStep) error {
	var errs []error
	for i := len(done) - 1; i >= 0; i-- {
		s := done[i]
		if s.installed != nil {
			if err := s.undoInstall(); err != nil {
				if s.backup != "" {
					err = fmt.Errorf("%w; original kept at %q", err, s.backup)
				}
				errs = append(errs, err)
				continue
			}
		}
		if s.backup != "" {
			if _, err := fileOps().installNew(s.backup, s.path); err != nil {
				errs = append(errs, fmt.Errorf("restoring %v: %w; original kept at %q", s, err, s.backup))
				continue
			}
			if err := os.Remove(s.backup); err != nil {
				errs = append(errs, err)
			}
			s.backup = ""
		}
	}
	return errors.Join(errs...)
}

// Inspect the file actually taken out of the way, since the user may
// have saved a different version since we installed the staged file.
func (s *applyStep) undoInstall() error {
	f, err := createTemp(filepath.Dir(s.path), ".gorelo.*.undo", 0600)
	if err != nil {
		return err
	}
	f.Close()
	if err := os.Rename(s.path, f.Name()); err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	info, err := os.Lstat(f.Name())
	if err == nil && os.SameFile(info, s.installed) && info.Mode() == s.installed.Mode() && info.ModTime().Equal(s.installed.ModTime()) {
		var data []byte
		data, err = os.ReadFile(f.Name())
		if err == nil && string(data) == s.content {
			return os.Remove(f.Name())
		}
	}
	if _, err := fileOps().installNew(f.Name(), s.path); err != nil {
		return fmt.Errorf("restoring %v: %w; updated file kept at %q", s, err, f.Name())
	}
	return errors.Join(fmt.Errorf("file %v changed during apply", s), err, os.Remove(f.Name()))
}

// installNew never replaces a path created after staging or backup.
// On filesystems without hard links, reserve the name exclusively.
func (ops applyOps) installNew(tmp, path string) (fs.FileInfo, error) {
	info, err := os.Lstat(tmp)
	if err != nil {
		return nil, err
	}
	if err := ops.link(tmp, path); err == nil || errors.Is(err, fs.ErrExist) {
		return info, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(tmp)
		if err != nil {
			return nil, err
		}
		return nil, os.Symlink(target, path)
	}
	data, err := os.ReadFile(tmp)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return nil, err
	}
	// The exclusive open already changed the tree. On failure reclaim
	// only the file we created, even if another save replaced its name.
	n, err := ops.write(f, data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = f.Chmod(info.Mode().Perm())
	}
	if err == nil {
		err = ops.sync(f)
	}
	info, statErr := f.Stat()
	if err = errors.Join(err, statErr, f.Close()); err != nil {
		if statErr != nil {
			return nil, err
		}
		partial := applyStep{name: path, path: path, installed: info, content: string(data[:n])}
		return nil, errors.Join(err, partial.undoInstall())
	}
	return info, nil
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
