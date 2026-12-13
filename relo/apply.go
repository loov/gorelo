package relo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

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
// A written path that is a symlink is followed: the link stays and its
// target receives the new content. A deleted symlink is removed itself.
func applyPlan(plan *Plan) (err error) {
	type step struct {
		tmp    string // staged content, renamed to path
		path   string // file to replace, create or delete
		backup string // original file, moved aside
		create bool
		done   bool // path has been replaced or deleted
	}
	var steps []*step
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
					err = errors.Join(err, fmt.Errorf("restoring %q: %w", s.path, rerr))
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
	backup := func(s *step) error {
		f, err := os.CreateTemp(filepath.Dir(s.path), "."+filepath.Base(s.path)+".*.orig")
		if err != nil {
			return err
		}
		f.Close()
		s.backup = f.Name()
		return os.Rename(s.path, s.backup)
	}

	var deletes []*step
	for _, fe := range plan.Edits {
		path := fe.Path
		if real, err := filepath.EvalSymlinks(path); err == nil && !fe.IsDelete && !fe.IsNew {
			path = real
		}
		fi, statErr := os.Stat(path)
		if statErr == nil && fi.IsDir() {
			return fmt.Errorf("writing %q: is a directory", fe.Path)
		}
		s := &step{path: path, create: fe.IsNew}
		steps = append(steps, s)
		if fe.IsDelete {
			deletes = append(deletes, s)
			continue
		}

		dir := filepath.Dir(path)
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
		tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
		if err != nil {
			return fmt.Errorf("writing %q: %w", fe.Path, err)
		}
		s.tmp = tmp.Name()
		_, err = tmp.WriteString(fe.Content)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			mode := os.FileMode(0644)
			if statErr == nil {
				mode = fi.Mode().Perm()
			}
			err = os.Chmod(s.tmp, mode)
		}
		if err != nil {
			return fmt.Errorf("writing %q: %w", fe.Path, err)
		}
	}

	for _, s := range steps {
		if s.tmp == "" {
			continue
		}
		if s.create {
			// Link installs the staged file atomically without replacing a late arrival.
			if err := os.Link(s.tmp, s.path); err != nil {
				return fmt.Errorf("creating %q: %w", s.path, err)
			}
			s.done = true
			continue
		}
		if _, err := os.Lstat(s.path); err == nil {
			if err := backup(s); err != nil {
				return fmt.Errorf("writing %q: %w", s.path, err)
			}
		}
		if err := os.Rename(s.tmp, s.path); err != nil {
			if s.backup != "" {
				os.Rename(s.backup, s.path)
				s.backup = ""
			}
			return fmt.Errorf("writing %q: %w", s.path, err)
		}
		s.tmp = ""
		s.done = true
	}

	for _, s := range deletes {
		if err := backup(s); err != nil {
			return fmt.Errorf("deleting %q: %w", s.path, err)
		}
		s.done = true
	}
	return nil
}
