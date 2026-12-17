package mast

import (
	"go/parser"
	"go/token"
	"testing"
)

// parseFiles parses name-to-source pairs into parsedFiles.
func parseFiles(t *testing.T, files ...string) []parsedFile {
	t.Helper()
	fset := token.NewFileSet()
	var out []parsedFile
	for i := 0; i < len(files); i += 2 {
		f, err := parser.ParseFile(fset, files[i], files[i+1], parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, parsedFile{path: files[i], syntax: f, buildTag: buildTag(files[i], f)})
	}
	return out
}

func TestPartitionRepeatedInit(t *testing.T) {
	t.Parallel()
	sets := partitionFiles(parseFiles(t,
		"a.go", "package p\n\nvar x int\n",
		"a_linux.go", "package p\n\nfunc init() { x = 1 }\n\nvar _ = x\n",
		"a_windows.go", "package p\n\nfunc init() { x = 2 }\n\nvar _ = x\n",
	))
	if len(sets) != 1 {
		t.Errorf("got %d sets, want 1: init and _ do not conflict", len(sets))
	}
}
