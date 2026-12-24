package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"iter"
	"maps"
	"sort"
	"strconv"

	"github.com/zeebo/clingy"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/relo"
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
	item, err := parseQueryItem(arg)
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

	nodes := declNodes(grp)
	if len(nodes) == 0 || (item.Field != "" && grp.Kind == mast.ObjectTypeName) {
		return depsResult{}, fmt.Errorf("deps works on declarations and methods, not fields or interface methods: %q", arg)
	}

	// Report the variant the specifier named, e.g. file_linux.go:Name.
	defIdent := grp.FindIdent(id, mast.IdentDef)
	if defIdent == nil {
		defIdent = grp.DefIdent()
	}
	if defIdent == nil || defIdent.File == nil {
		return depsResult{}, fmt.Errorf("no definition found for %q", arg)
	}

	// Walk the declarations of every build-tag variant and collect
	// referenced groups.
	skip := map[*mast.Group]bool{grp: true} // exclude self
	if grp.Kind == mast.ObjectTypeName {
		for _, method := range collectTypeMethods(ix, grp) {
			skip[method] = true
			nodes = append(nodes, declNodes(method)...)
		}
	}
	refs := declDeps(ix, nodes, skip)
	names := depNames(refs)
	deps := make([]depsEntry, 0, len(refs))
	for i, ref := range refs {
		pos := physicalLocation(ix, absDir, ref.DefIdent().Ident)
		deps = append(deps, depsEntry{
			Name: names[i],
			Kind: objectKindString(ref.Kind),
			File: pos.File,
			Line: pos.Line,
		})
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

	pos := physicalLocation(ix, absDir, defIdent.Ident)
	return depsResult{
		Name:    name,
		Kind:    objectKindString(grp.Kind),
		DefFile: pos.File,
		DefLine: pos.Line,
		Deps:    deps,
	}, nil
}

// packageReference returns the package-level type, func, var or const,
// or the method, that id uses, or nil. Only uses create dependencies;
// import names, labels and fields do not.
func packageReference(ix *mast.Index, id *ast.Ident) *mast.Group {
	g := ix.Group(id)
	if g == nil || ix.IdentUse(id) == nil {
		return nil
	}
	switch g.Kind {
	case mast.ObjectFunc:
		return g
	case mast.ObjectMethod:
		// Methods of local and inline interfaces have no declaration
		// that a dependency query can select independently.
		def := g.DefIdent()
		if def != nil && def.File != nil && (g.IsPackageScope() || ownerIdent(def.File.Syntax, def.Ident, "") != nil) {
			return g
		}
	case mast.ObjectTypeName, mast.ObjectVar, mast.ObjectConst:
		if g.IsPackageScope() {
			return g
		}
	}
	return nil
}

// declDeps returns the locally defined groups that nodes use, as packageReference
// selects them, each once and in order of first use, skipping those in
// skip. deps and ls --deps share it so they agree.
func declDeps(ix *mast.Index, nodes []ast.Node, skip map[*mast.Group]bool) []*mast.Group {
	seen := maps.Clone(skip)
	if seen == nil {
		seen = make(map[*mast.Group]bool)
	}
	var refs []*mast.Group
	for _, node := range nodes {
		ast.Inspect(node, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			if ref := packageReference(ix, ident); ref != nil && !seen[ref] {
				seen[ref] = true
				if def := ref.DefIdent(); def != nil && def.File != nil {
					refs = append(refs, ref)
				}
			}
			return true
		})
	}
	return refs
}

// depNames names each group for a list of dependencies: a method as
// Type.Method, and a name that several groups share with its package
// path in front.
func depNames(groups []*mast.Group) []string {
	names := make([]string, len(groups))
	count := make(map[string]int)
	for i, g := range groups {
		names[i] = memberName(g)
		count[names[i]]++
	}
	for i, g := range groups {
		if count[names[i]] > 1 {
			names[i] = g.Pkg + "." + names[i]
		}
	}
	return names
}

// memberName returns g's name, as Type.Method when g is a method.
func memberName(g *mast.Group) string {
	def := g.DefIdent()
	if g.Kind != mast.ObjectMethod || def == nil || def.File == nil {
		return g.Name
	}
	if fd, ok := findDeclNode(def.File.Syntax, def.Ident).(*ast.FuncDecl); ok && fd.Recv != nil {
		return mast.ReceiverTypeName(fd.Recv) + "." + g.Name
	}
	if owner := ownerIdent(def.File.Syntax, def.Ident, ""); owner != nil { // interface method
		return owner.Name + "." + g.Name
	}
	return g.Name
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
// For one of several names with a value each, as in var a, b = f(), g(),
// it returns a spec holding only that name's value.
func findDeclNode(file *ast.File, ident *ast.Ident) ast.Node {
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == ident {
				return d
			}
		case *ast.GenDecl:
			for name, spec := range namedSpecs(d) {
				if name == ident {
					return spec
				}
			}
		}
	}
	return nil
}

// namedSpecs pairs each declaration with the type and values it depends
// on. Implicit constants repeat the previous explicit specification.
// A single multi-result expression supplies every name.
func namedSpecs(d *ast.GenDecl) iter.Seq2[*ast.Ident, ast.Spec] {
	return func(yield func(*ast.Ident, ast.Spec) bool) {
		var previous *ast.ValueSpec
		for _, spec := range d.Specs {
			switch s := spec.(type) {
			case *ast.TypeSpec:
				if !yield(s.Name, s) {
					return
				}
			case *ast.ValueSpec:
				source := s
				if d.Tok == token.CONST {
					if len(s.Values) == 0 && previous != nil {
						source = previous
					} else {
						previous = s
					}
				}
				for i, name := range s.Names {
					values := source.Values
					if len(s.Names) > 1 && len(values) == len(s.Names) {
						values = values[i : i+1]
					}
					part := s
					if source != s || len(values) != len(s.Values) {
						part = &ast.ValueSpec{Names: s.Names[i : i+1], Type: source.Type, Values: values}
					}
					if !yield(name, part) {
						return
					}
				}
			}
		}
	}
}
