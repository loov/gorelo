package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUTF16Len(t *testing.T) {
	t.Parallel()

	line := `x := "héllo"; Foo()`
	byteCol := strings.Index(line, "Foo")
	if got, want := utf16Len(line[:byteCol]), 14; got != want {
		t.Errorf("utf16Len(prefix) = %d, want %d", got, want)
	}

	tests := []struct {
		s    string
		want int
	}{
		{"", 0},
		{"Foo", 3},
		{"café", 4},
		{"𝔸x", 3}, // outside the BMP: a surrogate pair
	}
	for _, tt := range tests {
		if got := utf16Len(tt.s); got != tt.want {
			t.Errorf("utf16Len(%q) = %d, want %d", tt.s, got, tt.want)
		}
	}
}

func TestRelativePath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		base, full string
		want       string
	}{
		{"/proj", "/proj/src/a.go", "src/a.go"},
		{"/proj", "/proj/a.go", "a.go"},
		{"/proj/pkg", "/proj/pkg/sub/b.go", "sub/b.go"},
	}
	for _, tt := range tests {
		base := filepath.FromSlash(tt.base)
		full := filepath.FromSlash(tt.full)
		got := relativePath(base, full)
		if got != tt.want {
			t.Errorf("relativePath(%q, %q) = %q, want %q", base, full, got, tt.want)
		}
	}
}
