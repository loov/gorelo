package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalHostOnly(t *testing.T) {
	t.Parallel()

	h := localHostOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	tests := []struct {
		host string
		want int
	}{
		{"localhost", http.StatusOK},
		{"localhost:8080", http.StatusOK},
		{"127.0.0.1:8080", http.StatusOK},
		{"[::1]:8080", http.StatusOK},
		{"[::1]", http.StatusOK},
		{"evil.example:8080", http.StatusForbidden},
		{"evil.example", http.StatusForbidden},
		{"localhost.evil.example:8080", http.StatusForbidden},
		{"", http.StatusForbidden},
	}
	for _, tt := range tests {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = tt.host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tt.want {
			t.Errorf("Host %q: status %d, want %d", tt.host, w.Code, tt.want)
		}
	}
}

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
