package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"iter"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/zeebo/clingy"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/relo"
)

// cmdGrep finds functions and methods whose source contains a given glob
// pattern. The pattern is matched, as a substring, against the full
// declaration source (doc comment, signature, and body). Unlike the
// name-oriented globs elsewhere in gorelo, the pattern is unanchored:
// '*' matches any run of characters (including newlines), '?' matches any
// single character, and a pattern with no wildcards is a literal substring.
// Several alternatives may be separated by '|' ("A|B|C"); a declaration
// matches when it contains any one of them. A backslash makes '|', '*',
// '?' or '\' literal ("a \|\| b").
//
// Optional specifiers restrict which declarations are searched, using the
// standard gorelo grammar with '*' and '?' globs in the name and source
// parts:
//
//	(none)        every function and method in the module
//	./pkg.*       every declaration in package ./pkg
//	file.go       every declaration in a file (suffix match)
//	Handle*       declarations whose own name matches the glob
//	DB.Get*       methods of type DB whose name matches the glob
//	DB            a bare type name expands to all of its methods (DB.*)

type cmdGrep struct {
	jsonOutput bool
	pattern    string
	args       []string
}

func (c *cmdGrep) Setup(params clingy.Parameters) {
	c.jsonOutput = params.Flag("json", "emit JSON output", false,
		clingy.Transform(strconv.ParseBool), clingy.Boolean).(bool)
	c.pattern = params.Arg("pattern",
		"glob to find in declaration source ('*' and '?' wildcards; '|' separates alternatives; '\\' escapes them; no wildcards = literal substring)").(string)
	c.args = params.Arg("specifier",
		"optional scope (e.g. ./pkg.*, file.go, Name*, Type.Method*); '*' and '?' globs supported",
		clingy.Repeated, clingy.Optional).([]string)
}

func (c *cmdGrep) Execute(ctx context.Context) error {
	if c.pattern == "" {
		return fmt.Errorf("a search pattern is required")
	}

	re, err := compileContentGlob(c.pattern)
	if err != nil {
		return fmt.Errorf("invalid pattern %q: %w", c.pattern, err)
	}

	ix, absDir, err := loadIndex()
	if err != nil {
		return err
	}
	warnLoadErrors(ctx, ix)

	specs, err := parseGrepSpecs(ix, absDir, c.args)
	if err != nil {
		return err
	}

	results := []grepResult{} // emit [] rather than null in --json output
	for _, pkg := range ix.Pkgs {
		for _, file := range pkg.Files {
			if !specs.matchFile(file, pkg, absDir) {
				continue
			}
			for _, decl := range file.Syntax.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				if !specs.matchDecl(ix, fd, file, pkg, absDir) {
					continue
				}
				if r, ok := grepDecl(ix, absDir, file, fd, re); ok {
					results = append(results, r)
				}
			}
		}
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].File != results[j].File {
			return results[i].File < results[j].File
		}
		return results[i].Line < results[j].Line
	})

	w := clingy.Stdout(ctx)
	if c.jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}

	subject := "declarations contain"
	if len(results) == 1 {
		subject = "declaration contains"
	}
	fmt.Fprintf(w, "%d %s %q\n", len(results), subject, c.pattern)
	if len(results) == 0 {
		return nil
	}
	fmt.Fprintln(w)
	for _, r := range results {
		name := r.Name
		if r.Receiver != "" {
			name = r.Receiver + "." + name
		}
		fmt.Fprintf(w, "%s:%d  %-7s %s\n", r.File, r.Line, r.Kind, name)
		for _, m := range r.Matches {
			fmt.Fprintf(w, "    %d: %s\n", m.Line, m.Text)
		}
	}
	return nil
}

type grepResult struct {
	Name     string      `json:"name"`
	Kind     string      `json:"kind"`
	Receiver string      `json:"receiver,omitempty"`
	File     string      `json:"file"`
	Line     int         `json:"line"`
	End      int         `json:"end"`
	Matches  []grepMatch `json:"matches"`
}

type grepMatch struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

// grepDecl matches re against the full source of fd. It reports the
// declaration and the distinct source lines on which a match begins.
func grepDecl(ix *mast.Index, absDir string, file *mast.File, fd *ast.FuncDecl, re contentGlob) (grepResult, bool) {
	startPos := fd.Pos()
	if fd.Doc != nil && fd.Doc.Pos() < startPos {
		startPos = fd.Doc.Pos()
	}
	start := ix.Fset.Position(startPos).Offset
	end := ix.Fset.Position(fd.End()).Offset
	if start < 0 || end > len(file.Src) || start > end {
		return grepResult{}, false
	}
	src := file.Src[start:end]

	tf := ix.Fset.File(fd.Pos())
	var lines []int
	for pos := range re.starts(src) {
		lines = append(lines, tf.PositionFor(tf.Pos(start+pos), false).Line)
	}
	if len(lines) == 0 {
		return grepResult{}, false
	}
	if len(re) > 1 {
		slices.Sort(lines)
		lines = slices.Compact(lines)
	}
	matches := make([]grepMatch, len(lines))
	for i, line := range lines {
		matches[i] = grepMatch{Line: line, Text: lineText(file, tf, line)}
	}

	r := grepResult{
		Name:    fd.Name.Name,
		Kind:    "func",
		File:    relPath(absDir, file.Path),
		Matches: matches,
	}
	if fd.Recv != nil {
		r.Kind = "method"
		r.Receiver = mast.ReceiverTypeName(fd.Recv)
	}
	r.Line, r.End = declLines(ix.Fset, fd, fd.Doc)
	return r, true
}

func lineText(file *mast.File, tf *token.File, line int) string {
	ls := tf.Offset(tf.LineStart(line))
	le := ls
	for le < len(file.Src) && file.Src[le] != '\n' {
		le++
	}
	return strings.TrimSpace(string(file.Src[ls:le]))
}

// Each alternative has a fixed-width prefix and an optional pattern
// for everything after the first wildcard star.
type contentGlob []contentAlternative

type contentAlternative struct {
	prefix, suffix *regexp.Regexp
}

// starts yields one matching offset per line per alternative. For A*B,
// every A ending before the last possible B is a match. Locate that
// boundary once so overlapping starts don't rescan the entire suffix.
func (g contentGlob) starts(src []byte) iter.Seq[int] {
	return func(yield func(int) bool) {
		for _, alt := range g {
			limit := len(src)
			if alt.suffix != nil {
				// Skip the greedy search in declarations without the prefix.
				if !alt.prefix.Match(src) {
					continue
				}
				loc := alt.suffix.FindSubmatchIndex(src)
				if loc == nil {
					continue
				}
				limit = loc[2]
			}
			for pos := 0; pos < len(src) && pos <= limit; {
				loc := alt.prefix.FindIndex(src[pos:limit])
				if loc == nil {
					break
				}
				pos += loc[0]
				if !yield(pos) {
					return
				}
				n := bytes.IndexByte(src[pos:], '\n')
				if n < 0 {
					break
				}
				pos += n + 1
			}
		}
	}
}

// compileContentGlob splits unescaped alternatives and stars, treating
// '?' as a single rune and all other unescaped text literally.
func compileContentGlob(pattern string) (contentGlob, error) {
	var alts contentGlob
	var alt strings.Builder
	star := -1
	endAlt := func() error {
		if alt.Len() == 0 && star < 0 {
			return fmt.Errorf(`empty alternative; write \| to match a literal '|'`)
		}
		prefix, suffix := alt.String(), ""
		if star >= 0 {
			prefix, suffix = prefix[:star], prefix[star:]
			star = -1
		}
		head, err := regexp.Compile("(?s)" + prefix)
		if err != nil {
			return err
		}
		var tail *regexp.Regexp
		if suffix != "" {
			// Greedy .* chooses the rightmost start of the captured suffix.
			tail, err = regexp.Compile("(?s)^.*(" + suffix + ")")
			if err != nil {
				return err
			}
		}
		alts = append(alts, contentAlternative{head, tail})
		alt.Reset()
		return nil
	}
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '\\' && i+1 < len(pattern) && strings.IndexByte(`|*?\`, pattern[i+1]) >= 0:
			i++
			alt.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		case c == '|':
			if err := endAlt(); err != nil {
				return nil, err
			}
		case c == '*':
			if star < 0 {
				star = alt.Len()
			} else {
				alt.WriteString(".*?")
			}
		case c == '?':
			alt.WriteString(".")
		default:
			// QuoteMeta passes the bytes of a multi-byte rune through
			// unchanged, so the rune is rebuilt in the output.
			alt.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	if err := endAlt(); err != nil {
		return nil, err
	}
	return alts, nil
}

// grepSpec is a parsed scope filter restricting which declarations are
// searched. An empty grepSpecs matches everything.
type grepSpec struct {
	source string // resolved source: package path, file suffix, or glob
	name   string // glob over the declaration's own name ("*" = any)
	field  string // glob over the method name; non-empty restricts to methods
	// typePkgs holds the packages where a literal name with no field
	// names a type; there it selects the type's methods.
	typePkgs map[*mast.Package]bool
}

type grepSpecs []grepSpec

func parseGrepSpecs(ix *mast.Index, absDir string, args []string) (grepSpecs, error) {
	var specs grepSpecs
	for _, arg := range args {
		item, err := parseQueryItem(arg)
		if err != nil {
			return nil, fmt.Errorf("parsing %q: %w", arg, err)
		}

		// A scope selects a set, so a name matching several declarations
		// is not ambiguous here.
		source := item.Source
		if source != "" && !hasGlob(source) {
			item, source, err = relo.ResolveItemSource(ix, item, absDir)
			if err != nil {
				return nil, err
			}
		}
		spec := grepSpec{source: source, name: item.Name, field: item.Field}
		if spec.name == "" { // bare "file.go": scope to that file, any name
			spec.name = "*"
		}
		// DWIM: a bare, literal name that resolves to a type means "this
		// type's methods", so "./pkg.DB" behaves like "./pkg.DB#*". Without
		// this, the name would only match a function literally named DB,
		// which a type never is, silently yielding nothing. It is decided
		// per package, since another package may have a func of the name.
		if spec.field == "" && !hasGlob(spec.name) {
			spec.typePkgs = typePackages(ix, spec.source, spec.name, absDir)
		}
		for _, pat := range []string{spec.source, spec.name, spec.field} {
			if err := validateGlob(pat); err != nil {
				return nil, fmt.Errorf("parsing %q: %w", arg, err)
			}
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

// typePackages returns the packages that declare name as a type in a
// file matching source. It mirrors matchSource's scoping so the lookup
// sees exactly the files a spec would search.
func typePackages(ix *mast.Index, source, name string, absDir string) map[*mast.Package]bool {
	pkgs := make(map[*mast.Package]bool)
	for _, pkg := range ix.Pkgs {
		for _, file := range pkg.Files {
			if !matchSource(file, pkg, source, absDir) {
				continue
			}
			for _, decl := range file.Syntax.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, spec := range gd.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.Name == name {
						pkgs[pkg] = true
					}
				}
			}
		}
	}
	return pkgs
}

// matchFile reports whether any spec could match a declaration in file. It is
// a cheap pre-filter; matchDecl makes the final per-declaration decision.
func (ss grepSpecs) matchFile(file *mast.File, pkg *mast.Package, absDir string) bool {
	if len(ss) == 0 {
		return true
	}
	for _, s := range ss {
		if matchSource(file, pkg, s.source, absDir) {
			return true
		}
	}
	return false
}

func (ss grepSpecs) matchDecl(ix *mast.Index, fd *ast.FuncDecl, file *mast.File, pkg *mast.Package, absDir string) bool {
	if len(ss) == 0 {
		return true
	}
	for _, s := range ss {
		if s.matchDecl(ix, fd, file, pkg, absDir) {
			return true
		}
	}
	return false
}

func (s grepSpec) matchDecl(ix *mast.Index, fd *ast.FuncDecl, file *mast.File, pkg *mast.Package, absDir string) bool {
	if !matchSource(file, pkg, s.source, absDir) {
		return false
	}
	field := s.field
	if s.typePkgs[pkg] {
		field = "*"
	}
	if field != "" {
		if fd.Recv == nil {
			return false
		}
		return matchReceiver(ix, fd, s.name) &&
			matchName(fd.Name.Name, field)
	}
	return matchName(fd.Name.Name, s.name)
}
