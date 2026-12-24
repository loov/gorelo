package relo

import (
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/scanner"
	"go/token"
	"slices"
	"strconv"
	"strings"
)

// addImports adds all entries to src in one pass. It parses src once
// to check for existing imports, collects warnings for alias
// mismatches, and inserts all new import lines with a single text
// edit. Entries should be pre-sorted by path for deterministic output.
// It returns an error when src does not parse.
func addImports(src string, entries []importEntry) (string, Warnings, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.ImportsOnly|parser.ParseComments)
	if err != nil {
		return src, nil, err
	}

	existing := make(map[string]string)
	aliased := make(map[importEntry]bool)
	for _, imp := range file.Imports {
		p := importPath(imp)
		alias := ""
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		existing[p] = alias
		aliased[importEntry{Path: p, Alias: alias}] = true
	}

	var newLines []string
	var warnings Warnings
	for _, entry := range entries {
		if entry.Dup {
			if aliased[importEntry{Path: entry.Path, Alias: entry.Alias}] {
				continue
			}
		} else if existingAlias, has := existing[entry.Path]; has {
			expected := entry.Alias
			if expected == "" {
				expected = guessImportLocalName(entry.Path)
			}
			effective := existingAlias
			if effective == "" {
				effective = guessImportLocalName(entry.Path)
			}
			if effective != expected {
				warnings.Addf("import %q exists with alias %q but moved code expects %q",
					entry.Path, effective, expected)
			}
			continue
		}
		line := "\t"
		if entry.Alias != "" {
			line += entry.Alias + " "
		}
		line += strconv.Quote(entry.Path)
		newLines = append(newLines, line)
	}

	if len(newLines) == 0 {
		return src, warnings, nil
	}

	// Only syntax positions distinguish imports from examples in comments
	// and raw strings. Keep the cgo preamble attached to import "C".
	tf := fset.File(file.Pos())
	add := strings.Join(newLines, "\n") + "\n"
	var single *ast.GenDecl
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			continue
		}
		if importsC(gd) {
			continue
		}
		if gd.Rparen.IsValid() {
			at := tf.Offset(gd.Rparen)
			if src[at-1] != '\n' {
				add = "\n" + add
			}
			return src[:at] + add + src[at:], warnings, nil
		}
		if single == nil {
			single = gd
		}
	}
	if single != nil {
		imp := single.Specs[0].(*ast.ImportSpec)
		end := imp.End()
		if imp.Comment != nil {
			end = commentEnd(tf, src, imp.Comment.List[len(imp.Comment.List)-1])
		}
		i, j := tf.Offset(single.Pos()), tf.Offset(end)
		old := strings.TrimSpace(src[i+len("import") : j])
		return src[:i] + "import (\n\t" + old + "\n" + add + ")" + src[j:], warnings, nil
	}
	at := tf.Offset(file.Name.End())
	// An import comment belongs to the package clause.
	for _, group := range file.Comments {
		if group.Pos() < file.Name.End() {
			continue
		}
		if strings.Trim(src[at:tf.Offset(group.Pos())], " \t") == "" {
			at = tf.Offset(commentEnd(tf, src, group.List[0]))
		}
		break
	}
	return src[:at] + "\n\nimport (\n" + add + ")" + src[at:], warnings, nil
}

// importsC reports whether gd imports "C". The cgo preamble is the
// comment above such a declaration, so other imports must not join it.
func importsC(gd *ast.GenDecl) bool {
	return slices.ContainsFunc(gd.Specs, func(spec ast.Spec) bool {
		return importPath(spec.(*ast.ImportSpec)) == "C"
	})
}

// importPruning tells removeUnusedImportsText which imports it may
// remove and what they are called.
type importPruning struct {
	// prunable holds the import paths that may be removed once they are
	// no longer referenced. Imports outside the set are kept, so an
	// import whose local name is unknown is never removed by mistake.
	prunable map[string]bool
	// deadDot holds dot-imported paths that are no longer referenced.
	deadDot map[string]bool
	// name returns the local name of an unaliased import. Nil means
	// guessImportLocalName.
	name func(impPath string) string
}

// removeUnusedImportsText re-parses src and removes the prunable
// imports whose local name is not referenced.
func removeUnusedImportsText(src string, p importPruning) string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return src
	}
	if len(file.Imports) == 0 {
		return src
	}

	selectors := make(map[string][]token.Pos)
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if ident, ok := sel.X.(*ast.Ident); ok {
			selectors[ident.Name] = append(selectors[ident.Name], ident.Pos())
		}
		return true
	})

	// Keyed by spec: a path imported twice under different names may
	// lose one import and keep the other.
	unused := make(map[*ast.ImportSpec]bool)
	for _, imp := range file.Imports {
		impPath := importPath(imp)
		if imp.Name != nil && imp.Name.Name == "." {
			if p.deadDot[impPath] {
				unused[imp] = true
			}
			continue
		}
		if !p.prunable[impPath] {
			continue
		}
		var localName string
		switch {
		case imp.Name != nil:
			localName = imp.Name.Name
		case p.name != nil:
			localName = p.name(impPath)
		default:
			localName = guessImportLocalName(impPath)
		}
		if localName == "_" || localName == "." {
			continue
		}
		// A selector on a local variable does not keep an import alive.
		positions := selectors[localName]
		if len(positions) > 0 {
			scopes := localScopes(file, localName, nil)
			positions = slices.DeleteFunc(positions, func(pos token.Pos) bool {
				for _, scope := range scopes {
					if scope.start <= pos && pos < scope.end {
						return true
					}
				}
				return false
			})
			selectors[localName] = positions
		}
		if len(positions) == 0 {
			unused[imp] = true
		}
	}

	if len(unused) == 0 {
		return src
	}

	// A surviving directive needs its import even when the last
	// selector using the package moved to a different file.
	required := make(map[string]bool)
	for _, group := range file.Comments {
		for _, comment := range group.List {
			switch {
			case strings.HasPrefix(comment.Text, "//go:embed "):
				required["embed"] = true
			case strings.HasPrefix(comment.Text, "//go:linkname "):
				required["unsafe"] = true
			}
		}
	}
	for _, imp := range file.Imports {
		if !unused[imp] {
			delete(required, importPath(imp))
		}
	}

	// An import may share a line with another spec or declaration.
	tf := fset.File(file.Pos())
	var out strings.Builder
	prev := 0
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			continue
		}
		for _, spec := range gd.Specs {
			imp := spec.(*ast.ImportSpec)
			if !unused[imp] {
				continue
			}
			if path := importPath(imp); required[path] {
				delete(required, path)
				out.WriteString(src[prev:tf.Offset(imp.Pos())])
				out.WriteString("_")
				if imp.Name == nil {
					out.WriteString(" ")
					prev = tf.Offset(imp.Pos())
				} else {
					prev = tf.Offset(imp.Name.End())
				}
				continue
			}
			start, end := imp.Pos(), imp.End()
			switch {
			case !gd.Lparen.IsValid() && gd.Doc != nil:
				start = gd.Doc.Pos()
			case !gd.Lparen.IsValid():
				start = gd.Pos()
			case imp.Doc != nil:
				start = imp.Doc.Pos()
			}
			if imp.Comment != nil {
				end = commentEnd(tf, src, imp.Comment.List[len(imp.Comment.List)-1])
			}
			i, j := tf.Offset(start), tf.Offset(end)
			for i > prev && (src[i-1] == ' ' || src[i-1] == '\t') {
				i--
			}
			for j < len(src) && strings.ContainsRune(" \t;\r", rune(src[j])) {
				j++
			}
			if j < len(src) && src[j] == '\n' {
				j++
			}
			out.WriteString(src[prev:i])
			prev = j
		}
	}
	out.WriteString(src[prev:])
	return removeEmptyDeclBlocks(out.String())
}

// removeEmptyDeclBlocks removes empty declaration blocks like
// "import (\n)" that moving specs out or pruning imports leaves behind,
// along with the blank lines after them. It cannot tell those from an
// empty block the file had before, and removes that too.
func removeEmptyDeclBlocks(src string) string {
	lines := strings.Split(src, "\n")
	inLiteral := literalLines(src)
	var out []string
	for i := 0; i < len(lines); i++ {
		switch strings.TrimSpace(lines[i]) {
		case "import (", "const (", "var (", "type (":
			if inLiteral[i] {
				break
			}
			// Look for the closing ")" past blank lines only.
			j := i + 1
			for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
				j++
			}
			if j < len(lines) && strings.TrimSpace(lines[j]) == ")" {
				i = j
				for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) == "" {
					i++
				}
				continue
			}
		}
		out = append(out, lines[i])
	}
	return strings.Join(out, "\n")
}

// cleanBlankLines collapses runs of more than two consecutive blank
// lines down to two. Lines inside raw strings and block comments are
// kept as is.
func cleanBlankLines(s string) string {
	lines := strings.Split(s, "\n")
	inLiteral := literalLines(s)
	var out []string
	blankCount := 0
	for i, line := range lines {
		if inLiteral[i] {
			blankCount = 0
			out = append(out, line)
			continue
		}
		if strings.TrimSpace(line) == "" {
			blankCount++
			if blankCount <= 2 {
				out = append(out, line)
			}
		} else {
			blankCount = 0
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// literalLines reports for each line of src whether it continues a
// multi-line token (raw string or block comment) that started on an
// earlier line. Line-based cleanups must leave such lines alone.
func literalLines(src string) []bool {
	inside := make([]bool, strings.Count(src, "\n")+1)
	fset := token.NewFileSet()
	file := fset.AddFile("", -1, len(src))
	var sc scanner.Scanner
	sc.Init(file, []byte(src), nil, scanner.ScanComments)
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		if tok != token.STRING && tok != token.COMMENT {
			continue
		}
		// file.Line is 1-based, so index start is the token's second line.
		start := file.PositionFor(pos, false).Line
		end := start + strings.Count(lit, "\n")
		for l := start; l < end; l++ {
			inside[l] = true
		}
	}
	return inside
}

// sourceFileIsEmpty reports whether src is empty or parses as a Go
// file with only build constraints and removable imports.
func sourceFileIsEmpty(src string) bool {
	if strings.TrimSpace(src) == "" {
		return true
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return false
	}
	for _, group := range file.Comments {
		for _, c := range group.List {
			if !constraint.IsGoBuild(c.Text) && !constraint.IsPlusBuild(c.Text) {
				return false
			}
		}
	}
	for _, imp := range file.Imports {
		if imp.Name != nil && imp.Name.Name == "_" && importPath(imp) != "embed" && importPath(imp) != "unsafe" {
			return false
		}
	}
	for _, decl := range file.Decls {
		if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
			continue
		}
		return false
	}
	return true
}
