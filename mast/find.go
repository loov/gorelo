package mast

import (
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
)

// FindDef searches loaded packages for a top-level definition with the given name
// and returns its defining *ast.Ident, suitable for use in relo.Relo.
//
// Package-level declarations (functions, types, variables, constants) take
// precedence over methods. A method is returned only as a fallback, when no
// package-level declaration with that name exists — this is what lets a bare
// method name like "Render" resolve when it is not shadowed by a top-level
// function. When both a top-level function and a method share a name, the
// top-level function wins, regardless of declaration order.
//
// If source is non-empty, the search is narrowed: source is matched against
// package import paths (exact match) and file paths (suffix match), so it can
// be a full import path like "example.com/pkg" or a relative file name like
// "model.go".
//
// Returns nil if no tracked definition is found.
func (ix *Index) FindDef(name, source string) *ast.Ident {
	return first(ix.FindDefs(name, source))
}

// Def is a definition found by FindDefs or FindFieldDefs.
type Def struct {
	Ident *ast.Ident
	File  *File
	Recv  string // receiver type name when Ident names a method
}

// FindDefs returns the definitions FindDef picks from, in the order it
// prefers them: the package-level declarations named name or, when there
// are none, the methods named name. Each group appears once, so the
// build-tag copies of one declaration count as one definition. More than
// one result means name is ambiguous.
func (ix *Index) FindDefs(name, source string) []Def {
	var decls, methods defSet
	for _, pkg := range ix.Pkgs {
		pkgMatch := source == "" || pkg.Path == source
		for _, file := range pkg.Files {
			if !pkgMatch && !fileMatchesSource(file.Path, source) {
				continue
			}
			for _, decl := range file.Syntax.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if d.Name.Name != name {
						continue
					}
					if d.Recv != nil {
						// A method only shares its name with a package-level
						// function by coincidence; it is used only when no
						// top-level declaration has the name.
						methods.add(ix, Def{d.Name, file, ReceiverTypeName(d.Recv)})
						continue
					}
					decls.add(ix, Def{Ident: d.Name, File: file})
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.TypeSpec:
							if s.Name.Name == name {
								decls.add(ix, Def{Ident: s.Name, File: file})
							}
						case *ast.ValueSpec:
							for _, id := range s.Names {
								if id.Name == name {
									decls.add(ix, Def{Ident: id, File: file})
								}
							}
						}
					}
				}
			}
		}
	}
	if len(decls.list) > 0 {
		return decls.list
	}
	return methods.list
}

// defSet collects definitions, one per group, skipping untracked idents.
type defSet struct {
	list []Def
	seen map[*Group]bool
}

func (s *defSet) add(ix *Index, d Def) {
	grp := ix.Group(d.Ident)
	if grp == nil || s.seen[grp] {
		return
	}
	if s.seen == nil {
		s.seen = make(map[*Group]bool)
	}
	s.seen[grp] = true
	s.list = append(s.list, d)
}

func first(defs []Def) *ast.Ident {
	if len(defs) == 0 {
		return nil
	}
	return defs[0].Ident
}

// FindFieldDef searches for a field or method definition within a type
// declaration named typeName. For struct types it looks for a field named
// fieldPath in the struct's field list; for interface types it looks for a
// method with that name in the interface's method list.
// The source parameter filters the search (same rules as FindDef).
//
// The type may be a named type (type T struct{...} or type T interface{...})
// or an anonymous struct used as the type or value of a variable declaration
// (var V struct{...}, var V *struct{...}, var V = struct{...}{} or
// var V = &struct{...}{}). An alias type A = T is not followed: name T.
//
// fieldPath may be a dotted path to reach fields in nested anonymous structs.
// For example, "TLS.CertFile" first finds the field TLS, then looks for
// CertFile in TLS's anonymous struct type. A path through a field of named
// type returns nil: name the field's type instead. Interface methods must
// be simple (non-dotted) names.
//
// When the last segment names an embedded field, the result is the ident
// of the embedded type name in the struct, which the index links to the
// type's group rather than to the field's (see EmbeddedFieldGroup).
//
// If the field or method is not found inline, it falls back to searching for
// a receiver-based method (FuncDecl with Recv) on the type.
//
// Returns nil if the type, field, or method is not found, or if the ident
// is not tracked by the index.
func (ix *Index) FindFieldDef(typeName, fieldPath, source string) *ast.Ident {
	return first(ix.FindFieldDefs(typeName, fieldPath, source))
}

// FindFieldDefs returns the definitions FindFieldDef picks from: the
// fields and interface methods at fieldPath in the types or variables
// named typeName or, when there are none, the methods named fieldPath on
// types named typeName. Each group appears once; more than one result
// means the item is ambiguous.
func (ix *Index) FindFieldDefs(typeName, fieldPath, source string) []Def {
	var fields, methods defSet
	for _, pkg := range ix.Pkgs {
		pkgMatch := source == "" || pkg.Path == source
		for _, file := range pkg.Files {
			if !pkgMatch && !fileMatchesSource(file.Path, source) {
				continue
			}
			for _, decl := range file.Syntax.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok {
					continue
				}
				for _, spec := range gd.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.Name != typeName {
							continue
						}
						if id := ix.findFieldByPath(s.Type, fieldPath); id != nil {
							fields.add(ix, Def{Ident: id, File: file})
						}
					case *ast.ValueSpec:
						i := slices.IndexFunc(s.Names, func(id *ast.Ident) bool { return id.Name == typeName })
						if i < 0 {
							continue
						}
						// Check explicit type: var V struct{...} or *struct{...}
						if id := ix.findFieldByPath(s.Type, fieldPath); id != nil {
							fields.add(ix, Def{Ident: id, File: file})
						}
						// Check composite literal: var V = struct{...}{...} or &struct{...}{...}
						if i >= len(s.Values) {
							continue
						}
						val := ast.Unparen(s.Values[i])
						if u, ok := val.(*ast.UnaryExpr); ok && u.Op == token.AND {
							val = ast.Unparen(u.X)
						}
						if cl, ok := val.(*ast.CompositeLit); ok {
							if id := ix.findFieldByPath(cl.Type, fieldPath); id != nil {
								fields.add(ix, Def{Ident: id, File: file})
							}
						}
					}
				}
			}
		}
	}

	// If not found as a struct field, search for a method on the type.
	if len(fields.list) > 0 {
		return fields.list
	}
	for _, pkg := range ix.Pkgs {
		pkgMatch := source == "" || pkg.Path == source
		for _, file := range pkg.Files {
			if !pkgMatch && !fileMatchesSource(file.Path, source) {
				continue
			}
			for _, decl := range file.Syntax.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Recv == nil {
					continue
				}
				recvType := ReceiverTypeName(fd.Recv)
				if recvType != typeName {
					continue
				}
				// fieldPath for methods is just the method name (no dots).
				if fd.Name.Name == fieldPath {
					methods.add(ix, Def{fd.Name, file, recvType})
				}
			}
		}
	}
	return methods.list
}

// ReceiverTypeName extracts the type name from a method receiver field list.
func ReceiverTypeName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	t := recv.List[0].Type
	for {
		if p, ok := t.(*ast.ParenExpr); ok {
			t = p.X
		} else if star, ok := t.(*ast.StarExpr); ok {
			t = star.X
		} else {
			break
		}
	}
	if ident, ok := t.(*ast.Ident); ok {
		return ident.Name
	}
	if idx, ok := t.(*ast.IndexExpr); ok {
		if ident, ok := idx.X.(*ast.Ident); ok {
			return ident.Name
		}
	}
	if idx, ok := t.(*ast.IndexListExpr); ok {
		if ident, ok := idx.X.(*ast.Ident); ok {
			return ident.Name
		}
	}
	return ""
}

// findFieldByPath resolves a possibly dotted field path (e.g. "TLS.CertFile")
// within a struct or interface type expression. For a simple name it returns
// the field's (or method's) defining ident; for a dotted path it walks through
// intermediate fields, following anonymous struct types at each step.
// Interface methods are matched only as leaf names (no dotted paths). An
// embedded field leaf returns the embedded type's ident, and a path
// through an embedded or other field of named type returns nil.
func (ix *Index) findFieldByPath(expr ast.Expr, fieldPath string) *ast.Ident {
	parts := strings.Split(fieldPath, ".")

	current := expr
	for i, part := range parts {
		current = ast.Unparen(current)
		if ptr, ok := current.(*ast.StarExpr); ok {
			st, ok := ast.Unparen(ptr.X).(*ast.StructType)
			if !ok {
				return nil
			}
			current = st
		}
		switch t := current.(type) {
		case *ast.StructType:
			if t.Fields == nil {
				return nil
			}
			found := false
			for _, field := range t.Fields.List {
				names := field.Names
				if len(names) == 0 {
					if id := embeddedFieldIdent(field.Type); id != nil {
						names = []*ast.Ident{id}
					}
				}
				for _, id := range names {
					if id.Name != part {
						continue
					}
					if i == len(parts)-1 {
						// Last segment: this is the target field.
						if ix.Group(id) != nil {
							return id
						}
						return nil
					}
					// Intermediate segment: descend into the field's type.
					current = field.Type
					found = true
					break
				}
				if found {
					break
				}
			}
			if !found {
				return nil
			}
		case *ast.InterfaceType:
			if t.Methods == nil {
				return nil
			}
			// Interface methods are only leaf names (no dotted paths).
			if i != len(parts)-1 {
				return nil
			}
			for _, method := range t.Methods.List {
				for _, id := range method.Names {
					if id.Name == part && ix.Group(id) != nil {
						return id
					}
				}
			}
			return nil
		default:
			return nil
		}
	}
	return nil // unreachable: strings.Split always returns ≥1 element
}

// embeddedFieldIdent returns the ident naming an embedded field (T, *T,
// pkg.T, T[X]), or nil. It is the ident the index links to the type.
func embeddedFieldIdent(expr ast.Expr) *ast.Ident {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	switch t := expr.(type) {
	case *ast.IndexExpr:
		expr = t.X
	case *ast.IndexListExpr:
		expr = t.X
	}
	switch t := expr.(type) {
	case *ast.Ident:
		return t
	case *ast.SelectorExpr:
		return t.Sel
	}
	return nil
}

// fileMatchesSource reports whether the file path ends with the given source
// fragment at a path boundary. It normalises path separators so that a
// forward-slash source like "sub/file.go" matches a Windows path like
// "C:\proj\sub\file.go", but "bar.go" does not match "foobar.go".
// The caller passes an absolute path or a relative one without ".."
// elements: "./sub/file.go" works, "../sub/file.go" never matches.
func fileMatchesSource(filePath, source string) bool {
	suffix := filepath.Clean(filepath.FromSlash(source))
	if filePath == suffix {
		return true
	}
	return strings.HasSuffix(filePath, string(filepath.Separator)+suffix)
}

// FindLocalDefs returns the defining idents of the parameters, results,
// receivers and local declarations named local in function fn, or in
// method fn of type recv when recv is not empty. Each build-tag copy of
// the function contributes its own ident. It returns an error when one
// function declares local more than once, in different scopes, or when
// several distinct functions match and declare local.
func (ix *Index) FindLocalDefs(recv, fn, local, source string) ([]*ast.Ident, error) {
	name := fn
	if recv != "" {
		name = recv + "." + fn
	}
	var defs []*ast.Ident
	var funcs []*ast.Ident // name idents of the distinct matching functions
	for _, pkg := range ix.Pkgs {
		pkgMatch := source == "" || pkg.Path == source
		for _, file := range pkg.Files {
			if !pkgMatch && !fileMatchesSource(file.Path, source) {
				continue
			}
			for _, decl := range file.Syntax.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Name.Name != fn || ReceiverTypeName(fd.Recv) != recv {
					continue
				}
				var found []*ast.Ident
				ast.Inspect(fd, func(n ast.Node) bool {
					id, ok := n.(*ast.Ident)
					if !ok || id.Name != local || id == fd.Name {
						return true
					}
					grp := ix.Group(id)
					if grp == nil || grp.FindIdent(id, IdentDef) == nil || grp.IsPackageScope() {
						return true
					}
					switch grp.Kind {
					case ObjectVar, ObjectConst, ObjectTypeName:
						found = append(found, id)
					}
					return true
				})
				if len(found) > 1 {
					return nil, fmt.Errorf("%s declares %q more than once, at %v and %v",
						name, local, ix.Fset.Position(found[0].Pos()), ix.Fset.Position(found[1].Pos()))
				}
				if len(found) == 0 {
					continue
				}
				// Build-tag copies of one function share its group.
				if !slices.ContainsFunc(funcs, func(f *ast.Ident) bool { return ix.Group(f) == ix.Group(fd.Name) }) {
					funcs = append(funcs, fd.Name)
				}
				if len(funcs) > 1 {
					return nil, fmt.Errorf("%q in %s is ambiguous: functions at %v and %v declare it",
						local, name, ix.Fset.Position(funcs[0].Pos()), ix.Fset.Position(funcs[1].Pos()))
				}
				defs = append(defs, found...)
			}
		}
	}
	return defs, nil
}
