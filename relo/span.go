package relo

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"slices"
	"strings"

	"github.com/loov/gorelo/mast"
)

// span represents the byte range of a declaration or spec to extract/remove.
type span struct {
	File       *mast.File
	Decl       ast.Decl
	Spec       ast.Spec
	Start, End int
	IsGrouped  bool   // spec from a multi-spec GenDecl
	Keyword    string // "const", "var", "type" for grouped specs
}

// movedSpanIndex maps file paths to spans being extracted to a different file.
// It provides a Contains method for checking whether a byte range falls inside
// a moved span, used by rename and consumer phases to skip idents that will be
// handled during assembly.
type movedSpanIndex map[string][]*span

// buildMovedSpanIndex builds an index of spans being moved out of their source file.
func buildMovedSpanIndex(resolved []*resolvedRelo, spans map[*resolvedRelo]*span) movedSpanIndex {
	m := make(movedSpanIndex)
	for _, rr := range resolved {
		s, ok := spans[rr]
		if !ok || s == nil || !rr.isCrossFileMove() {
			continue
		}
		m[rr.File.Path] = append(m[rr.File.Path], s)
	}
	return m
}

// Contains reports whether the byte range [off, endOff) is inside a moved span
// for the given file.
func (m movedSpanIndex) Contains(filePath string, off, endOff int) bool {
	for _, s := range m[filePath] {
		if off >= s.Start && endOff <= s.End {
			return true
		}
	}
	return false
}

// computeSpans computes byte ranges for each resolved relo (phases 2-3).
func computeSpans(cc *compileCtx) (map[*resolvedRelo]*span, error) {
	ix, resolved, plan := cc.ix, cc.resolved, cc.plan

	// First pass: cache enclosing decl on every resolvedRelo so that
	// checkConstBlock and downstream phases can use rr.Decl directly.
	for _, rr := range resolved {
		if rr.File == nil || rr.Group.Kind == mast.ObjectField || isInterfaceMethod(rr.Group, rr.DefIdent) {
			continue
		}
		rr.Decl = findEnclosingDecl(rr.File.Syntax, rr.DefIdent.Ident)
	}

	spans := make(map[*resolvedRelo]*span)
	checkedBlocks := make(map[ast.Decl]bool)

	for _, rr := range resolved {
		if rr.File == nil || rr.Group.Kind == mast.ObjectField || isInterfaceMethod(rr.Group, rr.DefIdent) {
			continue
		}

		decl := rr.Decl
		if decl == nil {
			plan.Warnings.addAtf(rr, ix,
				"cannot find declaration for %q in %q", rr.Group.Name, rr.File.Path)
			continue
		}

		s := &span{
			File: rr.File,
			Decl: decl,
		}

		if rr.FromFileMove == nil && rr.isCrossFileMove() && declSharesLine(ix.Fset, rr.File.Syntax, decl) {
			return nil, fmt.Errorf("cannot move %q: its declaration shares a line with another declaration; put each declaration on its own line",
				rr.Group.Name)
		}

		switch d := decl.(type) {
		case *ast.FuncDecl:
			s.Start, s.End = declByteRange(ix.Fset, d, d.Doc, rr.File)

		case *ast.GenDecl:
			spec := findSpecForIdent(d, rr.DefIdent.Ident)

			if vs, ok := spec.(*ast.ValueSpec); ok && len(vs.Names) > 1 && rr.isCrossFileMove() {
				if err := checkMultiNameSpec(ix, vs, rr, resolved); err != nil {
					return nil, err
				}
			}

			if spec != nil && len(d.Specs) > 1 && !wholeGroupMoves(d, rr, resolved) {
				s.Spec = spec
				s.IsGrouped = true
				s.Keyword = d.Tok.String()
				if rr.FromFileMove == nil && rr.isCrossFileMove() && specSharesLine(ix.Fset, d, spec) {
					return nil, fmt.Errorf("cannot move %q: its spec shares a line with other parts of its %s block; put each spec on its own line",
						rr.Group.Name, d.Tok)
				}
				s.Start, s.End = specByteRange(ix.Fset, spec, rr.File)

				if d.Tok == token.CONST && !checkedBlocks[d] {
					if err := checkConstBlock(ix, d, rr.File, resolved); err != nil {
						return nil, err
					}
					checkedBlocks[d] = true
				}
			} else {
				s.Start, s.End = declByteRange(ix.Fset, d, d.Doc, rr.File)
				if spec != nil {
					s.Spec = spec
				}
			}
		}

		spans[rr] = s
	}

	return spans, nil
}

// checkMultiNameSpec returns an error unless every name of the
// multi-name spec vs, which holds rr's declaration, moves to rr's
// target file. The spec moves as one piece, so a name left out would
// move without its references being updated.
func checkMultiNameSpec(ix *mast.Index, vs *ast.ValueSpec, rr *resolvedRelo, resolved []*resolvedRelo) error {
	for _, name := range vs.Names {
		if name.Name == "_" {
			continue
		}
		grp := ix.Group(name)
		together := false
		for _, r := range resolved {
			if r.Group == grp && r.File == rr.File && r.TargetFile == rr.TargetFile {
				together = true
				break
			}
		}
		if !together {
			return fmt.Errorf("%q and %q share one declaration; move or remove them together to the same file",
				rr.Group.Name, name.Name)
		}
	}
	return nil
}

// wholeGroupMoves reports whether every spec of gd moves to rr's target
// file. The block then moves as one declaration, keeping its doc
// comment and its iota numbering.
func wholeGroupMoves(gd *ast.GenDecl, rr *resolvedRelo, resolved []*resolvedRelo) bool {
	if !rr.isCrossFileMove() {
		return false
	}
	moving := make(map[ast.Spec]bool)
	for _, r := range resolved {
		if r.File == rr.File && r.Decl == gd && r.TargetFile == rr.TargetFile {
			moving[findSpecForIdent(gd, r.DefIdent.Ident)] = true
		}
	}
	for _, spec := range gd.Specs {
		if !moving[spec] {
			return false
		}
	}
	return true
}

// findEnclosingDecl finds the ast.Decl that contains ident.
func findEnclosingDecl(file *ast.File, ident *ast.Ident) ast.Decl {
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == ident {
				return d
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name == ident {
						return d
					}
				case *ast.ValueSpec:
					if slices.Contains(s.Names, ident) {
						return d
					}
				}
			}
		}
	}
	return nil
}

// findSpecForIdent finds which spec in a GenDecl contains ident.
func findSpecForIdent(gd *ast.GenDecl, ident *ast.Ident) ast.Spec {
	for _, spec := range gd.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			if s.Name == ident {
				return s
			}
		case *ast.ValueSpec:
			if slices.Contains(s.Names, ident) {
				return s
			}
		}
	}
	return nil
}

// declByteRange returns byte offsets for a declaration including doc comments.
func declByteRange(fset *token.FileSet, decl ast.Node, doc *ast.CommentGroup, file *mast.File) (int, int) {
	start := decl.Pos()
	end := decl.End()
	if doc != nil {
		start = doc.Pos()
	}

	src := fileContent(file)
	startOff := fset.Position(start).Offset
	endOff := fset.Position(end).Offset

	// Include comments beginning on the same line, even when a
	// block comment continues across a CRLF boundary.
	for i := endOff; i < len(src); {

		for i < len(src) && (src[i] == ' ' || src[i] == '\t') {
			i++
		}
		if bytes.HasPrefix(src[i:], []byte("/*")) {
			if j := bytes.Index(src[i+2:], []byte("*/")); j >= 0 {
				i += j + 4
				endOff = i
				continue
			}
		}
		if bytes.HasPrefix(src[i:], []byte("//")) {
			for i < len(src) && src[i] != '\n' && src[i] != '\r' {
				i++
			}
			endOff = i
		}
		break
	}

	// Extend end to include trailing newlines.
	for n := newlineLen(src, endOff); n > 0; n = newlineLen(src, endOff) {
		endOff += n
	}

	return startOff, endOff
}

// newlineLen returns the length of the line ending at src[i:], 1 for
// "\n", 2 for "\r\n", or 0 if there is none.
func newlineLen(src []byte, i int) int {
	switch {
	case i < len(src) && src[i] == '\n':
		return 1
	case i+1 < len(src) && src[i] == '\r' && src[i+1] == '\n':
		return 2
	}
	return 0
}

// declSharesLine reports whether decl starts or ends on a line that
// holds another top-level declaration of file. declByteRange ends the
// span at the declaration, so the rest of the line would stay behind.
func declSharesLine(fset *token.FileSet, file *ast.File, decl ast.Decl) bool {
	line := func(p token.Pos) int { return fset.PositionFor(p, false).Line }
	first, last := line(decl.Pos()), line(decl.End())
	for _, other := range file.Decls {
		if other == decl {
			continue
		}
		if l := line(other.Pos()); l == first || l == last {
			return true
		}
		if l := line(other.End()); l == first || l == last {
			return true
		}
	}
	return false
}

// specSharesLine reports whether spec starts or ends on a line that
// holds another spec of gd or one of its parentheses. specByteRange
// takes whole lines, so it would take the neighbours along.
func specSharesLine(fset *token.FileSet, gd *ast.GenDecl, spec ast.Spec) bool {
	line := func(p token.Pos) int { return fset.PositionFor(p, false).Line }
	first, last := line(spec.Pos()), line(spec.End())
	on := func(p token.Pos) bool { l := line(p); return l == first || l == last }
	if on(gd.Lparen) || on(gd.Rparen) {
		return true
	}
	for _, other := range gd.Specs {
		if other != spec && (on(other.Pos()) || on(other.End())) {
			return true
		}
	}
	return false
}

// specByteRange returns byte offsets for a single spec in a grouped block.
func specByteRange(fset *token.FileSet, spec ast.Spec, file *mast.File) (int, int) {
	specStart := spec.Pos()
	specEnd := spec.End()

	doc, comment := specComments(spec)
	if doc != nil {
		specStart = doc.Pos()
	}
	src := fileContent(file)
	if comment != nil {
		specEnd = commentEnd(fset.File(comment.Pos()), src, comment.List[len(comment.List)-1])
	}
	startOff := fset.Position(specStart).Offset
	endOff := fset.Position(specEnd).Offset

	// Extend start to beginning of line (stop right after the preceding newline,
	// so this spec does not claim the newline that belongs to the previous spec).
	for startOff > 0 && src[startOff-1] != '\n' {
		startOff--
	}

	// Extend end to include exactly one trailing newline, so that only this spec
	// claims the boundary newline. The next spec's backward scan will start on
	// its own content line, preventing double blank lines when adjacent specs are
	// both being moved.
	endOff += newlineLen(src, endOff)

	return startOff, endOff
}

// specComments returns the doc and trailing comment groups for a spec.
func specComments(spec ast.Spec) (doc, comment *ast.CommentGroup) {
	switch s := spec.(type) {
	case *ast.TypeSpec:
		return s.Doc, s.Comment
	case *ast.ValueSpec:
		return s.Doc, s.Comment
	}
	return nil, nil
}

// checkConstBlock returns an error when moving specs out of a grouped
// const block would change a constant's value or leave it without one.
//
// A spec without values repeats the type and values of the nearest
// preceding spec that has them, and iota is the spec's index in its
// block. The check simulates the blocks that remain after the move (one
// per destination, specs in source order) and requires every spec to keep
// the same value provider, and every iota-dependent spec to keep its index.
func checkConstBlock(ix *mast.Index, gd *ast.GenDecl, file *mast.File, resolved []*resolvedRelo) error {
	specs := make([]*ast.ValueSpec, 0, len(gd.Specs))
	for _, spec := range gd.Specs {
		if vs, ok := spec.(*ast.ValueSpec); ok {
			specs = append(specs, vs)
		}
	}

	dest := make(map[*ast.ValueSpec]string)
	for _, r := range resolved {
		if r.File != file || r.Decl != gd || !r.isCrossFileMove() {
			continue
		}
		if vs, ok := findSpecForIdent(gd, r.DefIdent.Ident).(*ast.ValueSpec); ok {
			dest[vs] = r.TargetFile
		}
	}
	if len(dest) == 0 {
		return nil
	}

	byDest := make(map[string][]int)
	for i, vs := range specs {
		byDest[dest[vs]] = append(byDest[dest[vs]], i)
	}

	provider := func(idx []int, k int) int {
		for ; k >= 0; k-- {
			if len(specs[idx[k]].Values) > 0 {
				return idx[k]
			}
		}
		return -1
	}
	all := make([]int, len(specs))
	for i := range all {
		all[i] = i
	}

	for _, d := range sortedKeys(byDest) {
		if filepath.Base(d) == removedFile {
			continue
		} // Only surviving specs must preserve their values.
		idx := byDest[d]
		for k, i := range idx {
			orig := provider(all, i)
			if orig < 0 {
				continue
			}
			name := specs[i].Names[0].Name
			if k != i && exprListUsesIota(ix, specs[orig].Values) {
				return fmt.Errorf("const %q depends on iota; moving part of its const block would change its value",
					name)
			}
			if provider(idx, k) != orig {
				return fmt.Errorf("const %q takes its value from %q in the same block; move them together",
					name, specs[orig].Names[0].Name)
			}
		}
	}
	return nil
}

// exprListUsesIota reports whether any expression references the
// builtin iota. A package-level declaration named iota shadows it.
func exprListUsesIota(ix *mast.Index, exprs []ast.Expr) bool {
	found := false
	for _, expr := range exprs {
		ast.Inspect(expr, func(n ast.Node) bool {
			if ident, ok := n.(*ast.Ident); ok && ident.Name == "iota" && ix.Group(ident) == nil {
				found = true
				return false
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

// prependKeyword inserts a keyword before the first code on a line,
// after any leading line or block comments.
func prependKeyword(text, keyword string) string {
	lines := strings.Split(text, "\n")
	inBlock := false
	for i, line := range lines {
		code := strings.TrimLeft(line, " \t")
		for {
			if inBlock {
				end := strings.Index(code, "*/")
				if end < 0 {
					code = ""
					break
				}
				inBlock = false
				code = strings.TrimLeft(code[end+2:], " \t")
			}
			if !strings.HasPrefix(code, "/*") {
				break
			}
			inBlock = true
			code = code[2:]
		}
		if strings.TrimSpace(code) == "" || strings.HasPrefix(code, "//") {
			continue
		}
		at := len(line) - len(code)
		lines[i] = strings.TrimLeft(line[:at], " \t") + keyword + " " + code
		return strings.Join(lines, "\n")
	}
	return keyword + " " + text
}

// The parser drops carriage returns inside block comments, so End
// can point before the closing delimiter in a CRLF file.
func commentEnd[S ~string | ~[]byte](tf *token.File, src S, c *ast.Comment) token.Pos {
	if strings.HasPrefix(c.Text, "/*") {
		for i := tf.Offset(c.Pos()) + 2; i+1 < len(src); i++ {
			if src[i] == '*' && src[i+1] == '/' {
				return tf.Pos(i + 2)
			}
		}
	}
	return c.End()
}
