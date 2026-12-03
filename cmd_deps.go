package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"sort"
	"strconv"

	"github.com/zeebo/clingy"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/relo"
	"github.com/loov/gorelo/rules"
)

// cmdDeps shows what a declaration depends on.

type cmdDeps struct {
	jsonOutput bool
	args       []string
}

func (c *cmdDeps) Setup(params clingy.Parameters) {
	c.jsonOutput = params.Flag("json", "emit JSON output", false,
		clingy.Transform(strconv.ParseBool), clingy.Boolean).(bool)
	c.args = params.Arg("specifier", "declaration specifier (e.g. Server, ./pkg.Name, file.go:Name)",
		clingy.Repeated).([]string)
}

func (c *cmdDeps) Execute(ctx context.Context) error {
	ix, absDir, err := loadIndex()
	if err != nil {
		return err
	}
	warnLoadErrors(ctx, ix)

	results := []depsResult{} // emit [] rather than null in --json output
	for _, arg := range c.args {
		r, err := resolveDeps(ix, absDir, arg)
		if err != nil {
			return err
		}
		results = append(results, r)
	}

	w := clingy.Stdout(ctx)
	if c.jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}

	for i, r := range results {
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "%s  (%s, %s:%d)\n", r.Name, r.Kind, r.DefFile, r.DefLine)
		for _, dep := range r.Deps {
			loc := dep.File + ":" + strconv.Itoa(dep.Line)
			fmt.Fprintf(w, "  %-7s %-30s %s\n", dep.Kind, dep.Name, loc)
		}
		if len(r.Deps) == 0 {
			fmt.Fprintln(w, "  (no dependencies)")
		}
	}
	return nil
}

type depsResult struct {
	Name    string      `json:"name"`
	Kind    string      `json:"kind"`
	DefFile string      `json:"def_file"`
	DefLine int         `json:"def_line"`
	Deps    []depsEntry `json:"deps"`
}

type depsEntry struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	File string `json:"file"`
	Line int    `json:"line"`
}

func resolveDeps(ix *mast.Index, absDir string, arg string) (depsResult, error) {
	item, err := rules.ParseItem(arg)
	if err != nil {
		return depsResult{}, fmt.Errorf("parsing %q: %w", arg, err)
	}

	item, source, err := relo.ResolveItem(ix, item, absDir)
	if err != nil {
		return depsResult{}, err
	}

	id, err := findItem(ix, item, source)
	if err != nil {
		return depsResult{}, err
	}

	grp := ix.Group(id)
	if grp == nil {
		return depsResult{}, fmt.Errorf("no group for %q", arg)
	}

	// Report the variant the specifier named, e.g. file_linux.go:Name.
	defIdent := grp.FindIdent(id, mast.IdentDef)
	if defIdent == nil {
		defIdent = grp.DefIdent()
	}
	if defIdent == nil || defIdent.File == nil {
		return depsResult{}, fmt.Errorf("no definition found for %q", arg)
	}

	nodes := declNodes(grp)
	if len(nodes) == 0 {
		return depsResult{}, fmt.Errorf("could not find declaration node for %q", arg)
	}

	// Walk the declarations of every build-tag variant and collect
	// referenced groups.
	seen := map[*mast.Group]bool{grp: true} // exclude self
	var deps []depsEntry

	inspect := func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		ref := ix.Group(ident)
		if ref == nil || seen[ref] || !ref.IsPackageScope() {
			return true
		}
		seen[ref] = true

		def := ref.DefIdent()
		if def == nil || def.File == nil {
			return true
		}

		deps = append(deps, depsEntry{
			Name: ref.Name,
			Kind: objectKindString(ref.Kind),
			File: relPath(absDir, def.File.Path),
			Line: ix.Fset.Position(def.Ident.Pos()).Line,
		})
		return true
	}
	for _, node := range nodes {
		ast.Inspect(node, inspect)
	}

	// Also collect dependencies from methods if the specifier is a type.
	if grp.Kind == mast.ObjectTypeName {
		collectMethodDeps(ix, grp, absDir, seen, &deps)
	}

	sort.Slice(deps, func(i, j int) bool {
		if deps[i].File != deps[j].File {
			return deps[i].File < deps[j].File
		}
		return deps[i].Line < deps[j].Line
	})

	name := grp.Name
	if item.Field != "" {
		name = item.Name + "." + item.Field
	}

	return depsResult{
		Name:    name,
		Kind:    objectKindString(grp.Kind),
		DefFile: relPath(absDir, defIdent.File.Path),
		DefLine: ix.Fset.Position(defIdent.Ident.Pos()).Line,
		Deps:    deps,
	}, nil
}

// collectMethodDeps walks all methods of a type and adds their dependencies.
func collectMethodDeps(ix *mast.Index, typeGrp *mast.Group, absDir string, seen map[*mast.Group]bool, deps *[]depsEntry) {
	methods := make(map[*mast.Group]bool)
	for _, m := range collectTypeMethods(ix, typeGrp) {
		methods[m] = true
	}
	for _, pkg := range ix.Pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Syntax.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || !methods[ix.Group(fd.Name)] {
					continue
				}

				ast.Inspect(fd, func(n ast.Node) bool {
					ident, ok := n.(*ast.Ident)
					if !ok {
						return true
					}
					ref := ix.Group(ident)
					if ref == nil || seen[ref] || !ref.IsPackageScope() {
						return true
					}
					// Skip the type itself and its methods.
					if ref == typeGrp || ref.Kind == mast.ObjectMethod {
						return true
					}
					seen[ref] = true

					def := ref.DefIdent()
					if def == nil || def.File == nil {
						return true
					}

					*deps = append(*deps, depsEntry{
						Name: ref.Name,
						Kind: objectKindString(ref.Kind),
						File: relPath(absDir, def.File.Path),
						Line: ix.Fset.Position(def.Ident.Pos()).Line,
					})
					return true
				})
			}
		}
	}
}

// declNodes returns the top-level declaration node of every definition in
// g. Build-tag variants of one declaration share a group, so there is one
// node per variant.
func declNodes(g *mast.Group) []ast.Node {
	var nodes []ast.Node
	for _, id := range g.Idents {
		if id.Kind != mast.IdentDef || id.File == nil {
			continue
		}
		if node := findDeclNode(id.File.Syntax, id.Ident); node != nil {
			nodes = append(nodes, node)
		}
	}
	return nodes
}

// findDeclNode finds the top-level declaration node containing ident.
func findDeclNode(file *ast.File, ident *ast.Ident) ast.Node {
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
						if len(d.Specs) == 1 {
							return d
						}
						return s
					}
				case *ast.ValueSpec:
					for _, name := range s.Names {
						if name == ident {
							if len(d.Specs) == 1 {
								return d
							}
							return s
						}
					}
				}
			}
		}
	}
	return nil
}
