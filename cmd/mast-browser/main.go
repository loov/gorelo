package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"html"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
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

	if err := run(*dir, *listen, *cpuprofile); err != nil {
		slog.Error("run failed", "error", err)
		os.Exit(1)
	}
}

func run(dir, listen, cpuprofile string) (err error) {
	if cpuprofile != "" {
		f, createErr := os.Create(cpuprofile)
		if createErr != nil {
			return createErr
		}
		// The profile file is written to; its Close error can carry the
		// final write failure. Deferred after StopCPUProfile so the
		// profile is flushed before closing.
		defer func() { err = errors.Join(err, f.Close()) }()
		if err := pprof.StartCPUProfile(f); err != nil {
			return err
		}
		defer pprof.StopCPUProfile()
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
	slog.Info("loaded packages", "count", len(ix.Pkgs))

	s := &server{
		ix:       ix,
		dir:      absDir,
		groupIDs: map[*mast.Group]int{},
		groups:   map[int]*mast.Group{},
	}
	// Assign stable global IDs to every group.
	nextID := 1
	for _, pkg := range ix.Pkgs {
		for _, f := range pkg.Files {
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
				}
				return true
			})
		}
	}
	// Cache file lines for context snippets.
	s.fileLines = map[string][]string{}
	for _, pkg := range ix.Pkgs {
		for _, f := range pkg.Files {
			if _, ok := s.fileLines[f.Path]; ok {
				continue
			}
			s.fileLines[f.Path] = strings.Split(string(f.Src), "\n")
		}
	}

	// Response write errors below are ignored: a failed write means the
	// client went away, which is not actionable on a local dev server.
	http.HandleFunc("/style.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = w.Write(styleCSS)
	})
	http.HandleFunc("/file.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = w.Write(fileJS)
	})
	http.HandleFunc("/theme.js", func(w http.ResponseWriter, r *http.Request) {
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
	http.HandleFunc("/fonts/JetBrainsMono-Regular.woff2", serveFont(fontRegular))
	http.HandleFunc("/fonts/JetBrainsMono-Bold.woff2", serveFont(fontBold))
	http.HandleFunc("/", s.handleIndex)
	http.HandleFunc("/file", s.handleFile)
	http.HandleFunc("/group", s.handleGroup)

	// The Host check guards a loopback server against DNS rebinding. A
	// non-loopback listen address is a request for remote access, which
	// the check would refuse.
	var handler http.Handler = http.DefaultServeMux
	if isLoopback(listen) {
		handler = localHostOnly(handler)
	}
	srv := &http.Server{
		Addr:              listen,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		// WriteTimeout is generous so large file responses can finish.
		WriteTimeout: 5 * time.Minute,
		IdleTimeout:  2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		slog.Info("listening", "url", "http://"+listen)
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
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

type server struct {
	ix        *mast.Index
	dir       string
	groupIDs  map[*mast.Group]int
	groups    map[int]*mast.Group
	fileLines map[string][]string // path → lines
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
	for _, pkg := range s.ix.Pkgs {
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

	// Find the file in the index.
	var file *mast.File
	for _, pkg := range s.ix.Pkgs {
		for _, f := range pkg.Files {
			if relativePath(s.dir, f.Path) == relPath {
				file = f
				break
			}
		}
		if file != nil {
			break
		}
	}
	if file == nil {
		http.Error(w, "file not found in index", http.StatusNotFound)
		return
	}

	// Serve the loaded source: the index's offsets refer to it, not to
	// whatever is on disk now.
	src := file.Src

	// Collect ident spans sorted by position.
	type identSpan struct {
		start     int // byte offset in src
		end       int
		group     int // global group ID (0 = untracked)
		kind      string
		qualifier bool // true for the "pkg." part of a qualified reference
	}

	// Collect qualifier idents: maps qualifier *ast.Ident → group ID of the qualified name.
	qualifierGroup := map[*ast.Ident]int{}
	// Map byte offset → *ast.Ident for resolving qualifier spans.
	identByOffset := map[int]*ast.Ident{}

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
		if start < 0 || end > len(src) {
			return true
		}

		identByOffset[start] = id

		g := s.ix.Group(id)
		sp := identSpan{start: start, end: end}
		if g == nil {
			sp.kind = "untracked"
		} else {
			sp.group = s.groupIDs[g]
			sp.kind = "use"
			for _, ident := range g.Idents {
				if ident.Ident == id {
					if ident.Kind == mast.IdentDef {
						sp.kind = "def"
					}
					if ident.Qualifier != nil {
						qualifierGroup[ident.Qualifier] = sp.group
					}
					break
				}
			}
		}
		spans = append(spans, sp)
		return true
	})

	// Mark qualifier spans and extend them to include the "." separator.
	for i := range spans {
		if id, ok := identByOffset[spans[i].start]; ok {
			if gid, ok := qualifierGroup[id]; ok {
				spans[i].qualifier = true
				spans[i].group = gid
				if spans[i].end < len(src) && src[spans[i].end] == '.' {
					spans[i].end++
				}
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
			if sp.end <= lineOffset {
				spanIdx++
				continue
			}
			if sp.start > cursor {
				sb.WriteString(html.EscapeString(srcStr[cursor:sp.start]))
			}
			end := min(sp.end, lineEnd)
			cls := "ident " + sp.kind
			if sp.qualifier {
				cls += " qualifier"
			}
			if sp.group > 0 {
				fmt.Fprintf(&sb, `<span class="%s" data-group="%d">`, cls, sp.group)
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
	lineNum := 1
	lineStart := 0
	for i, b := range src {
		if b == '\n' {
			lines = append(lines, sourceLine{
				Num:     lineNum,
				Content: renderLine(srcStr[lineStart:i], lineStart),
			})
			lineNum++
			lineStart = i + 1
		}
	}
	if lineStart < len(src) {
		lines = append(lines, sourceLine{
			Num:     lineNum,
			Content: renderLine(srcStr[lineStart:], lineStart),
		})
	}

	data := struct {
		Title string
		Lines []sourceLine
	}{
		Title: relPath,
		Lines: lines,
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
		line int
		col  int // 1-based UTF-16 column
		len  int // length in UTF-16 code units
		kind string
	}
	byFile := map[string][]identInfo{}
	filePkg := map[string]string{} // rel path → package path
	var fileOrder []string
	for _, ident := range g.Idents {
		// Unadjusted so //line directives cannot point outside fileLines.
		pos := s.ix.Fset.PositionFor(ident.Ident.Pos(), false)
		rel := relativePath(s.dir, ident.File.Path)
		var lineText string
		if lines := s.fileLines[ident.File.Path]; pos.Line >= 1 && pos.Line <= len(lines) {
			lineText = lines[pos.Line-1]
		}
		kind := "use"
		if ident.Kind == mast.IdentDef {
			kind = "def"
		}
		if _, seen := byFile[rel]; !seen {
			fileOrder = append(fileOrder, rel)
			if ident.File.Pkg != nil {
				filePkg[rel] = ident.File.Pkg.Path
			}
		}
		byFile[rel] = append(byFile[rel], identInfo{
			line: pos.Line,
			col:  utf16Len(lineText[:min(max(pos.Column-1, 0), len(lineText))]) + 1,
			len:  utf16Len(ident.Ident.Name),
			kind: kind,
		})
	}

	resp := groupResponse{
		Name: g.Name,
		Kind: objectKindString(g.Kind),
		Pkg:  g.Pkg,
	}

	for _, rel := range fileOrder {
		idents := byFile[rel]
		sort.Slice(idents, func(i, j int) bool { return idents[i].line < idents[j].line })

		// Find file lines for context.
		var fileLines []string
		for _, pkg := range s.ix.Pkgs {
			for _, f := range pkg.Files {
				if relativePath(s.dir, f.Path) == rel {
					fileLines = s.fileLines[f.Path]
					break
				}
			}
			if fileLines != nil {
				break
			}
		}
		if fileLines == nil {
			continue
		}

		// Merge overlapping context ranges.
		gf := groupFile{File: rel, Pkg: filePkg[rel]}
		var cur *groupSnippet
		curEnd := 0 // exclusive 0-based end of current snippet

		for _, id := range idents {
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
			cur.Highlights = append(cur.Highlights, groupHighlight{Line: id.line, Col: id.col, Len: id.len, Kind: id.kind})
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
	if host == "localhost" {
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
		switch host {
		case "localhost", "127.0.0.1", "::1", "[::1]":
			next.ServeHTTP(w, r)
		default:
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

func objectKindString(k mast.ObjectKind) string {
	switch k {
	case mast.ObjectTypeName:
		return "type"
	case mast.ObjectFunc:
		return "func"
	case mast.ObjectMethod:
		return "method"
	case mast.ObjectField:
		return "field"
	case mast.ObjectVar:
		return "var"
	case mast.ObjectConst:
		return "const"
	case mast.ObjectPackageName:
		return "package"
	case mast.ObjectLabel:
		return "label"
	default:
		return "unknown"
	}
}
