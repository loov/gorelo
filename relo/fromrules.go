package relo

import (
	"errors"
	"fmt"
	"go/ast"
	"path"
	"path/filepath"
	"strings"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/rules"
)

// FromRules converts parsed rules into Relo and FileMove instructions by
// resolving each item's definition in the index. Relative destinations and
// file sources in the rules are joined with dir, so MoveTo and FileMove
// paths are absolute when dir is; pass "." to keep them relative to the
// working directory.
func FromRules(ix *mast.Index, parsed []rules.Rule, dir string) ([]Relo, []FileMove, error) {
	var relos []Relo
	var fileMoves []FileMove
	for _, rule := range parsed {
		moves := 0 // items that use rule.Dest
		for _, item := range rule.Items {
			if item.IsFileMove {
				from := rulePath(dir, item.Source)
				to := rulePath(dir, rule.Dest)
				fileMoves = append(fileMoves, FileMove{From: from, To: to})
				moves++
				continue
			}

			item, source, err := ResolveItem(ix, item, dir)
			if err != nil {
				return nil, nil, err
			}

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
				// Start=Server.Start — find function Start.
				if item.Field != "" {
					return nil, nil, fmt.Errorf("cannot attach %s.%s: only a function can become a method", item.Name, item.Field)
				}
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
						if _, ok := lookupPackage(ix, "./"+item.Name, dir); ok && item.Source == "" {
							return nil, nil, fmt.Errorf("could not find field %q in struct %q; for package ./%s write ./%s.%s",
								item.Field, item.Name, item.Name, item.Name, item.Field)
						}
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
				if grp := ix.Group(id); grp != nil && grp.Kind == mast.ObjectTypeName {
					return nil, nil, fmt.Errorf("%s.%s is an embedded field; name the embedded type directly", item.Name, item.Field)
				}
				r.Ident = id
				r.Rename = item.FieldRename
				r.Remove = item.Remove

			default:
				defs := ix.FindDefs(item.Name, source)
				if len(defs) == 0 {
					src := ""
					if item.Source != "" {
						src = " in " + item.Source
					}
					return nil, nil, fmt.Errorf("could not find definition for %q%s", item.Name, src)
				}
				// A bare name falls back to a method; moving one by it
				// is too easy to do by accident.
				if rule.Dest != "" && defs[0].Recv != "" {
					return nil, nil, fmt.Errorf("%q is a method; write %s.%s to move it", item.Name, defs[0].Recv, item.Name)
				}
				r.Ident = defs[0].Ident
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
					r.MoveTo = rulePath(dir, rule.Dest)
					moves++
				}
				// Moving a declaration into the file that holds it
				// is at most a rename.
				if r.MoveTo != "" && !r.Detach && r.MethodOf == "" && sameFile(ix.Fset.PositionFor(r.Ident.Pos(), false).Filename, r.MoveTo) {
					if r.Rename == "" {
						return nil, nil, fmt.Errorf("%q is already in %s", item.Name, rule.Dest)
					}
					r.MoveTo = ""
				}
			}
			relos = append(relos, r)
		}
		if rule.Dest != "" && moves == 0 {
			return nil, nil, fmt.Errorf("nothing in the rule moves to %s: fields and locals are renamed in place, so drop the destination", rule.Dest)
		}
	}
	return relos, fileMoves, nil
}

// sameFile reports whether paths a and b name the same file.
func sameFile(a, b string) bool {
	if a == b {
		return true
	}
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	return errA == nil && errB == nil && realPath(aa) == realPath(bb)
}

// ResolveSource rewrites a user-supplied source qualifier into a form the
// mast.Index lookups accept. A source like "./pkg" or an absolute directory
// is translated to the matching package's import path. A file source
// written relative to dir ("./a.go", "../x/a.go") or as an absolute path
// names one file and is translated to that file's path in the index, with
// symlinks resolved on both sides. Other file sources match any file with
// that path suffix; an import-path-like source passes through unchanged.
func ResolveSource(ix *mast.Index, source, dir string) string {
	if pkgPath, ok := lookupPackage(ix, source, dir); ok {
		return pkgPath
	}
	if strings.HasSuffix(source, ".go") && (filepath.IsAbs(filepath.FromSlash(source)) ||
		strings.HasPrefix(source, "./") || strings.HasPrefix(source, "../")) {
		want := lookupPath(dir, source)
		real := realPath(want)
		for _, pkg := range ix.Pkgs {
			for _, f := range pkg.Files {
				if f.Path == want || f.Path == real {
					return f.Path
				}
			}
		}
		// The index may hold the path through a different symlink;
		// resolving every file is slow, so it comes last.
		for _, pkg := range ix.Pkgs {
			for _, f := range pkg.Files {
				if filepath.Base(f.Path) == filepath.Base(real) && realPath(f.Path) == real {
					return f.Path
				}
			}
		}
		return want
	}
	return source
}

// realPath returns p with symlinks resolved, or p when that fails.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// ResolveItem resolves item like ResolveItemSource and also returns an
// error when the item names more than one declaration, field or method,
// such as a bare name defined in two packages, so that no caller silently
// picks the first.
func ResolveItem(ix *mast.Index, item rules.Item, dir string) (rules.Item, string, error) {
	item, source, err := ResolveItemSource(ix, item, dir)
	if err != nil {
		return item, source, err
	}
	var defs []mast.Def
	if item.Field != "" {
		defs = ix.FindFieldDefs(item.Name, item.Field, source)
	} else {
		defs = ix.FindDefs(item.Name, source)
	}
	if len(defs) > 1 {
		return item, source, ambiguousError(item, defs, dir)
	}
	return item, source, nil
}

// ambiguousError describes the definitions an item matches and how to
// name each of them.
func ambiguousError(item rules.Item, defs []mast.Def, dir string) error {
	samePkg := true
	for _, d := range defs[1:] {
		samePkg = samePkg && d.File.Pkg.Path == defs[0].File.Pkg.Path
	}
	var b strings.Builder
	name := item.Name
	if item.Field != "" {
		name += "." + item.Field
	}
	fmt.Fprintf(&b, "%q is ambiguous; it matches:", name)
	seen := make(map[string]bool)
	duplicate := false
	for _, d := range defs {
		// A method found by its bare name is qualified by its type.
		qualified := item.Name
		if d.Recv != "" && item.Field == "" {
			qualified = d.Recv + "." + item.Name
		}
		if item.Field != "" {
			qualified += "." + item.Field
		}
		if !samePkg {
			source := packageSpec(d.File, dir)
			sep := "."
			if !strings.Contains(source, "/") {
				sep = ":"
			}
			qualified = source + sep + qualified
		}
		pos := d.File.Path
		if rel, err := filepath.Rel(dir, pos); err == nil && !strings.HasPrefix(rel, "..") {
			pos = filepath.ToSlash(rel)
		}
		if item.Name == "init" && d.Recv == "" {
			file := filepath.ToSlash(pos)
			if !filepath.IsAbs(pos) {
				file = "./" + file
			}
			qualified = file + ":init"
		}
		if seen[qualified] {
			duplicate = true
		}
		seen[qualified] = true
		fmt.Fprintf(&b, "\n\t%s (in %s)", qualified, pos)
	}
	if duplicate {
		b.WriteString("\nidentical forms cannot be distinguished by a rule")
	} else {
		b.WriteString("\nwrite one of these forms to pick one")
	}
	return errors.New(b.String())
}

// packageSpec returns how a rule names the package of file: "./dir"
// relative to dir, or the import path when the package is dir itself,
// lies outside it, or is an external test package, which "./dir" would
// not tell apart from the package under test.
func packageSpec(file *mast.File, dir string) string {
	rel, err := filepath.Rel(dir, filepath.Dir(file.Path))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || strings.HasSuffix(file.Pkg.Name, "_test") {
		return file.Pkg.Path
	}
	return "./" + filepath.ToSlash(rel)
}

// ResolveItemSource resolves item's source like ResolveSource and
// returns the item to look up. rules.ParseItem ends a package path at the
// first "." after the last "/", so "gopkg.in/yaml.v3.Node" parses as
// package "gopkg.in/yaml" with name "v3" and field "Node".
// ResolveItemSource tries that split and then moves it right one "." at a
// time, and picks the split whose package exists and defines the named
// declaration. When more than one split does, it returns an error naming
// two of them; a "#" in the item fixes the split. When no split defines
// the declaration, the first split whose package exists is returned, so
// the caller's lookup reports the missing name. Without any matching
// package the item is returned unchanged.
//
// Unlike ResolveItem it accepts an item that matches several
// declarations, for callers that work on the whole set.
func ResolveItemSource(ix *mast.Index, item rules.Item, dir string) (rules.Item, string, error) {
	if item.SourceExact || !strings.Contains(item.Source, "/") || strings.HasSuffix(item.Source, ".go") {
		return item, ResolveSource(ix, item.Source, dir), nil
	}
	type split struct {
		item   rules.Item
		source string
	}
	var first *split
	var found []split
	for cand, ok := item, true; ok; cand, ok = shiftSource(cand) {
		pkgPath, exists := lookupPackage(ix, cand.Source, dir)
		if !exists {
			continue
		}
		if first == nil {
			first = &split{cand, pkgPath}
		}
		if definesItem(ix, cand, pkgPath) {
			found = append(found, split{cand, pkgPath})
		}
	}
	switch {
	case len(found) > 1:
		return item, item.Source, fmt.Errorf("ambiguous package path: %s and %s both exist; write %q or %q to pick one",
			describeSplit(found[0].item), describeSplit(found[1].item),
			explicitForm(found[0].item), explicitForm(found[1].item))
	case len(found) == 1:
		return found[0].item, found[0].source, nil
	case first != nil:
		return first.item, first.source, nil
	}
	return item, item.Source, nil
}

// definesItem reports whether the package at source defines the
// declaration, field or method that it names.
func definesItem(ix *mast.Index, it rules.Item, source string) bool {
	if strings.ContainsAny(it.Name+it.Field, "*?") {
		return matchesFuncGlob(ix, it, source)
	}
	if it.Field != "" && it.MethodOf == "" {
		if ix.FindFieldDef(it.Name, it.Field, source) != nil {
			return true
		}
		// An ambiguous local still competes with a dotted package path.
		locals, err := findLocalDefs(ix, it, source)
		return err != nil || len(locals) > 0
	}
	return it.Field == "" && ix.FindDef(it.Name, source) != nil
}

// matchesFuncGlob distinguishes ./yaml.v3.* from the methods of v3
// in ./yaml. The grep and coverage callers validate glob syntax.
func matchesFuncGlob(ix *mast.Index, it rules.Item, source string) bool {
	matches := func(pattern, name string) bool {
		ok, err := path.Match(pattern, name)
		return err == nil && ok
	}
	for _, pkg := range ix.Pkgs {
		if pkg.Path != source {
			continue
		}
		for _, file := range pkg.Files {
			for _, decl := range file.Syntax.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				if it.Field == "" {
					if matches(it.Name, fd.Name.Name) {
						return true
					}
				} else if fd.Recv != nil && matches(it.Name, mast.ReceiverTypeName(fd.Recv)) && matches(it.Field, fd.Name.Name) {
					return true
				}
			}
		}
	}
	return false
}

// describeSplit formats it as "<name> in <package>".
func describeSplit(it rules.Item) string {
	name := it.Name
	if it.Field != "" {
		name += "." + it.Field
	}
	return name + " in " + it.Source
}

// explicitForm spells it so that rules.ParseItem ends the package path at
// it.Source: with "#" after the type name, or with "source:name" when
// there is no field to put a "#" before. The operation after "=" is kept.
func explicitForm(it rules.Item) string {
	var op string
	switch {
	case it.Remove:
		op = "=-"
	case it.Detach:
		op = "=!" + it.FieldRename
	case it.MethodOf != "":
		op = "=" + it.MethodOf + "#" + it.Rename
	case it.FieldRename != "":
		op = "=" + it.FieldRename
	case it.Rename != "":
		op = "=" + it.Rename
	}
	if it.Field == "" {
		return it.Source + ":" + it.Name + op
	}
	return it.Source + "." + it.Name + "#" + it.Field + op
}

// shiftSource moves the first name segment of it into its package path:
// "pkg" + "v3" + "Node.Kind" becomes "pkg.v3" + "Node" + "Kind".
func shiftSource(it rules.Item) (rules.Item, bool) {
	if it.Field == "" {
		return it, false
	}
	name, field, _ := strings.Cut(it.Field, ".")
	it.Source += "." + it.Name
	it.Name, it.Field = name, field
	if field == "" {
		if it.Detach {
			return it, false
		}
		if it.MethodOf == "" {
			it.Rename, it.FieldRename = it.FieldRename, ""
		}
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
	abs := lookupPath(dir, source)
	for _, pkg := range ix.Pkgs {
		if len(pkg.Files) == 0 {
			continue
		}
		if filepath.Dir(pkg.Files[0].Path) == abs {
			return pkg.Path, true
		}
	}
	// Compare with symlinks resolved, for /tmp and /private/tmp.
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	for _, pkg := range ix.Pkgs {
		if len(pkg.Files) > 0 && realPath(filepath.Dir(pkg.Files[0].Path)) == real {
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

// lookupPath compares a rule with absolute index paths even when
// FromRules keeps output paths relative to the working directory.
func lookupPath(dir, source string) string {
	p := rulePath(dir, source)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// rulePath turns a path written in a rule into a native path. Rules use
// forward slashes on every platform, so an absolute destination like
// C:/x/b.go must still be cleaned into C:\x\b.go on Windows.
func rulePath(dir, p string) string {
	p = filepath.FromSlash(p)
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return filepath.Clean(p)
}
