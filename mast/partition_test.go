package mast

import (
	"go/parser"
	"go/token"
	"testing"

	"github.com/loov/gorelo/internal/buildtags"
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
		tag, err := buildTag(fset, files[i], f)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, parsedFile{path: files[i], syntax: f, buildTag: tag})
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

func TestPartitionConfigs(t *testing.T) {
	t.Parallel()
	sets := partitionFiles(parseFiles(t,
		"a.go", "package p\n",
		"a_linux.go", "package p\n\nfunc F() {}\n",
		"a_windows.go", "package p\n\nfunc F() {}\n",
		"never.go", "//go:build linux && windows\n\npackage p\n\nfunc F() {}\n",
	))
	// Every configuration is covered once, including those that select
	// only a.go, and the unsatisfiable constraint covers none.
	total := 0
	for _, set := range sets {
		if set.cfgs == nil {
			t.Fatalf("set %v has nil cfgs", set.files)
		}
		total += len(set.cfgs)
		if len(set.files) == 2 && set.files[1].path == "never.go" && len(set.cfgs) != 0 {
			t.Errorf("unsatisfiable set has %d cfgs, want 0", len(set.cfgs))
		}
	}
	if want := len(buildtags.KnownOS) * len(buildtags.KnownArch); total != want {
		t.Errorf("sets cover %d configurations, want %d", total, want)
	}
}

func TestPartitionToolchainTags(t *testing.T) {
	t.Parallel()
	sets := partitionFiles(parseFiles(t,
		"a.go", "package p\n",
		"a_cgo.go", "//go:build cgo\n\npackage p\n\nfunc F() {}\n",
		"a_nocgo.go", "//go:build !cgo\n\npackage p\n\nfunc F() {}\n",
	))
	// Each variant is selected by real configurations, not left to the
	// fallback for constraints nothing satisfies.
	for _, set := range sets {
		if len(set.cfgs) == 0 {
			t.Errorf("set %v covers no configuration", set.files)
		}
	}
	if len(sets) != 2 {
		t.Errorf("got %d sets, want 2", len(sets))
	}
}
