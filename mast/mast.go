package mast

import (
	"go/ast"
	"go/token"
	"slices"
)

// Config controls how packages are loaded.
type Config struct {
	Dir string   // working directory
	Env []string // environment variables
}

// Index holds the result of loading and linking identifiers.
type Index struct {
	Fset *token.FileSet
	Pkgs []*Package
	// Foreign holds files whose package clause differs from their
	// directory's package (a "package main" generator behind
	// //go:build ignore), each as its own Package with path
	// "dir/import/path#file.go". They are not in Pkgs, so lookups by
	// directory or import path never find them, but their identifiers
	// are linked like any other.
	Foreign     []*Package
	Errors      []error
	FilesByPath map[string]*File // populated after loading

	groups      map[*ast.Ident]*Group
	uses        map[*ast.Ident]*Ident
	receivers   map[*ast.Ident]objectKey
	groupsByKey map[objectKey]*Group
	// universeUses holds idents some pass resolved to a builtin or
	// universe object; they must not be linked by name later.
	universeUses map[*ast.Ident]bool
	// unresolvedQualified holds pkg.Name selectors whose Name a pass could
	// not resolve, typically because the imported package was type-checked
	// for the host platform only.
	unresolvedQualified []qualifiedRef
	// embeddedFields maps an embedded field's type name ident to the
	// field's key.
	embeddedFields map[*ast.Ident]objectKey
	// passes holds the planned and checked passes by path during loading.
	passes map[string][]*typePass
	fields *fieldOwnerCache // shared by all passes during loading
	// methodSels holds, for the Sel ident of each selector that
	// selects a method, how the selector reaches it.
	methodSels      map[*ast.Ident]*MethodSel
	multiValueCalls map[*ast.CallExpr]bool
}

// MethodSel describes how a selector x.M reaches the method M.
type MethodSel struct {
	// Expr is true for a method expression T.M or (*T).M.
	Expr bool
	// Path names the embedded fields that x.M goes through to reach
	// a promoted method: o.M promoted from o's embedded T is ["T"].
	Path []string
	// PathGroups holds the embedded type name group for each step in Path.
	// An untracked step has a nil entry.
	PathGroups []*Group
	// PtrOperand reports whether x, followed through Path, has a
	// pointer type. For a method expression it reports whether the
	// type is a pointer type.
	PtrOperand bool
}

// MethodSel returns how the selector whose Sel is sel reaches its
// method, or nil when sel does not select a method or the selection
// differs between builds.
func (ix *Index) MethodSel(sel *ast.Ident) *MethodSel {
	return ix.methodSels[sel]
}

// Group returns all idents that must be renamed together with id,
// or nil if id is untracked (blank, builtin, universe).
func (ix *Index) Group(id *ast.Ident) *Group {
	return ix.groups[id]
}

// EmbeddedFieldGroups returns the field groups of the struct fields that
// embed the type typ, a type name group. These groups contain only Use
// idents (composite literal keys and selectors) because the embedded
// field definition ident is linked to the type name's group instead.
func (ix *Index) EmbeddedFieldGroups(typ *Group) []*Group {
	var groups []*Group
	for _, id := range typ.Idents {
		if g := ix.EmbeddedFieldGroup(id.Ident); g != nil && !slices.Contains(groups, g) {
			groups = append(groups, g)
		}
	}
	return groups
}

// EmbeddedFieldGroup returns the field group of the embedded field whose
// type name is id, or nil if id is not an embedded field or the field
// is never named.
func (ix *Index) EmbeddedFieldGroup(id *ast.Ident) *Group {
	key, ok := ix.embeddedFields[id]
	if !ok {
		return nil
	}
	return ix.groupsByKey[key]
}

// Package represents a parsed and type-checked Go package.
type Package struct {
	Name      string
	Path      string
	GoVersion string // go directive of the containing module ("1.27"), or "" if unknown
	Files     []*File
}

// File represents a single Go source file.
type File struct {
	Path     string
	Pkg      *Package // the package this file belongs to
	Syntax   *ast.File
	Src      []byte // original source bytes
	BuildTag string // the build constraint, if any
}

// Group represents a set of identifiers that refer to the same entity.
type Group struct {
	Name   string
	Kind   ObjectKind
	Pkg    string // package path where defined
	Idents []*Ident

	keys []objectKey // the Index.groupsByKey entries naming the group
}

// DefIdent returns the first Def ident in the group, or nil if none exists.
func (g *Group) DefIdent() *Ident {
	for _, id := range g.Idents {
		if id.Kind == IdentDef {
			return id
		}
	}
	return nil
}

// FindIdent returns the ident in the group that matches target by pointer
// identity and has the given kind, or nil if no match exists.
func (g *Group) FindIdent(target *ast.Ident, kind IdentKind) *Ident {
	for _, id := range g.Idents {
		if id.Ident == target && id.Kind == kind {
			return id
		}
	}
	return nil
}

// IsPackageScope reports whether the group represents a package-scope
// declaration: a function, method, type, variable or constant declared
// at file top level. Locals, parameters, results, type parameters,
// struct fields, interface methods and import names are not.
func (g *Group) IsPackageScope() bool {
	for _, id := range g.Idents {
		if id.Kind == IdentDef && id.File != nil && isTopLevelName(id.Ident, id.File.Syntax) {
			return true
		}
	}
	return false
}

// isTopLevelName reports whether ident is the name of a top-level
// FuncDecl, TypeSpec or ValueSpec in file.
func isTopLevelName(ident *ast.Ident, file *ast.File) bool {
	i, found := slices.BinarySearchFunc(file.Decls, ident.Pos(), func(d ast.Decl, pos token.Pos) int {
		if d.End() <= pos {
			return -1
		}
		if d.Pos() > pos {
			return 1
		}
		return 0
	})
	if !found {
		return false
	}
	switch d := file.Decls[i].(type) {
	case *ast.FuncDecl:
		return d.Name == ident
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			switch s := spec.(type) {
			case *ast.TypeSpec:
				if s.Name == ident {
					return true
				}
			case *ast.ValueSpec:
				if slices.Contains(s.Names, ident) {
					return true
				}
			}
		}
	}
	return false
}

// Ident is a single identifier occurrence within a group.
type Ident struct {
	Ident     *ast.Ident
	Qualifier *ast.Ident // package qualifier ident in pkg.Name expressions, or nil
	File      *File
	Kind      IdentKind
}

// IdentKind distinguishes definitions from uses.
type IdentKind int

const (
	IdentInvalid IdentKind = iota
	IdentDef
	IdentUse
)

func (k IdentKind) String() string {
	switch k {
	case IdentDef:
		return "def"
	case IdentUse:
		return "use"
	}
	return "invalid"
}

// ObjectKind classifies the entity an identifier refers to.
type ObjectKind int

const (
	ObjectUnknown ObjectKind = iota
	ObjectTypeName
	ObjectFunc
	ObjectMethod
	ObjectField
	ObjectVar
	ObjectConst
	ObjectPackageName
	ObjectLabel
)

func (k ObjectKind) String() string {
	switch k {
	case ObjectTypeName:
		return "type"
	case ObjectFunc:
		return "func"
	case ObjectMethod:
		return "method"
	case ObjectField:
		return "field"
	case ObjectVar:
		return "var"
	case ObjectConst:
		return "const"
	case ObjectPackageName:
		return "package"
	case ObjectLabel:
		return "label"
	}
	return "unknown"
}

// TravelsWithType reports whether this kind represents an entity that
// moves with its parent type (methods and fields). These are accessed
// through instances (e.g. svc.Start(), cfg.Host), not as bare package-
// qualified identifiers, so they must not be package-qualified during
// cross-package moves.
func (k ObjectKind) TravelsWithType() bool {
	return k == ObjectMethod || k == ObjectField
}

// HasStub reports whether this kind gets its own backward-compatibility
// stub when moved cross-package with stubs enabled. Methods are excluded
// because they follow the receiver type's alias automatically.
func (k ObjectKind) HasStub() bool {
	switch k {
	case ObjectTypeName, ObjectFunc, ObjectConst, ObjectVar:
		return true
	default:
		return false
	}
}

// Load parses and type-checks packages matching patterns, including
// all files regardless of build constraints. Returns an Index linking
// all identifiers.
//
// Load records parse errors in Index.Errors and suppresses type errors.
// Callers that need to validate types must do so separately. The returned
// error reports only a failure to load at all.
//
// Local patterns also find directories whose files all fail the host's
// build constraints. An empty Config.Dir means the working directory.
func Load(cfg *Config, patterns ...string) (*Index, error) {
	if cfg == nil {
		cfg = &Config{}
	}
	return load(cfg, patterns...)
}

// ReceiverGroup returns the defined type of a method declaration, following
// receiver aliases in the declaration's builds. It returns nil when the
// declaration has no known receiver or the receiver differs between builds.
func (ix *Index) ReceiverGroup(fd *ast.FuncDecl) *Group {
	if fd.Recv == nil {
		return nil
	}
	return ix.groupsByKey[ix.receivers[fd.Name]]
}

// IdentUse returns the indexed use of id, or nil for declarations and
// untracked identifiers.
func (ix *Index) IdentUse(id *ast.Ident) *Ident { return ix.uses[id] }

// MixedUniverseUse reports whether id refers to a tracked declaration in
// one build and a predeclared identifier in another. Renaming just the
// declaration would also change the predeclared reference.
func (ix *Index) MixedUniverseUse(id *ast.Ident) bool {
	return ix.universeUses[id] && ix.uses[id] != nil
}

// MultiValueCall reports whether a call returns multiple values in any
// checked build. When such a call is the only argument of another call,
// changing the outer argument list requires preserving tuple expansion.
func (ix *Index) MultiValueCall(call *ast.CallExpr) bool {
	return ix.multiValueCalls[call]
}
