package mast

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDerivedTypeKeepsFieldOwner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":        "module m\n\ngo 1.27\n",
		"types.go":      "package m\ntype Config struct{ Host string }\n",
		"other_test.go": "package m\ntype Y Config\ntype Z = Config\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := Load(&Config{Dir: dir}, ".")
	if err != nil {
		t.Fatal(err)
	}
	host := ix.FindFieldDef("Config", "Host", "")
	if host == nil || ix.groupsByKey[objectKey{PkgPath: "m", Receiver: "Config", Name: "Host"}] != ix.Group(host) {
		t.Error("Config.Host lost its declaring owner")
	}
}
