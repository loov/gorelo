package mast

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
)

const externalTestSuffix = "#test"

// objectKey uniquely identifies a logical entity across type-check passes.
type objectKey struct {
	PkgPath string
	Name    string
	// Receiver names the type owning a method or field, or the path
	// from a package-level name to a member of an anonymous type.
	Receiver string
	// Scope holds a declaring position when name and receiver are not
	// unique: locals, labels, imports, init funcs and members of local
	// or unowned anonymous types.
	Scope string
}

// posScope formats pos for objectKey.Scope.
func posScope(pos token.Pos) string {
	return strconv.Itoa(int(pos))
}

// shouldSkip returns true if the object should not be tracked.
func shouldSkip(obj types.Object) bool {
	if obj == nil {
		return true
	}
	if obj.Name() == "_" {
		return true
	}
	if isBuiltinOrUniverse(obj) {
		return true
	}
	return false
}

// resolveInfo processes a single type-check pass's Info, building
// and populating groups in the index. astFiles are the files the pass
// checked; info holds nothing for the package's other files.
func resolveInfo(ix *Index, info *types.Info, astFiles []*ast.File, fileMap map[*ast.File]*File) {
	// Build O(1) filename lookup for fileForIdent.
	byName := filesByName(astFiles, fileMap)

	// Build a map from Sel ident to its package qualifier ident
	// for expressions like pkg.Name.
	qualifiers := buildQualifierMap(info, astFiles)
	fields := ix.fields

	for sel, qual := range qualifiers {
		if _, ok := info.Uses[sel]; ok {
			continue
		}
		file := fileForIdent(sel, ix.Fset, byName)
		if file == nil {
			continue
		}
		ix.unresolvedQualified = append(ix.unresolvedQualified, qualifiedRef{
			ident:     sel,
			qualifier: qual,
			pkgPath:   info.Uses[qual].(*types.PkgName).Imported().Path(),
			file:      file,
		})
	}

	// Process Defs (skip embedded fields — handled below).
	for ident, obj := range info.Defs {
		if shouldSkip(obj) {
			continue
		}
		if v, ok := obj.(*types.Var); ok && v.Embedded() {
			continue
		}
		file := fileForIdent(ident, ix.Fset, byName)
		if file == nil {
			continue
		}

		if fn, ok := obj.(*types.Func); ok {
			if recv := fn.Signature().Recv(); recv != nil {
				if named, ok := receiverBase(recv.Type()).(*types.Named); ok {
					k := objectKeyFor(named.Obj(), fields)
					if old, seen := ix.receivers[ident]; seen && old != k {
						k = objectKey{}
					}
					ix.receivers[ident] = k
				}
			}
		}

		key := objectKeyFor(obj, fields)
		grp := findOrCreateGroup(ix, key, obj)
		addIdent(ix, grp, ident, qualifiers[ident], file, IdentDef)
	}

	// Process Uses.
	for ident, obj := range info.Uses {
		if obj != nil && isBuiltinOrUniverse(obj) {
			ix.universeUses[ident] = true
		}
		if shouldSkip(obj) {
			continue
		}
		file := fileForIdent(ident, ix.Fset, byName)
		if file == nil {
			continue
		}

		key := objectKeyFor(obj, fields)
		grp := findOrCreateGroup(ix, key, obj)
		addIdent(ix, grp, ident, qualifiers[ident], file, IdentUse)
	}

	// go/types records every selector's Sel in Uses too; Selections
	// adds only how a method is reached.
	for sel, selection := range info.Selections {
		if selection.Kind() == types.FieldVal {
			// A function-valued field in another build prevents detaching this call.
			ix.methodSels[sel.Sel] = nil
			continue
		}
		next := methodSelFor(ix, selection)
		prev, seen := ix.methodSels[sel.Sel]
		if !seen {
			ix.methodSels[sel.Sel] = next
		} else if prev != nil && (prev.Expr != next.Expr || prev.PtrOperand != next.PtrOperand || !slices.Equal(prev.Path, next.Path) || !slices.Equal(prev.PathGroups, next.PathGroups)) {
			// One call site cannot be rewritten two different ways.
			ix.methodSels[sel.Sel] = nil
		}
	}

	// Process type-switch guards. go/types records the implicit
	// binding for `v := expr.(type)` in info.Implicits keyed by each
	// case clause, rather than in info.Defs for the guard ident
	// itself. Register the guard ident as a Def so rewrites that
	// iterate a group's Def idents see the binding.
	processTypeSwitchGuards(ix, info, astFiles, qualifiers, byName, fields)

	// Process embedded fields: link the embedded field ident to the
	// type name's group as well.
	for ident, obj := range info.Defs {
		v, ok := obj.(*types.Var)
		if !ok || !v.Embedded() {
			continue
		}
		file := fileForIdent(ident, ix.Fset, byName)
		if file == nil {
			continue
		}

		typeName := embeddedTypeName(v.Type())
		if typeName == nil || shouldSkip(typeName) {
			continue
		}

		key := objectKeyFor(typeName, fields)
		grp := findOrCreateGroup(ix, key, typeName)
		addIdent(ix, grp, ident, qualifiers[ident], file, IdentUse)
		ix.embeddedFields[ident] = objectKeyFor(v, fields)
	}
}

// processTypeSwitchGuards registers the guard ident of every
// *ast.TypeSwitchStmt as a Def linked to the case-clause implicit
// object (all case implicits share a position — the guard ident's
// pos — so they collapse into one group via objectKeyFor's position-
// based Scope key).
func processTypeSwitchGuards(ix *Index, info *types.Info, astFiles []*ast.File, qualifiers map[*ast.Ident]*ast.Ident, byName map[string]*File, fields *fieldOwnerCache) {
	for _, astFile := range astFiles {
		ast.Inspect(astFile, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSwitchStmt)
			if !ok {
				return true
			}
			guardIdent := typeSwitchGuardIdent(ts)
			if guardIdent == nil {
				return true
			}
			var obj types.Object
			if ts.Body != nil {
				for _, stmt := range ts.Body.List {
					cc, ok := stmt.(*ast.CaseClause)
					if !ok {
						continue
					}
					if o := info.Implicits[cc]; o != nil {
						obj = o
						break
					}
				}
			}
			if obj == nil || shouldSkip(obj) {
				return true
			}
			file := fileForIdent(guardIdent, ix.Fset, byName)
			if file == nil {
				return true
			}
			key := objectKeyFor(obj, fields)
			grp := findOrCreateGroup(ix, key, obj)
			addIdent(ix, grp, guardIdent, qualifiers[guardIdent], file, IdentDef)
			return true
		})
	}
}

// typeSwitchGuardIdent returns the ident on the LHS of a
// TypeSwitchStmt's assign, or nil when the switch has no bound
// name (e.g. `switch v.(type) { ... }`).
func typeSwitchGuardIdent(ts *ast.TypeSwitchStmt) *ast.Ident {
	assign, ok := ts.Assign.(*ast.AssignStmt)
	if !ok || len(assign.Lhs) == 0 {
		return nil
	}
	id, ok := assign.Lhs[0].(*ast.Ident)
	if !ok {
		return nil
	}
	return id
}

// buildQualifierMap walks the AST to find selector expressions where
// X is a package name (e.g. pkg.Type). It returns a map from the Sel
// ident to the package qualifier ident.
func buildQualifierMap(info *types.Info, astFiles []*ast.File) map[*ast.Ident]*ast.Ident {
	qualifiers := map[*ast.Ident]*ast.Ident{}
	for _, astFile := range astFiles {
		ast.Inspect(astFile, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			xIdent, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			// Check if X resolves to a package name.
			if obj, exists := info.Uses[xIdent]; exists {
				if _, isPkg := obj.(*types.PkgName); isPkg {
					qualifiers[sel.Sel] = xIdent
				}
			}
			return true
		})
	}
	return qualifiers
}

// objectKeyFor computes the unique key for a types.Object.
func objectKeyFor(obj types.Object, fields *fieldOwnerCache) objectKey {
	key := objectKey{
		Name: obj.Name(),
	}

	if pkg := obj.Pkg(); pkg != nil {
		key.PkgPath = pkg.Path()
	}

	switch o := obj.(type) {
	case *types.TypeName:
		// Generic type parameters and locally-declared named types share
		// the same name with package-level types across the program
		// (e.g. `T` in `func F[T any]()` vs `type T int`). Distinguish
		// them by declaring position when they are not at package scope.
		if isLocalScope(o) {
			key.Scope = posScope(o.Pos())
		}
	case *types.Func:
		if sig, ok := o.Type().(*types.Signature); ok {
			if recv := sig.Recv(); recv != nil {
				key.Receiver = baseTypeName(recv.Type())
				key.Scope = receiverScope(recv.Type(), o)
				if key.Scope != "" {
					// A method of a package-level var's anonymous
					// interface is keyed by the var, like its fields.
					if owner := fields.lookup(o); owner != "" {
						key.Receiver, key.Scope = owner, ""
					}
				}
			}
		}
		// Go allows multiple init() functions per package/file.
		// Distinguish them by position.
		if o.Name() == "init" && key.Receiver == "" {
			key.Scope = posScope(o.Pos())
		}
	case *types.Var:
		if o.IsField() {
			key.Receiver = fields.lookup(o)
			if key.Receiver == "" {
				// Anonymous struct field or generic instantiation field:
				// use declaring position to avoid collisions.
				key.Scope = posScope(o.Pos())
			}
		} else if isLocalScope(o) {
			key.Scope = posScope(o.Pos())
		}
	case *types.Const:
		if isLocalScope(o) {
			key.Scope = posScope(o.Pos())
		}
	case *types.Label:
		key.Scope = posScope(o.Pos())
	case *types.PkgName:
		// Import aliases are file-scoped. Two files with the same alias
		// for different packages must not merge.
		key.Scope = posScope(o.Pos())
	}

	return key
}

// isBuiltinOrUniverse returns true if obj is a builtin or universe-scope object.
func isBuiltinOrUniverse(obj types.Object) bool {
	if obj.Pkg() == nil {
		return true
	}
	_, isBuiltin := obj.(*types.Builtin)
	return isBuiltin
}

// fileForIdent finds the File that contains ident using the FileSet for O(1) lookup.
func fileForIdent(ident *ast.Ident, fset *token.FileSet, byName map[string]*File) *File {
	if f := fset.File(ident.Pos()); f != nil {
		return byName[f.Name()]
	}
	return nil
}

// filesByName builds a lookup map from filename to *File for astFiles.
func filesByName(astFiles []*ast.File, fileMap map[*ast.File]*File) map[string]*File {
	m := make(map[string]*File, len(astFiles))
	for _, af := range astFiles {
		if f := fileMap[af]; f != nil {
			m[f.Path] = f
		}
	}
	return m
}

func findOrCreateGroup(ix *Index, key objectKey, obj types.Object) *Group {
	if grp, ok := ix.groupsByKey[key]; ok {
		return grp
	}

	grp := &Group{
		Name: key.Name,
		Kind: objectKindFor(obj),
		Pkg:  strings.TrimSuffix(key.PkgPath, externalTestSuffix),
		keys: []objectKey{key},
	}
	ix.groupsByKey[key] = grp
	return grp
}

func addIdent(ix *Index, grp *Group, ident *ast.Ident, qualifier *ast.Ident, file *File, kind IdentKind) {
	// Deduplicate by pointer identity (same ident may appear in multiple passes).
	if existing, ok := ix.groups[ident]; ok {
		if existing != grp {
			mergeGroups(ix, existing, grp)
		}
		return
	}

	id := &Ident{
		Ident:     ident,
		Qualifier: qualifier,
		File:      file,
		Kind:      kind,
	}
	grp.Idents = append(grp.Idents, id)
	ix.groups[ident] = grp
	if kind == IdentUse {
		ix.uses[ident] = id
	}
}

// mergeGroups merges src into dst, updating all ident and key mappings.
func mergeGroups(ix *Index, dst, src *Group) {
	if dst == src {
		return
	}
	for _, id := range src.Idents {
		ix.groups[id.Ident] = dst
	}
	dst.Idents = append(dst.Idents, src.Idents...)
	src.Idents = nil

	for _, k := range src.keys {
		ix.groupsByKey[k] = dst
	}
	dst.keys = append(dst.keys, src.keys...)
	src.keys = nil
}

// objectKindFor classifies a types.Object.
func objectKindFor(obj types.Object) ObjectKind {
	switch o := obj.(type) {
	case *types.TypeName:
		return ObjectTypeName
	case *types.Func:
		if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil {
			return ObjectMethod
		}
		return ObjectFunc
	case *types.Var:
		if o.IsField() {
			return ObjectField
		}
		return ObjectVar
	case *types.Const:
		return ObjectConst
	case *types.PkgName:
		return ObjectPackageName
	case *types.Label:
		return ObjectLabel
	default:
		return ObjectUnknown
	}
}

// embeddedTypeName returns the *types.TypeName for an embedded field's type.
func embeddedTypeName(t types.Type) *types.TypeName {
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	switch t := t.(type) {
	case *types.Named:
		return t.Obj()
	case *types.Alias:
		return t.Obj()
	}
	return nil
}

// isLocalScope returns true if the object is declared in a local scope
// (not at package level). Local variables, constants, etc. need position-based
// keys to avoid merging same-named locals from different functions.
func isLocalScope(obj types.Object) bool {
	parent := obj.Parent()
	if parent == nil {
		return false
	}
	pkg := obj.Pkg()
	if pkg == nil {
		return false
	}
	return parent != pkg.Scope()
}

// fieldOwnerCache caches the mapping from struct fields (and methods of
// package-level anonymous interface vars) to their owner name, per package
// scope. This avoids repeatedly calling Scope.Names() (which allocates and
// sorts) for every field lookup.
type fieldOwnerCache struct {
	byScope   map[*types.Scope]map[fieldKey]string
	derived   map[token.Pos]bool
	variables map[token.Pos]*ast.ValueSpec
}

type fieldKey struct {
	pos  token.Pos
	name string
}

func newFieldOwnerCache(ix *Index) *fieldOwnerCache {
	// Both "type Y Config" and "type Z = Config" share Config's fields
	// in go/types. Only the original declaration owns those fields.
	c := &fieldOwnerCache{byScope: map[*types.Scope]map[fieldKey]string{}, derived: map[token.Pos]bool{}, variables: map[token.Pos]*ast.ValueSpec{}}
	for _, pkg := range slices.Concat(ix.Pkgs, ix.Foreign) {
		for _, file := range pkg.Files {
			for _, decl := range file.Syntax.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok {
					continue
				}
				if gd.Tok == token.VAR {
					for _, spec := range gd.Specs {
						v := spec.(*ast.ValueSpec)
						for _, name := range v.Names {
							c.variables[name.Pos()] = v
						}
					}
				}
				if gd.Tok != token.TYPE {
					continue
				}
				for _, spec := range gd.Specs {
					ts := spec.(*ast.TypeSpec)
					switch ast.Unparen(ts.Type).(type) {
					case *ast.Ident, *ast.SelectorExpr, *ast.IndexExpr, *ast.IndexListExpr:
						c.derived[ts.Name.Pos()] = true
					}
				}
			}
		}
	}
	return c
}

func (c *fieldOwnerCache) lookup(field types.Object) string {
	pkg := field.Pkg()
	if pkg == nil {
		return ""
	}
	scope := pkg.Scope()

	m, ok := c.byScope[scope]
	if !ok {
		m = map[fieldKey]string{}
		// walk records the fields and methods of the anonymous types
		// in t under owner, a path from a package-level name that is
		// the same in mast's parse and in the importer's copy of the
		// package, whose positions differ. Named types own their
		// members, so the walk stops at them.
		// Inferred variables can reuse another declaration's anonymous
		// type. Only record fields physically declared by this variable.
		var spec *ast.ValueSpec
		record := func(member types.Object, owner string) {
			pos := member.Pos()
			if spec == nil || spec.Pos() <= pos && pos < spec.End() {
				m[fieldKey{pos: pos, name: member.Name()}] = owner
			}
		}
		var walk func(owner string, t types.Type)
		walk = func(owner string, t types.Type) {
			// Descending through aliases both steals the declaring owner
			// and expands shared subtrees once per path.
			switch t := t.(type) {
			case *types.Struct:
				for i := range t.NumFields() {
					f := t.Field(i)
					record(f, owner)
					part := f.Name()
					if part == "_" {
						part += "#" + strconv.Itoa(i)
					}
					walk(owner+"."+part, f.Type())
				}
			case *types.Interface:
				for fn := range t.ExplicitMethods() {
					record(fn, owner)
					walk(owner+"."+fn.Name(), fn.Type())
				}
			case *types.Pointer:
				walk(owner+"*", t.Elem())
			case *types.Slice:
				walk(owner+"[]", t.Elem())
			case *types.Array:
				walk(owner+"[]", t.Elem())
			case *types.Map:
				walk(owner+"[key]", t.Key())
				walk(owner+"[]", t.Elem())
			case *types.Chan:
				walk(owner+"<-", t.Elem())
			case *types.Signature:
				for i := range t.Params().Len() {
					walk(owner+"("+strconv.Itoa(i)+")", t.Params().At(i).Type())
				}
				for i := range t.Results().Len() {
					walk(owner+"->"+strconv.Itoa(i), t.Results().At(i).Type())
				}
			}
		}
		// Vars, funcs and types share one namespace, so the name alone
		// cannot collide.
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			spec = c.variables[obj.Pos()]
			switch obj := obj.(type) {
			case *types.TypeName:
				if !c.derived[obj.Pos()] {
					walk(name, obj.Type().Underlying())
				}
				if named, ok := obj.Type().(*types.Named); ok {
					for fn := range named.Methods() {
						walk(name+"."+fn.Name(), fn.Type())
					}
				}
			case *types.Var, *types.Func:
				walk(name, obj.Type())
			}
		}
		c.byScope[scope] = m
	}

	return m[fieldKey{pos: field.Pos(), name: field.Name()}]
}

// resolveUntracked links idents that were not resolved during type-checking
// to matching package-level groups. This handles cross-partition references
// caused by build-tag partitioning: when a name is defined in one build
// variant and used in another, the type checker in the using variant can't
// resolve it.
//
// We use ast.File.Unresolved, which the parser populates with identifiers
// it couldn't resolve within the file (cross-file references, built-ins).
// After type-checking, many are resolved and tracked in groups; the ones
// that remain untracked are cross-partition references we link here.
func resolveUntracked(ix *Index) {
	// The same display path can belong to a real package and external tests.
	byPkg := map[*Package]map[string]*Group{}
	for key, grp := range ix.groupsByKey {
		if key.Receiver != "" || key.Scope != "" {
			continue
		}
		def := grp.DefIdent()
		if def == nil {
			continue
		}
		pkg := def.File.Pkg
		if byPkg[pkg] == nil {
			byPkg[pkg] = map[string]*Group{}
		}
		byPkg[pkg][key.Name] = grp
	}
	for _, pkg := range ix.Pkgs {
		pkgGroups := byPkg[pkg]
		if len(pkgGroups) == 0 {
			continue
		}

		for _, file := range pkg.Files {
			for _, ident := range file.Syntax.Unresolved {
				if _, tracked := ix.groups[ident]; tracked || ix.universeUses[ident] {
					continue
				}
				grp, ok := pkgGroups[ident.Name]
				if !ok {
					continue
				}
				addIdent(ix, grp, ident, nil, file, IdentUse)
			}
		}
	}

	// A pass may lack pkg.Name if it lives in an excluded file.
	// Fall back to the package-level group from all files.
	for _, ref := range ix.unresolvedQualified {
		if _, tracked := ix.groups[ref.ident]; tracked {
			continue
		}
		grp, ok := ix.groupsByKey[objectKey{PkgPath: ref.pkgPath, Name: ref.ident.Name}]
		if !ok {
			continue
		}
		addIdent(ix, grp, ref.ident, ref.qualifier, ref.file, IdentUse)
	}
	ix.unresolvedQualified = nil
}

// qualifiedRef is a pkg.Name selector left unresolved by type-checking.
type qualifiedRef struct {
	ident     *ast.Ident
	qualifier *ast.Ident
	pkgPath   string
	file      *File
}

// baseTypeName returns a string representation of the base type for a receiver.
// An alias receiver names its target type, so that a method declared on
// an alias and its variant declared on the type are one group.
func baseTypeName(t types.Type) string {
	t = receiverBase(t)
	if named, ok := t.(*types.Named); ok {
		return named.Obj().Name()
	}
	return t.String()
}

// receiverScope distinguishes methods whose receiver name alone is not
// unique: methods of a function-local named type get the type's position,
// and methods of an anonymous interface get their own position, since two
// literals such as interface{ M() } print identically.
func receiverScope(recv types.Type, method *types.Func) string {
	if named, ok := receiverBase(recv).(*types.Named); ok {
		if isLocalScope(named.Obj()) {
			return posScope(named.Obj().Pos())
		}
		return ""
	}
	return posScope(method.Pos())
}

// methodSelFor describes a method value or method expression selection.
func methodSelFor(ix *Index, selection *types.Selection) *MethodSel {
	ms := &MethodSel{Expr: selection.Kind() == types.MethodExpr}
	t := selection.Recv()
	idx := selection.Index()
	for _, i := range idx[:len(idx)-1] {
		if p, ok := types.Unalias(t).(*types.Pointer); ok {
			t = p.Elem()
		}
		st, ok := t.Underlying().(*types.Struct)
		if !ok {
			break
		}
		f := st.Field(i)
		ms.Path = append(ms.Path, f.Name())
		var group *Group
		if typ := embeddedTypeName(f.Type()); typ != nil && !shouldSkip(typ) {
			group = ix.groupsByKey[objectKeyFor(typ, ix.fields)]
		}
		ms.PathGroups = append(ms.PathGroups, group)
		t = f.Type()
	}
	_, ms.PtrOperand = types.Unalias(t).(*types.Pointer)
	return ms
}

// An alias may denote either the pointer or its element.
func receiverBase(t types.Type) types.Type {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		return types.Unalias(p.Elem())
	}
	return t
}
