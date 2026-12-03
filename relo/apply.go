package relo

import (
	"fmt"
	"os"
	"path/filepath"
)

// applyPlan writes all file edits to disk (phase 9).
//
// Every new or modified file is first written to a temp file next to its
// destination, so a write failure leaves the tree untouched. The temp
// files are then renamed into place, and deletions run last so a moved
// declaration is never removed from its source before the target exists.
func applyPlan(plan *Plan) error {
	type staged struct{ tmp, path string }
	var writes []staged
	defer func() {
		for _, w := range writes {
			os.Remove(w.tmp)
		}
	}()

	for _, fe := range plan.Edits {
		if fe.IsDelete {
			continue
		}
		dir := filepath.Dir(fe.Path)
		if fe.IsNew {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return fmt.Errorf("creating directory %q: %w", dir, err)
			}
		}
		tmp, err := os.CreateTemp(dir, "."+filepath.Base(fe.Path)+".*.tmp")
		if err != nil {
			return fmt.Errorf("writing %q: %w", fe.Path, err)
		}
		writes = append(writes, staged{tmp: tmp.Name(), path: fe.Path})
		_, err = tmp.WriteString(fe.Content)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			mode := os.FileMode(0644)
			if fi, statErr := os.Stat(fe.Path); statErr == nil {
				mode = fi.Mode().Perm()
			}
			err = os.Chmod(tmp.Name(), mode)
		}
		if err != nil {
			return fmt.Errorf("writing %q: %w", fe.Path, err)
		}
	}

	for _, w := range writes {
		if err := os.Rename(w.tmp, w.path); err != nil {
			return fmt.Errorf("writing %q: %w", w.path, err)
		}
	}

	for _, fe := range plan.Edits {
		if !fe.IsDelete {
			continue
		}
		if err := os.Remove(fe.Path); err != nil {
			return fmt.Errorf("deleting %q: %w", fe.Path, err)
		}
	}
	return nil
}
