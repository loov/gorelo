package relo

import (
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
	done   bool // path has been replaced or deleted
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
// succeeded; when a step fails, the backups are restored and the files
// and directories the plan created are removed again.
//
// A read-only file is refused. A written path that is a symlink is
// followed: the link stays and its target receives the new content. A
// deleted symlink is removed itself. Replaced files keep
// their permission bits but not their owner, extended attributes or
// other hard links; new files get 0666 minus the umask. Directories
// emptied by deletions are left in place.
func applyPlan(plan *Plan) (err error) {
	var steps []*applyStep
	var dirs []string // directories created, parents first

	defer func() {
		if err != nil {
			for i := len(steps) - 1; i >= 0; i-- {
				s := steps[i]
				if !s.done {
					continue
				}
				var rerr error
				if s.backup != "" {
					rerr = os.Rename(s.backup, s.path)
				} else {
					rerr = os.Remove(s.path)
				}
				if rerr != nil {
					err = errors.Join(err, fmt.Errorf("restoring %v: %w", s, rerr))
				} else {
					s.backup = ""
				}
			}
		}
		for _, s := range steps {
			if s.tmp != "" {
				os.Remove(s.tmp)
			}
			if s.backup != "" && (err == nil || !s.done) {
				os.Remove(s.backup)
			}
		}
		if err != nil {
			for i := len(dirs) - 1; i >= 0; i-- {
				os.Remove(dirs[i])
			}
		}
	}()

	// backup moves s.path aside so that it can be restored.
	backup := func(s *applyStep) error {
		f, err := createTemp(filepath.Dir(s.path), "."+filepath.Base(s.path)+".*.orig", 0600)
		if err != nil {
			return err
		}
		f.Close()
		s.backup = f.Name()
		return os.Rename(s.path, s.backup)
	}

	var deletes []*applyStep
	for _, fe := range plan.Edits {
		s := &applyStep{name: fe.Path, path: fe.Path, create: fe.IsNew}
		if real, err := filepath.EvalSymlinks(fe.Path); err == nil && !fe.IsDelete && !fe.IsNew {
			s.path = real
		}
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
			// Link installs the staged file atomically without replacing a late arrival.
			if err := os.Link(s.tmp, s.path); err != nil {
				return fmt.Errorf("creating %v: %w", s, err)
			}
			s.done = true
			continue
		}
		if _, err := os.Lstat(s.path); err == nil {
			if err := backup(s); err != nil {
				return fmt.Errorf("writing %v: %w", s, err)
			}
		}
		if err := os.Rename(s.tmp, s.path); err != nil {
			if s.backup != "" {
				os.Rename(s.backup, s.path)
				s.backup = ""
			}
			return fmt.Errorf("writing %v: %w", s, err)
		}
		s.tmp = ""
		s.done = true
	}

	for _, s := range deletes {
		if err := backup(s); err != nil {
			return fmt.Errorf("deleting %v: %w", s, err)
		}
		s.done = true
	}
	return nil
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
