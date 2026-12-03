package mast_test

import (
	"os"
	"path/filepath"
	"testing"
)

// writeModule writes files (slash-separated relative path to content) into
// a fresh temporary directory and returns its absolute path. A go.mod for
// module "m" is added unless files provides one.
func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if _, ok := files["go.mod"]; !ok {
		files["go.mod"] = "module m\n\ngo 1.27\n"
	}
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
