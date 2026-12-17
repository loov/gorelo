package main

import (
	"path/filepath"
	"testing"

	"github.com/loov/gorelo/mast"
)

func TestMatchSource(t *testing.T) {
	absDir := filepath.FromSlash("/m")
	pkg := &mast.Package{Path: "example.com/m/pkg"}
	file := &mast.File{Path: filepath.FromSlash("/m/pkg/db_test.go"), Pkg: pkg}

	tests := []struct {
		pattern string
		want    bool
	}{
		{"", true},
		{"example.com/m/pkg", true},       // import path
		{"example.com/m", false},          // not a prefix match
		{"db_test.go", true},              // file suffix
		{"pkg/db_test.go", true},          // longer suffix
		{"b_test.go", false},              // suffix only at a path boundary
		{"*_test.go", true},               // glob on the base name
		{"*.txt", false},                  // glob on the base name
		{"pkg/*.go", true},                // glob on the path from absDir
		{"./pkg/*.go", true},              // cleaned before matching
		{"other/*.go", false},             // other directory
		{"*/db_test.go", true},            // glob in the directory part
		{"example.com/m/pkg/*.go", false}, // globs match paths, not import paths
	}
	for _, tt := range tests {
		if got := matchSource(file, pkg, tt.pattern, absDir); got != tt.want {
			t.Errorf("matchSource(%q) = %v, want %v", tt.pattern, got, tt.want)
		}
	}
}
