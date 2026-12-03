package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
)

func TestIsLoopback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		listen string
		want   bool
	}{
		{"127.0.0.1:8080", true},
		{"localhost:8080", true},
		{"[::1]:8080", true},
		{":8080", false},
		{"0.0.0.0:8080", false},
		{"192.168.1.5:8080", false},
	}
	for _, tt := range tests {
		if got := isLoopback(tt.listen); got != tt.want {
			t.Errorf("isLoopback(%q) = %v, want %v", tt.listen, got, tt.want)
		}
	}
}

func TestHandleFileServesLoadedSource(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/m\n\ngo 1.21\n")
	write("a.go", "package m\n\nfunc Loaded() {}\n")

	ix, err := mast.Load(&mast.Config{Dir: dir}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	// Edits after loading must not shift the spans served for the file.
	write("a.go", "package m\n\nfunc Edited() {}\n")

	s := &server{ix: ix, dir: dir, groupIDs: map[*mast.Group]int{}, groups: map[int]*mast.Group{}}
	w := httptest.NewRecorder()
	s.handleFile(w, httptest.NewRequest(http.MethodGet, "/file?path=a.go", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if body := w.Body.String(); !strings.Contains(body, "Loaded") || strings.Contains(body, "Edited") {
		t.Errorf("body does not show the loaded source:\n%s", body)
	}
}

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
