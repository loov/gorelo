package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"html"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sync/errgroup"

	"github.com/loov/gorelo/mast"
)

//go:embed index.html file.html
var templates embed.FS

//go:embed style.css vendor/open-props/*.min.css
var styleFS embed.FS

var styleCSS = func() []byte {
	// Concatenate open-props modules with our styles into a single CSS blob.
	modules := []string{
		"vendor/open-props/palette.min.css",
		"vendor/open-props/sizes.min.css",
		"vendor/open-props/fonts.min.css",
		"vendor/open-props/borders.min.css",
		"vendor/open-props/shadows.min.css",
		"vendor/open-props/easings.min.css",
		"vendor/open-props/durations.min.css",
		"style.css",
	}
	var buf []byte
	for _, name := range modules {
		data, err := styleFS.ReadFile(name)
		if err != nil {
			panic(err)
		}
		buf = append(buf, data...)
		buf = append(buf, '\n')
	}
	return buf
}()

//go:embed file.js
var fileJS []byte

//go:embed theme.js
var themeJS []byte

//go:embed vendor/jetbrains-mono/JetBrainsMono-Regular.woff2
var fontRegular []byte

//go:embed vendor/jetbrains-mono/JetBrainsMono-Bold.woff2
var fontBold []byte

var tmpl = template.Must(template.ParseFS(templates, "*.html"))

func main() {
	dir := flag.String("dir", ".", "directory to load")
	listen := flag.String("listen", "127.0.0.1:8080", "listen address")
	cpuprofile := flag.String("cpuprofile", "", "write CPU profile to file")
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q, use -dir to select a directory\n", flag.Arg(0))
		os.Exit(2)
	}

	if err := run(*dir, *listen, *cpuprofile); err != nil {
		slog.Error("run failed", "error", err)
		os.Exit(1)
	}
}

// StopCPUProfile waits for the writer but does not return its error.
type profileWriter struct {
	out io.Writer
	err error
}

func (w *profileWriter) Write(data []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.out.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}

func run(dir, listen, cpuprofile string) (err error) {
	if cpuprofile != "" {
		f, createErr := os.Create(cpuprofile)
		if createErr != nil {
			return createErr
		}
		// The profile file is written to; its Close error can carry the
		// final write failure. Register Close first so StopCPUProfile
		// flushes the profile before the file closes.
		defer func() { err = errors.Join(err, f.Close()) }()
		writer := &profileWriter{out: f}
		if err := pprof.StartCPUProfile(writer); err != nil {
			return err
		}
		defer func() { pprof.StopCPUProfile(); err = errors.Join(err, writer.err) }()
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}

	slog.Info("loading packages", "dir", absDir)
	ix, err := mast.Load(&mast.Config{Dir: absDir}, "./...")
	if err != nil {
		return fmt.Errorf("loading packages: %w", err)
	}
	for _, e := range ix.Errors {
		slog.Warn("package load issue", "error", e)
	}
	slog.Info("loaded packages", "count", len(ix.Pkgs)+len(ix.Foreign))

	s := newServer(ix, absDir)

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              listen,
		Handler:           s.handler(listen),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		// WriteTimeout is generous so large file responses can finish.
		WriteTimeout: 5 * time.Minute,
		IdleTimeout:  2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		slog.Info("listening", "url", "http://"+ln.Addr().String())
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	g.Go(func() error {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	})
	return g.Wait()
}

func (s *server) handler(listen string) http.Handler {
	mux := http.NewServeMux()
	// Response write errors below are ignored: a failed write means the
	// client went away, which is not actionable on a local dev server.
	mux.HandleFunc("GET /style.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = w.Write(styleCSS)
	})
	mux.HandleFunc("GET /file.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = w.Write(fileJS)
	})
	mux.HandleFunc("GET /theme.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = w.Write(themeJS)
	})
	serveFont := func(data []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "font/woff2")
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			_, _ = w.Write(data)
		}
	}
	mux.HandleFunc("GET /fonts/JetBrainsMono-Regular.woff2", serveFont(fontRegular))
	mux.HandleFunc("GET /fonts/JetBrainsMono-Bold.woff2", serveFont(fontBold))
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /file", s.handleFile)
	mux.HandleFunc("GET /group", s.handleGroup)

	// The Host check guards a loopback server against DNS rebinding. A
	// non-loopback listen address is a request for remote access, which
	// the check would refuse.
	var handler http.Handler = mux
	if isLoopback(listen) {
		handler = localHostOnly(handler)
	}
	return handler
}

type server struct {
	generation string
	ix         *mast.Index
	dir        string
	groupIDs   map[*mast.Group]int
	groups     map[int]*mast.Group
	idents     map[*ast.Ident]*mast.Ident
	files      map[string]*mast.File // relative path → file
	fileLines  map[string][]string   // absolute path → lines
}

func newServer(ix *mast.Index, dir string) *server {
	s := &server{
		generation: rand.Text(),
		ix:         ix,
		dir:        dir,
		groupIDs:   map[*mast.Group]int{},
		groups:     map[int]*mast.Group{},
		idents:     map[*ast.Ident]*mast.Ident{},
		files:      map[string]*mast.File{},
		fileLines:  map[string][]string{},
	}
	// Assign stable global IDs to every group, in source order.
	nextID := 1
	for _, pkg := range slices.Concat(ix.Pkgs, ix.Foreign) {
		for _, f := range pkg.Files {
			rel := relativePath(dir, f.Path)
			if _, ok := s.files[rel]; !ok {
				s.files[rel] = f
				s.fileLines[f.Path] = strings.Split(strings.TrimSuffix(string(f.Src), "\n"), "\n")
			}
			ast.Inspect(f.Syntax, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				g := ix.Group(id)
				if g == nil {
					return true
				}
				if _, exists := s.groupIDs[g]; !exists {
					s.groupIDs[g] = nextID
					s.groups[nextID] = g
					nextID++
					for _, ident := range g.Idents {
						s.idents[ident.Ident] = ident
					}
				}
				return true
			})
		}
	}
	return s
}

type indexPkg struct {
	Path  string
	Files []indexFile
}

type indexFile struct {
	Rel      string
	BuildTag string
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	var pkgs []indexPkg
	for _, pkg := range slices.Concat(s.ix.Pkgs, s.ix.Foreign) {
		p := indexPkg{Path: pkg.Path}
		for _, f := range pkg.Files {
			p.Files = append(p.Files, indexFile{
				Rel:      relativePath(s.dir, f.Path),
				BuildTag: f.BuildTag,
			})
		}
		pkgs = append(pkgs, p)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(w, "index.html", struct{ Pkgs []indexPkg }{pkgs}); err != nil {
		slog.Error("executing index template", "error", err)
	}
}

type sourceLine struct {
	Num     int
	Content template.HTML
}

func (s *server) handleFile(w http.ResponseWriter, r *http.Request) {
	relPath := r.URL.Query().Get("path")
	if relPath == "" {
		http.Error(w, "missing path parameter", http.StatusBadRequest)
		return
	}

	file := s.files[relPath]
	if file == nil {
		http.Error(w, "file not found in index", http.StatusNotFound)
		return
	}

	// Serve the loaded source: the index's offsets refer to it, not to
	// whatever is on disk now.
	src := file.Src

	// Collect ident spans sorted by position.
	type identSpan struct {
		id        *ast.Ident
		start     int // byte offset in src
		end       int
		group     int // global group ID (0 = untracked)
		kind      string
		qualified int // group of the name after "pkg."
	}

	// Collect qualifier idents: maps qualifier *ast.Ident → group ID of the qualified name.
	qualifierGroup := map[*ast.Ident]int{}

	var spans []identSpan
	ast.Inspect(file.Syntax, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}

		pos := s.ix.Fset.Position(id.Pos())
		endPos := s.ix.Fset.Position(id.End())

		start := pos.Offset
		end := endPos.Offset
		// Parser recovery can insert identifiers with no matching source.
		if start < 0 || end <= start || end > len(src) || string(src[start:end]) != id.Name {
			return true
		}

		g := s.ix.Group(id)
		sp := identSpan{id: id, start: start, end: end}
		if g == nil {
			sp.kind = "untracked"
		} else {
			sp.group = s.groupIDs[g]
			sp.kind = "use"
			if ident := s.idents[id]; ident != nil {
				if ident.Kind == mast.IdentDef {
					sp.kind = "def"
				}
				if ident.Qualifier != nil {
					qualifierGroup[ident.Qualifier] = sp.group
				}
			}
		}
		spans = append(spans, sp)
		return true
	})

	// Mark qualifier spans and extend them to include the "." separator.
	for i := range spans {
		if gid, ok := qualifierGroup[spans[i].id]; ok {
			spans[i].qualified = gid
			if spans[i].group == 0 {
				spans[i].group = gid
			}
			if spans[i].end < len(src) && src[spans[i].end] == '.' {
				spans[i].end++
			}
		}
	}

	sort.Slice(spans, func(i, j int) bool {
		return spans[i].start < spans[j].start
	})

	// Build annotated source lines.
	srcStr := string(src)
	spanIdx := 0

	// renderLine constructs per-span markup by hand instead of via
	// html/template: all interpolated source text goes through
	// html.EscapeString, and cls/group come from internal constants, so
	// the output is safe; a template would re-escape the span tags.
	renderLine := func(lineContent string, lineOffset int) template.HTML {
		var sb strings.Builder
		cursor := lineOffset
		lineEnd := lineOffset + len(lineContent)
		for spanIdx < len(spans) && spans[spanIdx].start < lineEnd {
			sp := spans[spanIdx]
			if sp.start < cursor {
				spanIdx++
				continue
			}
			if sp.start > cursor {
				sb.WriteString(html.EscapeString(srcStr[cursor:sp.start]))
			}
			end := min(sp.end, lineEnd)
			cls := "ident " + sp.kind
			if sp.qualified != 0 {
				cls += " qualifier"
			}
			if sp.group > 0 {
				fmt.Fprintf(&sb, `<span class="%s" data-group="%d" tabindex="0" role="button"`, cls, sp.group)
				if sp.qualified != 0 {
					fmt.Fprintf(&sb, ` data-qualified="%d"`, sp.qualified)
				}
				sb.WriteByte('>')
			} else {
				fmt.Fprintf(&sb, `<span class="%s">`, cls)
			}
			sb.WriteString(html.EscapeString(srcStr[sp.start:end]))
			sb.WriteString(`</span>`)
			cursor = end
			if sp.end <= lineEnd {
				spanIdx++
			} else {
				break
			}
		}
		if cursor < lineEnd {
			sb.WriteString(html.EscapeString(srcStr[cursor:lineEnd]))
		}
		return template.HTML(sb.String())
	}

	var lines []sourceLine
	lineStart := 0
	for i, line := range s.fileLines[file.Path] {
		lines = append(lines, sourceLine{Num: i + 1, Content: renderLine(line, lineStart)})
		lineStart += len(line) + 1
	}

	data := struct {
		Generation string
		Title      string
		Lines      []sourceLine
	}{
		Generation: s.generation,
		Title:      relPath,
		Lines:      lines,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(w, "file.html", data); err != nil {
		slog.Error("executing file template", "error", err)
	}
}

// groupHighlight marks a single referenced identifier within a snippet.
type groupHighlight struct {
	Line int    `json:"line"`
	Col  int    `json:"col"`  // 1-based column in UTF-16 code units, as JS strings index
	Len  int    `json:"len"`  // length of identifier in UTF-16 code units
	Kind string `json:"kind"` // "def" or "use"
}

// groupSnippet is a merged context range, possibly covering multiple references.
type groupSnippet struct {
	ContextStart int              `json:"context_start"` // 1-based
	Context      []string         `json:"context"`
	Highlights   []groupHighlight `json:"highlights"`
}

// groupFile collects all merged snippets for one file.
type groupFile struct {
	File     string         `json:"file"`
	Pkg      string         `json:"pkg"` // package path the file belongs to
	Snippets []groupSnippet `json:"snippets"`
}

// groupResponse is the JSON returned by /group.
type groupResponse struct {
	Name  string      `json:"name"`
	Kind  string      `json:"kind"`
	Pkg   string      `json:"pkg"`
	Files []groupFile `json:"files"`
}

func (s *server) handleGroup(w http.ResponseWriter, r *http.Request) {
	if gen := r.URL.Query().Get("generation"); gen != "" && gen != s.generation {
		http.Error(w, "index changed, reload the page", http.StatusConflict)
		return
	}
	idStr := r.URL.Query().Get("id")
	if idStr == "" {
		http.Error(w, "missing id parameter", http.StatusBadRequest)
		return
	}
	id, err := strconv.Atoi(idStr)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	g, ok := s.groups[id]
	if !ok {
		http.Error(w, "group not found", http.StatusNotFound)
		return
	}

	const contextRadius = 5

	// Collect idents grouped by file path.
	type identInfo struct {
		line   int
		offset int // byte offset in the line
		len    int // length in UTF-16 code units
		kind   string
	}
	byFile := map[string][]identInfo{} // absolute path → idents
	filePkg := map[string]string{}     // absolute path → package path
	var fileOrder []string
	for _, ident := range g.Idents {
		// Unadjusted so //line directives cannot point outside fileLines.
		pos := s.ix.Fset.PositionFor(ident.Ident.Pos(), false)
		path := ident.File.Path
		lines := s.fileLines[path]
		if pos.Line < 1 || pos.Line > len(lines) {
			continue
		}
		lineText := lines[pos.Line-1]
		kind := "use"
		if ident.Kind == mast.IdentDef {
			kind = "def"
		}
		if _, seen := byFile[path]; !seen {
			fileOrder = append(fileOrder, path)
			if ident.File.Pkg != nil {
				filePkg[path] = ident.File.Pkg.Path
			}
		}
		byFile[path] = append(byFile[path], identInfo{
			line:   pos.Line,
			offset: min(max(pos.Column-1, 0), len(lineText)),
			len:    utf16Len(ident.Ident.Name),
			kind:   kind,
		})
	}

	resp := groupResponse{
		Name: g.Name,
		Kind: g.Kind.String(),
		Pkg:  g.Pkg,
	}

	sort.Strings(fileOrder)
	for _, path := range fileOrder {
		idents := byFile[path]
		sort.Slice(idents, func(i, j int) bool {
			if idents[i].line != idents[j].line {
				return idents[i].line < idents[j].line
			}
			return idents[i].offset < idents[j].offset
		})
		fileLines := s.fileLines[path]

		// Merge overlapping context ranges.
		gf := groupFile{File: relativePath(s.dir, path), Pkg: filePkg[path]}
		var cur *groupSnippet
		curEnd := 0 // exclusive 0-based end of current snippet

		// Convert each prefix once, even on long lines with many references.
		var line, offset, col int
		for _, id := range idents {
			if line != id.line {
				line, offset, col = id.line, 0, 1
			}
			col += utf16Len(fileLines[line-1][offset:id.offset])
			offset = id.offset
			start := max(id.line-1-contextRadius, 0)
			end := min(id.line-1+contextRadius+1, len(fileLines))

			if cur != nil && start <= curEnd {
				// Overlaps — extend current snippet.
				if end > curEnd {
					cur.Context = append(cur.Context, fileLines[curEnd:end]...)
					curEnd = end
				}
			} else {
				// Start new snippet.
				if cur != nil {
					gf.Snippets = append(gf.Snippets, *cur)
				}
				cur = &groupSnippet{
					ContextStart: start + 1,
					Context:      append([]string{}, fileLines[start:end]...),
				}
				curEnd = end
			}
			cur.Highlights = append(cur.Highlights, groupHighlight{Line: id.line, Col: col, Len: id.len, Kind: id.kind})
		}
		if cur != nil {
			gf.Snippets = append(gf.Snippets, *cur)
		}

		resp.Files = append(resp.Files, gf)
	}

	w.Header().Set("Content-Type", "application/json")
	// Encode errors after headers are sent mean the client went away,
	// which is not actionable on a local dev server.
	_ = json.NewEncoder(w).Encode(resp)
}

// isLoopback reports whether the listen address only accepts
// connections from this machine.
func isLoopback(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	return loopbackHost(host)
}

func loopbackHost(host string) bool {
	if host == "localhost" || host == "[::1]" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// localHostOnly rejects requests whose Host header is not a loopback
// name, so a DNS-rebinding page cannot read source through the browser.
func localHostOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if loopbackHost(host) {
			next.ServeHTTP(w, r)
		} else {
			http.Error(w, "forbidden host", http.StatusForbidden)
		}
	})
}

// utf16Len returns the length of s in UTF-16 code units, which is how
// JavaScript measures and indexes strings.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

func relativePath(base, full string) string {
	rel, err := filepath.Rel(base, full)
	if err != nil {
		return full
	}
	return filepath.ToSlash(rel)
}
