package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/zeebo/clingy"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/relo"
	"github.com/loov/gorelo/rules"
)

// cmdRefs shows where declarations are referenced.

type cmdRefs struct {
	jsonOutput bool
	args       []string
}

func (c *cmdRefs) Setup(params clingy.Parameters) {
	c.jsonOutput = params.Flag("json", "emit JSON output", false,
		clingy.Transform(strconv.ParseBool), clingy.Boolean).(bool)
	c.args = params.Arg("specifier", "declaration specifier (e.g. Server, ./pkg.Name, file.go:Name)",
		clingy.Repeated).([]string)
}

func (c *cmdRefs) Execute(ctx context.Context) error {
	ix, absDir, err := loadIndex()
	if err != nil {
		return err
	}
	warnLoadErrors(ctx, ix)

	results := []refsResult{} // emit [] rather than null in --json output
	for _, arg := range c.args {
		r, err := resolveRefs(ix, absDir, arg)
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
		var defs []string
		for _, d := range r.Defs {
			defs = append(defs, fmt.Sprintf("%s:%d", d.File, d.Line))
		}
		fmt.Fprintf(w, "%s  (%s, %s)\n", r.Name, r.Kind, strings.Join(defs, ", "))
		for _, ref := range r.Refs {
			fmt.Fprintf(w, "  %s:%d:%d\n", ref.File, ref.Line, ref.Col)
		}
		if len(r.Refs) == 0 {
			fmt.Fprintln(w, "  (no references)")
		}
	}
	return nil
}

type refsResult struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// DefFile and DefLine repeat Defs[0]; they predate Defs and stay
	// for JSON compatibility.
	DefFile string      `json:"def_file"`
	DefLine int         `json:"def_line"`
	Defs    []sourceLoc `json:"defs"` // one per build-tag variant
	Refs    []sourceLoc `json:"refs"`
}

type sourceLoc struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Col  int    `json:"col"`
}

// Pair a path on disk with its physical coordinates, even after //line.
func physicalLocation(ix *mast.Index, absDir string, id *ast.Ident) sourceLoc {
	pos := ix.Fset.PositionFor(id.Pos(), false)
	return sourceLoc{File: relPath(absDir, pos.Filename), Line: pos.Line, Col: pos.Column}
}

func resolveRefs(ix *mast.Index, absDir string, arg string) (refsResult, error) {
	item, err := parseQueryItem(arg)
	if err != nil {
		return refsResult{}, fmt.Errorf("parsing %q: %w", arg, err)
	}

	item, source, err := relo.ResolveItem(ix, item, absDir)
	if err != nil {
		return refsResult{}, err
	}

	id, err := findItem(ix, item, source)
	if err != nil {
		return refsResult{}, err
	}

	grp := ix.Group(id)
	if grp == nil {
		return refsResult{}, fmt.Errorf("no group for %q", arg)
	}

	// A declaration with one copy per build tag has several definitions.
	var defs []sourceLoc
	for _, ident := range grp.Idents {
		if ident.Kind != mast.IdentDef || ident.File == nil {
			continue
		}
		defs = append(defs, physicalLocation(ix, absDir, ident.Ident))
	}
	kind := grp.Kind
	uses := grp.Idents
	// An embedded name denotes the type in the syntax tree. The query
	// selects the field owned by this declaration in each build.
	if item.Field != "" && kind == mast.ObjectTypeName {
		kind = mast.ObjectField
		defs, uses = nil, nil
		file := ix.FilesByPath[ix.Fset.File(id.Pos()).Name()]
		owner := ix.Group(ownerIdent(file.Syntax, id, item.Name))
		if owner == nil {
			return refsResult{}, fmt.Errorf("no owner for %q", arg)
		}
		seen := make(map[*mast.Group]bool)
		for _, decl := range owner.Idents {
			if decl.Kind != mast.IdentDef || decl.File == nil {
				continue
			}
			field := ix.FindFieldDef(item.Name, item.Field, decl.File.Path)
			if field == nil || ix.Group(field) != grp {
				continue
			}
			defs = append(defs, physicalLocation(ix, absDir, field))
			if fg := ix.EmbeddedFieldGroup(field); fg != nil && !seen[fg] {
				uses = append(uses, fg.Idents...)
				seen[fg] = true
			}
		}
	}
	sortLocs(defs)
	var defFile string
	var defLine int
	if len(defs) > 0 {
		defFile, defLine = defs[0].File, defs[0].Line
	}

	name := grp.Name
	if item.Field != "" {
		name = item.Name + "." + item.Field
	}

	refs := []sourceLoc{}
	for _, ident := range uses {
		if ident.Kind != mast.IdentUse || ident.File == nil {
			continue
		}
		refs = append(refs, physicalLocation(ix, absDir, ident.Ident))
	}

	sortLocs(refs)

	return refsResult{
		Name:    name,
		Kind:    objectKindString(kind),
		DefFile: defFile,
		DefLine: defLine,
		Defs:    defs,
		Refs:    refs,
	}, nil
}

func sortLocs(locs []sourceLoc) {
	sort.Slice(locs, func(i, j int) bool {
		if locs[i].File != locs[j].File {
			return locs[i].File < locs[j].File
		}
		if locs[i].Line != locs[j].Line {
			return locs[i].Line < locs[j].Line
		}
		return locs[i].Col < locs[j].Col
	})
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
	default:
		return "unknown"
	}
}

// findItem returns the defining ident for a parsed specifier: the
// declaration itself, or the field or method named after '#'.
func findItem(ix *mast.Index, item rules.Item, source string) (*ast.Ident, error) {
	if item.Field != "" {
		id := ix.FindFieldDef(item.Name, item.Field, source)
		if id == nil {
			return nil, fmt.Errorf("could not find field/method %q on %q", item.Field, item.Name)
		}
		return id, nil
	}
	id := ix.FindDef(item.Name, source)
	if id == nil {
		src := ""
		if item.Source != "" {
			src = " in " + item.Source
		}
		return nil, fmt.Errorf("could not find %q%s", item.Name, src)
	}
	return id, nil
}

func relPath(absDir, path string) string {
	rel, err := filepath.Rel(absDir, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

// parseQueryItem accepts a declaration selector without a relocation action.
func parseQueryItem(arg string) (rules.Item, error) {
	item, err := rules.ParseItem(arg)
	if err != nil {
		return rules.Item{}, err
	}
	if item.Rename != "" || item.FieldRename != "" || item.Detach || item.Remove || item.MethodOf != "" {
		return rules.Item{}, fmt.Errorf("query specifier must not contain '='")
	}
	return item, nil
}
