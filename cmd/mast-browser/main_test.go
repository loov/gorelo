package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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

	s := newServer(ix, dir)
	w := httptest.NewRecorder()
	s.handleFile(w, httptest.NewRequest(http.MethodGet, "/file?path=a.go", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if body := w.Body.String(); !strings.Contains(body, "Loaded") || strings.Contains(body, "Edited") {
		t.Errorf("body does not show the loaded source:\n%s", body)
	}
}

func loadTestServer(t testing.TB, src string) *server {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.21\n",
		"a.go":   src,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := mast.Load(&mast.Config{Dir: dir}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	return newServer(ix, dir)
}

func TestHandleFileEscapesSource(t *testing.T) {
	s := loadTestServer(t, "package m\n\n// <script>alert(1)</script>\nvar x = \"<script>\"\n")
	w := httptest.NewRecorder()
	s.handleFile(w, httptest.NewRequest(http.MethodGet, "/file?path=a.go", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	body := w.Body.String()
	if strings.Contains(body, "<script>alert") || strings.Contains(body, `"<script>"`) {
		t.Errorf("source not escaped:\n%s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Errorf("escaped comment missing:\n%s", body)
	}
}

func TestHandleGroup(t *testing.T) {
	src := "package m\n\nfunc Foo() {}\n\nvar _, _ = \"h\u00e9\U0001D538\", Foo\n" +
		strings.Repeat("\n", 20) + "var _ = Foo\n"
	s := loadTestServer(t, src)

	var gid int
	for g, id := range s.groupIDs {
		if g.Name == "Foo" {
			gid = id
		}
	}
	if gid == 0 {
		t.Fatal("no group for Foo")
	}

	w := httptest.NewRecorder()
	s.handleGroup(w, httptest.NewRequest(http.MethodGet, "/group?id="+strconv.Itoa(gid), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var resp groupResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Files) != 1 || resp.Files[0].File != "a.go" {
		t.Fatalf("files = %+v", resp.Files)
	}
	snippets := resp.Files[0].Snippets
	if len(snippets) != 2 {
		t.Fatalf("got %d snippets, want the nearby references merged into one: %+v", len(snippets), snippets)
	}
	want := []groupHighlight{
		{Line: 3, Col: 6, Len: 3, Kind: "def"},
		// "h", "é" and the surrogate pair are 4 UTF-16 units but 7 bytes.
		{Line: 5, Col: 20, Len: 3, Kind: "use"},
	}
	if got := snippets[0].Highlights; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("highlights = %+v, want %+v", got, want)
	}
	if snippets[0].ContextStart != 1 || len(snippets[0].Context) != 10 {
		t.Errorf("first snippet starts at %d with %d lines", snippets[0].ContextStart, len(snippets[0].Context))
	}
	if got := snippets[1].Highlights; len(got) != 1 || got[0].Line != 26 {
		t.Errorf("second snippet highlights = %+v", got)
	}

	for _, tt := range []struct {
		query string
		want  int
	}{
		{"", http.StatusBadRequest},
		{"id=x", http.StatusBadRequest},
		{"id=999999", http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		s.handleGroup(w, httptest.NewRequest(http.MethodGet, "/group?"+tt.query, nil))
		if w.Code != tt.want {
			t.Errorf("%q: status %d, want %d", tt.query, w.Code, tt.want)
		}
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
		{"127.0.0.2:8080", http.StatusOK},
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

func TestQualifierGroups(t *testing.T) {
	t.Parallel()
	s := loadTestServer(t, "package m\nimport p \"fmt\"\nfunc F(){p.Print();p.Println()}\n")
	w := httptest.NewRecorder()
	s.handleFile(w, httptest.NewRequest(http.MethodGet, "/file?path=a.go", nil))
	for g, id := range s.groupIDs {
		if g.Name == "p" {
			if strings.Count(w.Body.String(), `data-group="`+strconv.Itoa(id)+`"`) != 3 {
				t.Errorf("alias and uses must share group %d: %s", id, w.Body)
			}
			return
		}
	}
	t.Fatal("missing import group")
}

func BenchmarkGroupLongLine(b *testing.B) {
	s := loadTestServer(b, "package m\nfunc Foo(){}\nfunc F(){"+strings.Repeat("Foo();", 4000)+"}\n")
	for g, id := range s.groupIDs {
		if g.Name != "Foo" {
			continue
		}
		req := httptest.NewRequest(http.MethodGet, "/group?id="+strconv.Itoa(id), nil)
		for b.Loop() {
			s.handleGroup(httptest.NewRecorder(), req)
		}
		return
	}
	b.Fatal("missing Foo")
}

func TestGeneratorReferences(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for file, src := range map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.21\n",
		"z.go":   "package m\nfunc F() {}\n",
		"gen.go": "//go:build ignore\n\npackage main\nimport \"example.com/m\"\nfunc main(){m.F()}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := mast.Load(&mast.Config{Dir: dir}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(ix, dir)
	w := httptest.NewRecorder()
	s.handleIndex(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(w.Body.String(), "gen.go") {
		t.Error("generator missing from index")
	}
	w = httptest.NewRecorder()
	s.handleFile(w, httptest.NewRequest(http.MethodGet, "/file?path=gen.go", nil))
	if w.Code != http.StatusOK {
		t.Errorf("generator status = %d", w.Code)
	}
	for g, gid := range s.groupIDs {
		if g.Name != "F" {
			continue
		}
		w = httptest.NewRecorder()
		s.handleGroup(w, httptest.NewRequest(http.MethodGet, "/group?id="+strconv.Itoa(gid), nil))
		var resp groupResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Files) != 2 || resp.Files[0].File != "gen.go" || resp.Files[1].File != "z.go" {
			t.Errorf("references = %v, want gen.go then z.go", resp.Files)
		}
		return
	}
	t.Fatal("missing group for F")
}

func TestRecoveredParameterSource(t *testing.T) {
	t.Parallel()
	// Recovery inserts a synthetic blank identifier at the start of time.Time.
	const line = "func F(x int, time.Time){}"
	s := loadTestServer(t, "package m\nimport \"time\"\n"+line+"\n")
	w := httptest.NewRecorder()
	s.handleFile(w, httptest.NewRequest(http.MethodGet, "/file?path=a.go", nil))
	plain := regexp.MustCompile("<[^>]+>").ReplaceAllString(w.Body.String(), "")
	if !strings.Contains(plain, line) {
		t.Errorf("rendered source missing %q in %s", line, plain)
	}
}

func TestIndependentHandlers(t *testing.T) {
	t.Parallel()
	for range 2 {
		s := loadTestServer(t, "package m\n")
		w := httptest.NewRecorder()
		s.handler("127.0.0.2:0").ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.2/", nil))
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
}

func TestPhysicalLines(t *testing.T) {
	t.Parallel()
	s := loadTestServer(t, "package m\n\nvar A int\n")
	if got := len(s.fileLines[filepath.Join(s.dir, "a.go")]); got != 3 {
		t.Fatalf("got %d lines", got)
	}
}

func TestStaleGroup(t *testing.T) {
	t.Parallel()
	a := loadTestServer(t, "package m\nvar A int\n")
	b := loadTestServer(t, "package m\nvar B int\n")
	w := httptest.NewRecorder()
	a.handleFile(w, httptest.NewRequest("GET", "/file?path=a.go", nil))
	if !strings.Contains(w.Body.String(), a.generation) {
		t.Fatal("missing generation")
	}
	w = httptest.NewRecorder()
	b.handleGroup(w, httptest.NewRequest("GET", "/group?id=1&generation="+a.generation, nil))
	if w.Code != http.StatusConflict {
		t.Fatal(w.Code)
	}
}

func TestProfileWriteFailure(t *testing.T) {
	t.Parallel()
	r, w := io.Pipe()
	r.Close()
	defer w.Close()
	out := &profileWriter{out: w}
	for range 2 {
		if _, err := out.Write([]byte("data")); err != io.ErrClosedPipe || out.err != err {
			t.Fatalf("got %v, stored %v", err, out.err)
		}
	}
}
