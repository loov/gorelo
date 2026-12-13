package relo

import (
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/scanner"
	"go/token"
	"strconv"
	"strings"
)

// addImports adds all entries to src in one pass. It parses src once
// to check for existing imports, collects warnings for alias
// mismatches, and inserts all new import lines with a single text
// edit. Entries should be pre-sorted by path for deterministic output.
func addImports(src string, entries []importEntry) (string, Warnings) {
	fset := token.NewFileSet()
	// Parsing only serves to detect already-present imports; on error
	// file is nil, existing stays empty, and the textual insertion
	// below still runs. At worst a duplicate import line is added.
	file, _ := parser.ParseFile(fset, "", src, parser.ImportsOnly)

	existing := make(map[string]string)
	aliased := make(map[importEntry]bool)
	if file != nil {
		for _, imp := range file.Imports {
			p := importPath(imp)
			alias := ""
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			existing[p] = alias
			aliased[importEntry{Path: p, Alias: alias}] = true
		}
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
		return src, warnings
	}

	lines := strings.Split(src, "\n")

	// Look for grouped import block — insert before closing ")".
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "import (" {
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) == ")" {
					out := make([]string, 0, len(lines)+len(newLines))
					out = append(out, lines[:j]...)
					out = append(out, newLines...)
					out = append(out, lines[j:]...)
					return strings.Join(out, "\n"), warnings
				}
			}
			out := make([]string, 0, len(lines)+len(newLines))
			out = append(out, lines[:i+1]...)
			out = append(out, newLines...)
			out = append(out, lines[i+1:]...)
			return strings.Join(out, "\n"), warnings
		}
	}

	// Look for single-line import — convert to grouped block. The cgo
	// pseudo-import must stay a separate declaration right after its
	// preamble comment, so it is never converted.
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "import ") && !strings.HasPrefix(trimmed, "import (") && trimmed != `import "C"` {
			existingImport := "\t" + strings.TrimPrefix(trimmed, "import ")
			out := make([]string, 0, len(lines)+len(newLines)+3)
			out = append(out, lines[:i]...)
			out = append(out, "import (")
			out = append(out, existingImport)
			out = append(out, newLines...)
			out = append(out, ")")
			out = append(out, lines[i+1:]...)
			return strings.Join(out, "\n"), warnings
		}
	}

	// No import — add after package clause.
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "package ") {
			out := make([]string, 0, len(lines)+len(newLines)+4)
			out = append(out, lines[:i+1]...)
			out = append(out, "")
			out = append(out, "import (")
			out = append(out, newLines...)
			out = append(out, ")")
			out = append(out, lines[i+1:]...)
			return strings.Join(out, "\n"), warnings
		}
	}

	return src, warnings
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

	usedPkgs := make(map[string]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if ident, ok := sel.X.(*ast.Ident); ok {
			usedPkgs[ident.Name] = true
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
		if !usedPkgs[localName] {
			unused[imp] = true
		}
	}

	if len(unused) == 0 {
		return src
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
			start, end := imp.Pos(), imp.End()
			if !gd.Lparen.IsValid() {
				start = gd.Pos()
			} else if imp.Doc != nil {
				start = imp.Doc.Pos()
			}
			if imp.Comment != nil {
				end = imp.Comment.End()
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
// "import (\n)" that may be left behind after pruning unused imports.
func removeEmptyDeclBlocks(src string) string {
	lines := strings.Split(src, "\n")
	for _, keyword := range []string{"import", "const", "var", "type"} {
		prefix := keyword + " ("
		inLiteral := literalLines(strings.Join(lines, "\n"))
		var out []string
		i := 0
		for i < len(lines) {
			trimmed := strings.TrimSpace(lines[i])
			if trimmed == prefix && !inLiteral[i] {
				// Scan forward for the closing ")".
				j := i + 1
				empty := true
				for j < len(lines) {
					inner := strings.TrimSpace(lines[j])
					if inner == ")" {
						break
					}
					if inner != "" {
						empty = false
					}
					j++
				}
				if empty && j < len(lines) && strings.TrimSpace(lines[j]) == ")" {
					i = j + 1
					for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
						i++
					}
					continue
				}
			}
			out = append(out, lines[i])
			i++
		}
		lines = out
	}
	return strings.Join(lines, "\n")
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
		for l := start; l < start+strings.Count(lit, "\n"); l++ {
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
