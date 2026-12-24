package relo

import (
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	ed "github.com/loov/gorelo/edit"
	"github.com/loov/gorelo/mast"
)

// computeRenames emits Replace primitives for every ident of renamed
// groups, found through the mast groups. It only touches the ident
// region [identStart, identEnd); qualifier changes and structural edits
// (detach, consumer) are handled by their own passes on non-overlapping
// byte regions.
func computeRenames(cc *compileCtx) {
	ix, resolved := cc.ix, cc.resolved
	movedSpans, plan, edits := cc.movedSpans, cc.plan, cc.edits
	renamedGroups := make(map[*mast.Group]*mast.Group)
	for grp, name := range cc.targetNames {
		if name != grp.Name {
			renamedGroups[grp] = grp
		}
	}

	warnRuntimeVisibleRenames(cc)
	if len(renamedGroups) == 0 {
		return
	}

	// Warn about type renames that may affect embedded field names,
	// and propagate the rename to the embedded field groups so that
	// composite literal keys and selectors are also updated.
	warned := make(map[*mast.Group]bool)
	for _, rr := range resolved {
		if rr.Group.Kind != mast.ObjectTypeName || rr.TargetName == rr.Group.Name || warned[rr.Group] {
			continue
		}
		warned[rr.Group] = true
		if typeHasEmbeddedUses(rr.Group) {
			plan.Warnings.addAtf(rr, ix,
				"renaming type %q to %q will also change embedded field names, which may affect serialization and reflection",
				rr.Group.Name, rr.TargetName)
			for _, fgrp := range ix.EmbeddedFieldGroups(rr.Group) {
				renamedGroups[fgrp] = rr.Group
			}
		}
	}

	for grp, owner := range renamedGroups {
		newName := cc.targetNames[owner]
		for _, id := range grp.Idents {
			if id.File == nil {
				continue
			}
			if cc.opts.stubsEnabled() {
				if stub := cc.relocationFor(owner, id.File); stub != nil && cc.hasStub(stub) && !cc.classifyRefFrom(stub.TargetDir, id.File).LocalRef {
					continue
				}
			}

			off := ix.Fset.Position(id.Ident.Pos()).Offset
			endOff := off + len(id.Ident.Name)

			if movedSpans.Contains(id.File.Path, off, endOff) {
				continue
			}

			edits.Replace(ed.Span{Path: id.File.Path, Start: off, End: endOff}, newName, "rename-use")
		}
	}
}

// wellKnownMethods are method names that standard interfaces look for,
// often through a dynamic check (fmt's Stringer, error wrapping,
// io.Closer assertions, encoding/json's Marshaler). Renaming such a
// method compiles fine and still changes behavior.
var wellKnownMethods = map[string]string{
	"String": "fmt.Stringer", "GoString": "fmt.GoStringer", "Format": "fmt.Formatter",
	"Error": "error", "Unwrap": "errors.Unwrap", "Is": "errors.Is", "As": "errors.As",
	"Read": "io.Reader", "Write": "io.Writer", "Close": "io.Closer", "Seek": "io.Seeker",
	"ReadFrom": "io.ReaderFrom", "WriteTo": "io.WriterTo", "ReadAt": "io.ReaderAt", "WriteAt": "io.WriterAt",
	"MarshalJSON": "json.Marshaler", "UnmarshalJSON": "json.Unmarshaler",
	"MarshalText": "encoding.TextMarshaler", "UnmarshalText": "encoding.TextUnmarshaler",
	"MarshalBinary": "encoding.BinaryMarshaler", "UnmarshalBinary": "encoding.BinaryUnmarshaler",
	"MarshalXML": "xml.Marshaler", "UnmarshalXML": "xml.Unmarshaler",
	"ServeHTTP": "http.Handler", "Scan": "sql.Scanner", "Value": "driver.Valuer",
	"Len": "sort.Interface", "Less": "sort.Interface", "Swap": "sort.Interface",
	"Lock": "sync.Locker", "Unlock": "sync.Locker",
}

// warnRuntimeVisibleRenames warns about renames, detaches and attaches
// that compile but can change behavior through reflection or dynamic
// interface checks: a method that gains or loses the name of a standard
// interface method, and a field whose visibility or implicit JSON
// name changes. Build variants share a group and warn once.
func warnRuntimeVisibleRenames(cc *compileCtx) {
	seen := make(map[*mast.Group]bool)
	for _, rr := range cc.resolved {
		if rr.File == nil || rr.DefIdent == nil || seen[rr.Group] {
			continue
		}
		oldName, newName := rr.Group.Name, rr.TargetName
		wasMethod := rr.Group.Kind == mast.ObjectMethod
		isMethod := rr.targetKind() == mast.ObjectMethod
		if oldName == newName && wasMethod == isMethod {
			continue
		}
		seen[rr.Group] = true
		switch {
		case wasMethod || isMethod:
			lost, gained := "", ""
			if wasMethod {
				lost = wellKnownMethods[oldName]
			}
			if isMethod {
				gained = wellKnownMethods[newName]
			}
			if lost == gained {
				continue
			}
			what := fmt.Sprintf("renaming method %q to %q", oldName, newName)
			switch {
			case !isMethod:
				what = fmt.Sprintf("detaching method %q", oldName)
			case !wasMethod:
				what = fmt.Sprintf("attaching %q as method %q", oldName, newName)
			}
			if lost != "" {
				cc.plan.Warnings.addAtf(rr, cc.ix,
					"%s: the type may stop satisfying %s, which is often checked at run time", what, lost)
			}
			if gained != "" {
				cc.plan.Warnings.addAtf(rr, cc.ix,
					"%s: the type may start satisfying %s, which is often checked at run time", what, gained)
			}
		case rr.Group.Kind == mast.ObjectField:
			if token.IsExported(oldName) != token.IsExported(newName) {
				visibility := "unexported"
				if token.IsExported(newName) {
					visibility = "exported"
				}
				cc.plan.Warnings.addAtf(rr, cc.ix,
					"renaming field %q to %q makes it %s and may change reflection-based encodings such as encoding/json", oldName, newName, visibility)
				continue
			}
			if !token.IsExported(oldName) {
				continue
			}
			if f := enclosingField(rr.File.Syntax, rr.DefIdent.Ident); f != nil && !hasExplicitJSONName(f) {
				cc.plan.Warnings.addAtf(rr, cc.ix,
					"renaming field %q to %q changes its name in reflection-based encodings such as encoding/json; add a tag to keep the old name",
					oldName, newName)
			}
		}
	}
}

// hasExplicitJSONName reports whether f sets a JSON name or excludes the field.
func hasExplicitJSONName(f *ast.Field) bool {
	if f.Tag == nil {
		return false
	}
	tag, err := strconv.Unquote(f.Tag.Value)
	if err != nil {
		return false
	}
	name, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
	return name != ""
}

// enclosingField returns the struct field that declares name, or nil.
func enclosingField(file *ast.File, name *ast.Ident) *ast.Field {
	var found *ast.Field
	ast.Inspect(file, func(n ast.Node) bool {
		if found != nil || n == nil || name.Pos() < n.Pos() || name.Pos() >= n.End() {
			return false
		}
		if f, ok := n.(*ast.Field); ok && slices.Contains(f.Names, name) {
			found = f
		}
		return true
	})
	return found
}

// spanRewriter holds precomputed state for rewriting qualifiers and
// ident references within a moved span.
type spanRewriter struct {
	ix          *mast.Index
	rr          *resolvedRelo
	s           *span
	targetNames map[*mast.Group]string
	imports     *importSet

	targetPath       string
	targetImportPath string
	srcImportPath    string
	isCrossPkg       bool
	actions          map[*mast.Group]*groupAction

	// importByLocal maps source-file import local names to import paths.
	importByLocal map[string]string

	// srcNames maps import paths to the qualifier the source file uses.
	srcNames map[string]string

	// specByPath maps import path to import spec for the source file.
	specByPath map[string]*ast.ImportSpec

	// site holds the names the moved span declares or references; an
	// import the span uses must not be known by one of them.
	site map[string]bool

	// local maps import paths to the name registered for the span.
	// An import is registered once.
	local map[string]string
}

// groupAction describes how a moved group's references should be
// rewritten in the destination.
type groupAction struct {
	attached   bool // attachment owns the old package qualifier
	targetName string
	ref        qualifyEdit
}

// qualifiedName returns the fully-qualified text for this action,
// using sw.destLocal to resolve any import alias at the destination.
func (a *groupAction) qualifiedName(sw *spanRewriter) string {
	if a.ref.LocalRef {
		return a.targetName
	}
	return sw.destLocal(a.ref.ImportPath) + "." + a.targetName
}

// newSpanRewriter builds the action table and registers cross-target
// destination imports. The returned spanRewriter is ready for the
// single-pass rewrite walk in rewriteSpanQualifiers.
func newSpanRewriter(cc *compileCtx, rr *resolvedRelo, s *span) *spanRewriter {
	ix, resolved, targetNames, imports := cc.ix, cc.resolved, cc.targetNames, cc.imports
	targetPath := rr.TargetFile
	targetDir := filepath.Dir(targetPath)

	sw := &spanRewriter{
		ix:               ix,
		rr:               rr,
		s:                s,
		targetNames:      targetNames,
		imports:          imports,
		targetPath:       targetPath,
		targetImportPath: cc.cachedImportPath(targetDir),
		isCrossPkg:       rr.isCrossPackageMove(),
		actions:          make(map[*mast.Group]*groupAction),
		importByLocal:    make(map[string]string),
		specByPath:       make(map[string]*ast.ImportSpec),
		site:             make(map[string]bool),
		local:            make(map[string]string),
	}
	// An external test file keeps a distinct package at the destination.
	// It can import the directory's own package without a self-import.
	otherPackage := cc.otherPackage(cc.targetPkgName(rr), targetDir)
	if otherPackage {
		sw.targetImportPath = ""
	}
	tf := ix.Fset.File(rr.File.Syntax.Pos())
	reserveNamesInRange(sw.site, ix, rr.File.Syntax, tf.Pos(s.Start), tf.Pos(s.End))

	// Build per-group action lookup.
	for grp, name := range targetNames {
		def := grp.DefIdent()
		if def == nil || def.File == nil {
			continue
		}
		kind := grp.Kind
		dir := filepath.Dir(def.File.Path)
		if r := cc.relocationFor(grp, rr.File); r != nil {
			kind, dir = r.targetKind(), r.TargetDir
		}
		ref := qualifyEdit{LocalRef: true}
		if !kind.TravelsWithType() {
			ref = cc.classifyRef(dir, targetDir)
			if ref.LocalRef && otherPackage && grp.Pkg != rr.Group.Pkg {
				ref = cc.qualifiedRef(dir)
			}
			if !ref.LocalRef && ref.ImportPath == "" {
				continue
			}
		}
		sw.actions[grp] = &groupAction{targetName: name, ref: ref, attached: grp.Kind == mast.ObjectFunc && kind == mast.ObjectMethod}
	}

	// Propagate type renames to embedded field groups.
	for _, r := range resolved {
		if r.Group.Kind != mast.ObjectTypeName || r.TargetName == r.Group.Name {
			continue
		}
		for _, fgrp := range ix.EmbeddedFieldGroups(r.Group) {
			if _, ok := sw.actions[fgrp]; ok {
				continue
			}
			sw.actions[fgrp] = &groupAction{targetName: r.TargetName, ref: qualifyEdit{LocalRef: true}}
		}
	}

	if sw.isCrossPkg {
		sw.srcImportPath = cc.cachedImportPath(rr.SourceDir)
	}

	// Pre-register cross-target imports in path-sorted order so
	// collision resolution is deterministic.
	{
		seen := make(map[string]bool)
		var sortedImpPaths []string
		for _, act := range sw.actions {
			if !act.ref.LocalRef && act.ref.ImportPath != "" && !seen[act.ref.ImportPath] {
				seen[act.ref.ImportPath] = true
				sortedImpPaths = append(sortedImpPaths, act.ref.ImportPath)
			}
		}
		sort.Strings(sortedImpPaths)
		for _, impPath := range sortedImpPaths {
			sw.registerImport(impPath)
		}
	}

	// Build source-file import maps. An unaliased import is known by
	// its package's real name, which need not match the path.
	sw.srcNames = importNames(ix, rr.File.Syntax)
	for _, imp := range rr.File.Syntax.Imports {
		impPath := importPath(imp)
		sw.importByLocal[sw.srcLocalName(imp, impPath)] = impPath
		sw.specByPath[impPath] = imp
	}

	return sw
}

func (sw *spanRewriter) registerImport(impPath string) {
	if _, ok := sw.local[impPath]; ok || impPath == "" {
		return
	}
	sw.local[impPath] = addImportEntryAt(sw.imports, sw.ix, sw.targetPath, importEntry{Path: impPath}, sw.site)
}

// registerExternalImport registers an import discovered in the span
// at the destination file, preserving any alias from the source file.
func (sw *spanRewriter) registerExternalImport(impPath string) {
	spec := sw.specByPath[impPath]
	if spec == nil {
		return
	}
	localName := sw.srcLocalName(spec, impPath)
	if localName == "." || localName == "_" {
		return
	}
	// Reuse an import the destination already has, under its name;
	// destLocal then rewrites the qualifier.
	entry := importEntry{Path: impPath}
	if localName != guessImportLocalName(impPath) && !sw.destImports(impPath) {
		entry.Alias = localName
	}
	sw.local[impPath] = addImportEntryAt(sw.imports, sw.ix, sw.targetPath, entry, sw.site)
}

// destImports reports whether the destination file already imports
// impPath under a usable name.
func (sw *spanRewriter) destImports(impPath string) bool {
	ic := sw.imports.ensureFile(sw.targetPath)
	loadExistingImports(ic, sw.ix, sw.targetPath)
	_, ok := ic.localNameOf(impPath, sw.site)
	return ok
}

// srcLocalName returns the name the source file knows an import by.
func (sw *spanRewriter) srcLocalName(spec *ast.ImportSpec, impPath string) string {
	if spec.Name != nil {
		return spec.Name.Name
	}
	if name, ok := sw.srcNames[impPath]; ok {
		return name
	}
	return packageNameForImport(sw.ix, impPath)
}

// destLocal returns the local name the destination uses for impPath.
func (sw *spanRewriter) destLocal(impPath string) string {
	if name, ok := sw.local[impPath]; ok {
		return name
	}
	if ic := sw.imports.byFile[sw.targetPath]; ic != nil {
		for _, e := range ic.Add {
			if e.Path == impPath && e.Alias != "" {
				return e.Alias
			}
		}
		for _, e := range ic.Existing {
			if e.Path == impPath && e.Alias != "" {
				return e.Alias
			}
		}
	}
	for _, pkg := range sw.ix.Pkgs {
		if pkg.Path == impPath {
			return pkg.Name
		}
	}
	return guessImportLocalName(impPath)
}

// rewriteSpanQualifiers walks the moved span in a single pass and
// emits edit primitives that transform package qualifiers and ident
// references to their destination representation. It also registers
// destination imports on the importSet.
//
// SelectorExpr nodes are handled first (parent before children in
// ast.Inspect). When sel.Sel has a group action and sel.X is its
// mast qualifier, the SelectorExpr handler emits the full rewrite
// and returns false to skip children. Otherwise, import-qualifier
// rewrites are handled here and children are visited normally.
func rewriteSpanQualifiers(cc *compileCtx, rr *resolvedRelo, s *span, origin string) {
	if rr.File == nil || s == nil {
		return
	}

	sw := newSpanRewriter(cc, rr, s)
	ix, plan := cc.ix, cc.edits
	srcPath := rr.File.Path
	fset := ix.Fset

	ast.Inspect(rr.File.Syntax, func(n ast.Node) bool {
		// SelectorExpr handler: handles qualified references (pkg.Name).
		if sel, ok := n.(*ast.SelectorExpr); ok {
			qid, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			qOff := fset.Position(qid.Pos()).Offset
			selOff := fset.Position(sel.Sel.Pos()).Offset
			selEnd := selOff + len(sel.Sel.Name)
			if qOff < s.Start || selEnd > s.End {
				return true
			}

			// When Sel has a group action and X is its mast qualifier,
			// emit the full rewrite and skip children.
			if grp := ix.Group(sel.Sel); grp != nil {
				if act, ok := sw.actions[grp]; ok {
					if gid := grp.FindIdent(sel.Sel, mast.IdentUse); gid != nil && gid.Qualifier == qid {
						if act.attached {
							if sel.Sel.Name != act.targetName {
								emitEdit(plan, srcPath, selOff, selEnd, act.targetName, origin)
							}
							return false
						}
						emitEdit(plan, srcPath, qOff, selEnd, act.qualifiedName(sw), origin)
						return false
					}
				}
			}

			// Import-qualifier handling: strip self-imports, rewrite
			// aliases, and register used external imports.
			impPath, isImport := sw.importByLocal[qid.Name]
			if q := ix.Group(qid); !isImport || q == nil || q.Kind != mast.ObjectPackageName {
				return true
			}
			if impPath != sw.targetImportPath {
				sw.registerExternalImport(impPath)
			}
			if sw.targetImportPath != "" && impPath == sw.targetImportPath {
				emitEdit(plan, srcPath, qOff, selOff, "", origin)
				return true
			}
			destName := sw.destLocal(impPath)
			if destName != qid.Name {
				emitEdit(plan, srcPath, qOff, qOff+len(qid.Name), destName, origin)
			}
			return true
		}

		// Ident handler: bare (unqualified) group rewrites +
		// cross-pkg-stay qualification.
		ident, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		off := fset.Position(ident.Pos()).Offset
		endOff := off + len(ident.Name)
		if off < s.Start || endOff > s.End {
			return true
		}
		grp := ix.Group(ident)
		if grp == nil {
			return true
		}

		if act, ok := sw.actions[grp]; ok {
			newText := act.qualifiedName(sw)
			if newText == ident.Name {
				return true
			}
			emitEdit(plan, srcPath, off, endOff, newText, origin)
			return true
		}

		// Cross-pkg extraction: bare reference to a non-moved
		// package-scope source-pkg symbol must be qualified.
		if !sw.isCrossPkg || sw.srcImportPath == "" || sw.targetNames[grp] != "" ||
			grp.Kind.TravelsWithType() || !grp.IsPackageScope() {
			return true
		}
		definedInSpan := false
		inSourcePkg := false
		for _, gid := range grp.Idents {
			if gid.Kind != mast.IdentDef || gid.File == nil {
				continue
			}
			defOff := fset.Position(gid.Ident.Pos()).Offset
			defEnd := defOff + len(gid.Ident.Name)
			if gid.File.Path == rr.File.Path && defOff >= s.Start && defEnd <= s.End {
				definedInSpan = true
				break
			}
			if gid.File.Pkg == rr.File.Pkg {
				inSourcePkg = true
			}
		}
		if definedInSpan || !inSourcePkg || !token.IsExported(grp.Name) {
			return true
		}
		sw.registerImport(sw.srcImportPath)
		emitEdit(plan, srcPath, off, endOff, sw.destLocal(sw.srcImportPath)+"."+grp.Name, origin)
		return true
	})
}

// typeHasEmbeddedUses checks if a TypeName group has any Use idents
// that appear as embedded fields in struct declarations.
func typeHasEmbeddedUses(grp *mast.Group) bool {
	parents := make(parentsCache)
	for _, id := range grp.Idents {
		if id.Kind != mast.IdentUse || id.File == nil {
			continue
		}
		m := parents.of(id.File.Syntax)
		var n ast.Node = id.Ident
		for n != nil {
			if _, ok := n.(*ast.Field); ok {
				break
			}
			n = m[n]
		}
		f, ok := n.(*ast.Field)
		if !ok || len(f.Names) != 0 || embeddedTypeIdent(f.Type) != id.Ident {
			continue
		}
		if _, ok := m[m[f]].(*ast.StructType); ok {
			return true
		}
	}
	return false
}
