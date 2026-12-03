package relo

import (
	"fmt"
	"go/ast"
	"path/filepath"
	"strings"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/rules"
)

// FromRules converts parsed rules into Relo and FileMove instructions by
// resolving each item's definition in the index. The dir parameter is joined
// with rule destinations to produce absolute MoveTo paths; pass "." to use
// destinations as-is.
func FromRules(ix *mast.Index, parsed []rules.Rule, dir string) ([]Relo, []FileMove, error) {
	var relos []Relo
	var fileMoves []FileMove
	for _, rule := range parsed {
		for _, item := range rule.Items {
			if item.IsFileMove {
				from := item.Source
				if !filepath.IsAbs(from) {
					from = filepath.Join(dir, from)
				}
				to := rule.Dest
				if !filepath.IsAbs(to) {
					to = filepath.Join(dir, to)
				}
				fileMoves = append(fileMoves, FileMove{From: from, To: to})
				continue
			}

			item, source := ResolveItem(ix, item, dir)

			var r Relo

			switch {
			case item.Detach:
				// Detach: Server.Start=! — find method Start on type Server.
				id := ix.FindFieldDef(item.Name, item.Field, source)
				if id == nil {
					return nil, nil, fmt.Errorf("could not find method %q on type %q", item.Field, item.Name)
				}
				r.Ident = id
				r.Rename = item.FieldRename
				r.Detach = true

			case item.MethodOf != "":
				// @attach Server: Start — find function Start.
				id := ix.FindDef(item.Name, source)
				if id == nil {
					src := ""
					if item.Source != "" {
						src = " in " + item.Source
					}
					return nil, nil, fmt.Errorf("could not find definition for %q%s", item.Name, src)
				}
				r.Ident = id
				r.Rename = item.Rename
				r.MethodOf = item.MethodOf

			case item.Field != "":
				id := ix.FindFieldDef(item.Name, item.Field, source)
				if id == nil {
					locals, err := findLocalDefs(ix, item, source)
					if err != nil {
						return nil, nil, err
					}
					if len(locals) == 0 {
						return nil, nil, fmt.Errorf("could not find field %q in struct %q", item.Field, item.Name)
					}
					if item.Remove {
						return nil, nil, fmt.Errorf("local %q in %q cannot be removed", locals[0].Name, item.Name)
					}
					if rule.Dest != "" && item.FieldRename == "" {
						return nil, nil, fmt.Errorf("local %q in %q cannot be moved, only renamed", locals[0].Name, item.Name)
					}
					for _, id := range locals {
						relos = append(relos, Relo{Ident: id, Rename: item.FieldRename})
					}
					continue
				}
				r.Ident = id
				r.Rename = item.FieldRename
				r.Remove = item.Remove

			default:
				id := ix.FindDef(item.Name, source)
				if id == nil {
					src := ""
					if item.Source != "" {
						src = " in " + item.Source
					}
					return nil, nil, fmt.Errorf("could not find definition for %q%s", item.Name, src)
				}
				r.Ident = id
				r.Rename = item.Rename
				r.Remove = item.Remove
			}

			if r.Remove && rule.Dest != "" {
				return nil, nil, fmt.Errorf("%q cannot be both removed and moved to %q", item.Name, rule.Dest)
			}
			if rule.Dest != "" {
				// Fields cannot be moved, only renamed. Skip MoveTo
				// for field renames so they work inside <- / -> blocks.
				// Bare field references (no rename) still get MoveTo
				// so that resolve catches them as errors.
				grp := ix.Group(r.Ident)
				if grp == nil || grp.Kind != mast.ObjectField || r.Rename == "" {
					r.MoveTo = rule.Dest
					if !filepath.IsAbs(r.MoveTo) {
						r.MoveTo = filepath.Join(dir, r.MoveTo)
					}
				}
			}
			relos = append(relos, r)
		}
	}
	return relos, fileMoves, nil
}

// ResolveSource rewrites a user-supplied source qualifier into a form the
// mast.Index lookups accept. A source like "./pkg" or an absolute directory
// is translated to the matching package's import path; a file-like source
// (ending in .go) or an import-path-like source passes through unchanged.
func ResolveSource(ix *mast.Index, source, dir string) string {
	if pkgPath, ok := lookupPackage(ix, source, dir); ok {
		return pkgPath
	}
	return source
}

// ResolveItem resolves item's source like ResolveSource and returns the
// item to look up. rules.ParseItem ends a package path at the first "."
// after the last "/", so "gopkg.in/yaml.v3.Node" parses as package
// "gopkg.in/yaml" with name "v3" and field "Node". When that package does
// not exist, ResolveItem moves the split right one "." at a time until a
// package matches. Without a match the item is returned unchanged.
func ResolveItem(ix *mast.Index, item rules.Item, dir string) (rules.Item, string) {
	if !strings.Contains(item.Source, "/") || strings.HasSuffix(item.Source, ".go") {
		return item, ResolveSource(ix, item.Source, dir)
	}
	for cand, ok := item, true; ok; cand, ok = shiftSource(cand) {
		if pkgPath, found := lookupPackage(ix, cand.Source, dir); found {
			return cand, pkgPath
		}
	}
	return item, item.Source
}

// shiftSource moves the first name segment of it into its package path:
// "pkg" + "v3" + "Node.Kind" becomes "pkg.v3" + "Node" + "Kind".
func shiftSource(it rules.Item) (rules.Item, bool) {
	if it.Field == "" || it.MethodOf != "" {
		return it, false
	}
	name, field, _ := strings.Cut(it.Field, ".")
	it.Source += "." + it.Name
	it.Name, it.Field = name, field
	if field == "" {
		if it.Detach {
			return it, false
		}
		it.Rename, it.FieldRename = it.FieldRename, ""
	}
	return it, true
}

// lookupPackage finds the import path of the package source refers to,
// either by import path or by directory relative to dir.
func lookupPackage(ix *mast.Index, source, dir string) (string, bool) {
	if source == "" || strings.HasSuffix(source, ".go") {
		return "", false
	}
	for _, pkg := range ix.Pkgs {
		if pkg.Path == source {
			return source, true
		}
	}
	if !strings.Contains(source, "/") && !strings.HasPrefix(source, ".") {
		return "", false
	}
	abs := source
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(dir, abs)
	}
	abs = filepath.Clean(abs)
	for _, pkg := range ix.Pkgs {
		if len(pkg.Files) == 0 {
			continue
		}
		if filepath.Dir(pkg.Files[0].Path) == abs {
			return pkg.Path, true
		}
	}
	return "", false
}

// findLocalDefs looks up item as a local of a function or method:
// F.w names local w of function F, and T.M.t names local t of method
// T.M. It returns nil when item has neither shape or nothing matches.
func findLocalDefs(ix *mast.Index, item rules.Item, source string) ([]*ast.Ident, error) {
	parts := strings.Split(item.Field, ".")
	switch len(parts) {
	case 1:
		return ix.FindLocalDefs("", item.Name, parts[0], source)
	case 2:
		return ix.FindLocalDefs(item.Name, parts[0], parts[1], source)
	}
	return nil, nil
}
