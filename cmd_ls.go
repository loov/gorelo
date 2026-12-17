package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/zeebo/clingy"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/relo"
	"github.com/loov/gorelo/rules"
)

// cmdLs lists package-level declarations in the codebase.

type cmdLs struct {
	jsonOutput bool
	showRefs   bool
	showDeps   bool
	args       []string
}

func (c *cmdLs) Setup(params clingy.Parameters) {
	c.jsonOutput = params.Flag("json", "emit JSON output", false,
		clingy.Transform(strconv.ParseBool), clingy.Boolean).(bool)
	c.showRefs = params.Flag("refs", "include reference counts", false,
		clingy.Transform(strconv.ParseBool), clingy.Boolean).(bool)
	c.showDeps = params.Flag("deps", "include dependency names", false,
		clingy.Transform(strconv.ParseBool), clingy.Boolean).(bool)
	detail := params.Flag("detail", "include both refs and deps", false,
		clingy.Transform(strconv.ParseBool), clingy.Boolean).(bool)
	if detail {
		c.showRefs = true
		c.showDeps = true
	}
	c.args = params.Arg("specifier", "declaration specifier (e.g. Server, ./pkg.Name, file.go:Name)",
		clingy.Repeated, clingy.Optional).([]string)
}

func (c *cmdLs) Execute(ctx context.Context) error {
	ix, absDir, err := loadIndex()
	if err != nil {
		return err
	}
	warnLoadErrors(ctx, ix)

	var files []lsFile
	if len(c.args) == 0 {
		files = collectDecls(ix, absDir, nil)
	} else {
		filter, err := buildFilter(ix, absDir, c.args)
		if err != nil {
			return err
		}
		files = collectDecls(ix, absDir, filter)
	}

	if c.showRefs || c.showDeps {
		enrichDecls(ix, files, lsDetail{refs: c.showRefs, deps: c.showDeps})
	}

	w := clingy.Stdout(ctx)
	if c.jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(files)
	}

	for i, f := range files {
		if i > 0 {
			fmt.Fprintln(w)
		}
		header := f.File + "  (package " + f.Package
		if f.BuildTag != "" {
			header += ", " + f.BuildTag
		}
		header += ")"
		fmt.Fprintln(w, header)

		for _, d := range f.Decls {
			name := d.Name
			if d.Receiver != "" {
				name = d.Receiver + "." + name
			}
			lines := "lines"
			if d.Lines == 1 {
				lines = "line"
			}
			extra := ""
			if d.Refs != nil {
				extra += fmt.Sprintf("  %d refs", *d.Refs)
			}
			if len(d.Deps) > 0 {
				extra += "  deps: " + strings.Join(d.Deps, ", ")
			}
			fmt.Fprintf(w, "  %-7s %-30s %d:%d\t%d %s%s\n",
				d.Kind, name, d.Line, d.EndLine, d.Lines, lines, extra)
		}
	}
	return nil
}

// lsFilter tracks which declarations to include based on specifier arguments.
type lsFilter struct {
	groups map[*mast.Group]bool // declarations to show, including methods of selected types
}

func (f *lsFilter) match(ix *mast.Index, ident *ast.Ident) bool {
	if f == nil {
		return true
	}
	return f.groups[ix.Group(ident)]
}

// buildFilter parses specifier arguments and resolves them against the index
// to the declaration groups they select. A type selects its methods too;
// Type.Method selects just that method. Build-tag variants share a group, so
// they are listed together.
func buildFilter(ix *mast.Index, absDir string, args []string) (*lsFilter, error) {
	f := &lsFilter{groups: make(map[*mast.Group]bool)}
	for _, arg := range args {
		item, err := rules.ParseItem(arg)
		if err != nil {
			return nil, fmt.Errorf("parsing %q: %w", arg, err)
		}
		item, source, err := relo.ResolveItem(ix, item, absDir)
		if err != nil {
			return nil, err
		}
		id, err := findItem(ix, item, source)
		if err != nil {
			return nil, err
		}
		grp := ix.Group(id)
		if grp == nil {
			return nil, fmt.Errorf("no group for %q", arg)
		}
		if item.Field != "" && grp.Kind != mast.ObjectMethod {
			// A field is not a top-level declaration; show the type or
			// variable that declares it.
			var owner *ast.Ident
			if def := grp.FindIdent(id, mast.IdentDef); def != nil && def.File != nil {
				owner = ownerIdent(def.File.Syntax, id)
			}
			if grp = ix.Group(owner); grp == nil {
				return nil, fmt.Errorf("no declaration owns %q", arg)
			}
		}
		f.groups[grp] = true
		if item.Field == "" && grp.Kind == mast.ObjectTypeName {
			for _, m := range collectTypeMethods(ix, grp) {
				f.groups[m] = true
			}
		}
	}
	return f, nil
}

// ownerIdent returns the name of the top-level type or variable whose
// declaration contains id, or nil.
func ownerIdent(file *ast.File, id *ast.Ident) *ast.Ident {
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || id.Pos() < gd.Pos() || id.End() > gd.End() {
			continue
		}
		for _, spec := range gd.Specs {
			if id.Pos() < spec.Pos() || id.End() > spec.End() {
				continue
			}
			switch s := spec.(type) {
			case *ast.TypeSpec:
				return s.Name
			case *ast.ValueSpec:
				return s.Names[0]
			}
		}
	}
	return nil
}

type lsFile struct {
	File     string    `json:"file"`
	Package  string    `json:"package"`
	BuildTag string    `json:"build_tag,omitempty"`
	Decls    []lsEntry `json:"decls"`
}

type lsEntry struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Receiver string   `json:"receiver,omitempty"`
	Line     int      `json:"line"`
	EndLine  int      `json:"end"`
	Lines    int      `json:"lines"`
	Refs     *int     `json:"refs,omitempty"`
	Deps     []string `json:"deps,omitempty"`

	ident  *ast.Ident // defining ident, not serialized
	syntax *ast.File  // file declaring ident, not serialized
}

func collectDecls(ix *mast.Index, absDir string, filter *lsFilter) []lsFile {
	files := []lsFile{} // emit [] rather than null in --json output
	for _, pkg := range ix.Pkgs {
		for _, file := range pkg.Files {
			rel, err := filepath.Rel(absDir, file.Path)
			if err != nil {
				rel = file.Path
			}
			rel = filepath.ToSlash(rel)

			var decls []lsEntry
			for _, decl := range file.Syntax.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					entry := lsEntry{
						Name:   d.Name.Name,
						Kind:   "func",
						ident:  d.Name,
						syntax: file.Syntax,
					}
					if d.Recv != nil {
						entry.Kind = "method"
						entry.Receiver = mast.ReceiverTypeName(d.Recv)
					}
					if !filter.match(ix, d.Name) {
						continue
					}
					entry.Line, entry.EndLine = declLines(ix.Fset, d, d.Doc)
					entry.Lines = entry.EndLine - entry.Line + 1
					decls = append(decls, entry)

				case *ast.GenDecl:
					if d.Tok == token.IMPORT {
						continue
					}
					kind := genDeclKind(d.Tok)
					singleSpec := len(d.Specs) == 1
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.TypeSpec:
							if !filter.match(ix, s.Name) {
								continue
							}
							entry := lsEntry{Name: s.Name.Name, Kind: kind, ident: s.Name, syntax: file.Syntax}
							if singleSpec {
								entry.Line, entry.EndLine = declLines(ix.Fset, d, d.Doc)
							} else {
								entry.Line, entry.EndLine = declLines(ix.Fset, s, s.Doc)
							}
							entry.Lines = entry.EndLine - entry.Line + 1
							decls = append(decls, entry)
						case *ast.ValueSpec:
							for _, name := range s.Names {
								if !filter.match(ix, name) {
									continue
								}
								entry := lsEntry{Name: name.Name, Kind: kind, ident: name, syntax: file.Syntax}
								if singleSpec {
									entry.Line, entry.EndLine = declLines(ix.Fset, d, d.Doc)
								} else {
									entry.Line, entry.EndLine = declLines(ix.Fset, s, s.Doc)
								}
								entry.Lines = entry.EndLine - entry.Line + 1
								decls = append(decls, entry)
							}
						}
					}
				}
			}

			if len(decls) == 0 {
				continue
			}
			f := lsFile{
				File:    rel,
				Package: pkg.Name,
				Decls:   decls,
			}
			if file.BuildTag != "" {
				f.BuildTag = file.BuildTag
			}
			files = append(files, f)
		}
	}
	return files
}

// lsDetail selects which extra per-declaration data enrichDecls computes.
type lsDetail struct {
	refs bool
	deps bool
}

// enrichDecls populates Refs and Deps on each entry by looking up the
// declaration in the index.
func enrichDecls(ix *mast.Index, files []lsFile, detail lsDetail) {
	for fi := range files {
		for di := range files[fi].Decls {
			d := &files[fi].Decls[di]
			if d.ident == nil {
				continue
			}

			grp := ix.Group(d.ident)
			if grp == nil {
				continue
			}

			if detail.refs {
				n := countRefs(grp)
				d.Refs = &n
			}

			if detail.deps {
				// Look in the entry's own file: build-tag variants share a
				// group but each has its own declaration.
				node := findDeclNode(d.syntax, d.ident)
				if node == nil {
					continue
				}
				d.Deps = collectDeclDeps(ix, node, grp)
			}
		}
	}
}

func countRefs(grp *mast.Group) int {
	n := 0
	for _, id := range grp.Idents {
		if id.Kind == mast.IdentUse {
			n++
		}
	}
	return n
}

func collectDeclDeps(ix *mast.Index, node ast.Node, self *mast.Group) []string {
	seen := map[*mast.Group]bool{self: true}
	var names []string

	ast.Inspect(node, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		ref := packageReference(ix, ident)
		if ref == nil || seen[ref] {
			return true
		}
		// Only include types, funcs, vars, consts — skip fields and methods.
		switch ref.Kind {
		case mast.ObjectTypeName, mast.ObjectFunc, mast.ObjectVar, mast.ObjectConst:
			seen[ref] = true
			names = append(names, ref.Name)
		}
		return true
	})

	sort.Strings(names)
	return names
}

// warnLoadErrors prints the errors met while loading packages, such as
// syntax errors, so results drawn from broken code are not taken at face
// value.
func warnLoadErrors(ctx context.Context, ix *mast.Index) {
	for _, err := range ix.Errors {
		fmt.Fprintf(clingy.Stderr(ctx), "warning: %v\n", err)
	}
}

func declLines(fset *token.FileSet, node ast.Node, doc *ast.CommentGroup) (start, end int) {
	start = fset.PositionFor(node.Pos(), false).Line
	if doc != nil {
		if docLine := fset.PositionFor(doc.Pos(), false).Line; docLine < start {
			start = docLine
		}
	}
	end = fset.PositionFor(node.End(), false).Line
	// A declaration cut short by a syntax error may have no end position.
	end = max(end, start)
	return start, end
}

func genDeclKind(tok token.Token) string {
	switch tok {
	case token.TYPE:
		return "type"
	case token.VAR:
		return "var"
	case token.CONST:
		return "const"
	default:
		return "unknown"
	}
}
