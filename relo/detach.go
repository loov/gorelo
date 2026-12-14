package relo

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/version"
	"path/filepath"
	"slices"
	"strings"

	ed "github.com/loov/gorelo/edit"
	"github.com/loov/gorelo/mast"
)

// computeDetachEdits emits primitives that detach methods (converting
// to standalone functions) and attach functions (converting to
// methods). Declaration edits land in the shared edits Plan; call-site
// edits are emitted onto the same Plan. For cross-file moves, the decl
// edits sit inside the moved span and ride along with the enclosing
// Move (or carryPlanInSpans for file-move targets).
func computeDetachEdits(cc *compileCtx) error {
	for _, rr := range cc.resolved {
		var err error
		switch {
		case rr.Relo.Detach:
			err = detachMethod(cc, rr)
		case rr.Relo.MethodOf != "":
			err = attachMethod(cc, rr)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// detachMethod converts a method to a standalone function.
func detachMethod(cc *compileCtx, rr *resolvedRelo) error {
	ix, reloByGroup, edits, imports := cc.ix, cc.reloByGroup, cc.edits, cc.imports
	if rr.File == nil {
		return nil
	}

	fd := findFuncDecl(rr.File.Syntax, rr.DefIdent.Ident)
	if fd == nil || fd.Recv == nil {
		return fmt.Errorf("cannot detach %q: cannot find method declaration", rr.Group.Name)
	}

	typeParams, err := detachTypeParams(ix, rr, fd)
	if err != nil {
		return err
	}

	var recvParam string
	if rr.isCrossFileMove() {
		recvParam = detachRecvParamForTarget(ix, rr, fd, reloByGroup)
	} else {
		recvParam = formatRecvAsParam(fd.Recv, ix.Fset, "", "")
	}
	detachDeclEdits(ix, rr, fd, recvParam, typeParams, edits)

	if rr.isCrossFileMove() {
		recvImportPath := detachedReceiverImportPath(ix, rr, fd, reloByGroup)
		if recvImportPath != "" {
			addImportEntry(imports, ix, rr.TargetFile, importEntry{Path: recvImportPath})
		}
	}

	return detachCallSites(cc, rr, fd)
}

// detachedReceiverImportPath returns the import path the detached
// function's target file needs to import in order to reference the
// receiver type. Returns "" when no import is needed (receiver type
// resolves to the same package as the detach target).
func detachedReceiverImportPath(ix *mast.Index, rr *resolvedRelo, fd *ast.FuncDecl, reloByGroup map[*mast.Group]*resolvedRelo) string {
	recvDir, _ := resolvedReceiverLocation(ix, rr, fd, reloByGroup)
	if recvDir == finalDir(rr) {
		return ""
	}
	return guessImportPath(recvDir)
}

// resolvedReceiverLocation returns the directory and post-rename name
// of the receiver type, accounting for concurrent moves/renames of
// the type in the same run.
func resolvedReceiverLocation(ix *mast.Index, rr *resolvedRelo, fd *ast.FuncDecl, reloByGroup map[*mast.Group]*resolvedRelo) (dir, newName string) {
	id := receiverTypeIdent(fd.Recv)
	if id != nil {
		if grp := ix.Group(id); grp != nil {
			if r, ok := reloByGroup[grp]; ok {
				return filepath.Dir(r.TargetFile), r.TargetName
			}
		}
	}
	return rr.SourceDir, ""
}

// receiverTypeIdent returns the *ast.Ident naming the receiver type
// (the T in `func (r *T)`, `func (r T)`, `func (r *T[P])`, or
// `func (r T[P, Q])`). Returns nil for shapes we don't rewrite.
func receiverTypeIdent(recv *ast.FieldList) *ast.Ident {
	if recv == nil || len(recv.List) == 0 {
		return nil
	}
	t := recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	switch x := t.(type) {
	case *ast.Ident:
		return x
	case *ast.IndexExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			return id
		}
	case *ast.IndexListExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			return id
		}
	}
	return nil
}

// typeArgExprs returns the type arguments of an instantiated type
// expression (T[A] or T[A, B]), after stripping a pointer. Returns nil
// for non-instantiated types.
func typeArgExprs(t ast.Expr) []ast.Expr {
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	switch x := t.(type) {
	case *ast.IndexExpr:
		return []ast.Expr{x.Index}
	case *ast.IndexListExpr:
		return x.Indices
	}
	return nil
}

// typeSpecFor returns the TypeSpec declaring the type that id refers
// to, or nil when it cannot be found in the index.
func typeSpecFor(ix *mast.Index, id *ast.Ident) *ast.TypeSpec {
	grp := ix.Group(id)
	if grp == nil {
		return nil
	}
	def := grp.DefIdent()
	if def == nil || def.File == nil {
		return nil
	}
	for _, decl := range def.File.Syntax.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name == def.Ident {
				return ts
			}
		}
	}
	return nil
}

// fieldListTypes returns one type expression per declared name in fl
// (so `[E, F any]` yields two entries), or nil for a nil list.
func fieldListTypes(fl *ast.FieldList) []ast.Expr {
	if fl == nil {
		return nil
	}
	var out []ast.Expr
	for _, f := range fl.List {
		for range f.Names {
			out = append(out, f.Type)
		}
	}
	return out
}

// detachTypeParams returns the bracketed type parameter list text for
// the detached function, or "" when it has none. The method's own type
// parameters (Go 1.27 generic methods) come first, followed by the
// receiver's type parameters with constraints copied from the type
// declaration. Method parameters go first so explicit instantiations
// at call sites stay valid after rewriting — l.Apply[string](f) becomes
// Apply[string](l, f), with the receiver's type arguments inferred from
// the receiver argument. Returns an error when the receiver type
// parameters cannot be reconstructed.
func detachTypeParams(ix *mast.Index, rr *resolvedRelo, fd *ast.FuncDecl) (string, error) {
	var parts []string
	if tp := fd.Type.TypeParams; tp != nil && len(tp.List) > 0 {
		parts = append(parts, formatTypeParams(tp, ix.Fset))
	}
	args := typeArgExprs(fd.Recv.List[0].Type)
	if len(args) > 0 {
		ts := typeSpecFor(ix, receiverTypeIdent(fd.Recv))
		var constraints []ast.Expr
		if ts != nil {
			constraints = fieldListTypes(ts.TypeParams)
		}
		if len(constraints) != len(args) {
			return "", fmt.Errorf("cannot detach %q: cannot resolve type parameters of receiver type", rr.Group.Name)
		}
		for i, a := range args {
			id, ok := a.(*ast.Ident)
			if !ok || id.Name == "_" {
				return "", fmt.Errorf("cannot detach %q: receiver type argument is not a named type parameter", rr.Group.Name)
			}
			// ponytail: constraint text is copied verbatim from the type
			// declaration; constraints naming imports or unexported
			// identifiers of the source package are not re-qualified
			// for cross-package targets.
			parts = append(parts, id.Name+" "+nodeString(constraints[i], ix.Fset))
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "[" + strings.Join(parts, ", ") + "]", nil
}

// detachDeclEdits emits primitives onto edits that convert a method
// declaration into a standalone function. recvParam is the receiver
// text formatted as a function parameter; callers decide whether to
// qualify it with a package prefix and/or substitute a renamed base
// type. The declaration rename (if any) is handled by the rename pass.
func detachDeclEdits(ix *mast.Index, rr *resolvedRelo, fd *ast.FuncDecl, recvParam, typeParams string, edits *ed.Plan) {
	fset := ix.Fset
	src := fileContent(rr.File)
	path := rr.File.Path

	// Rewrite (or insert) the type parameter list.
	if tp := fd.Type.TypeParams; tp != nil {
		emitEdit(edits, path, fset.Position(tp.Opening).Offset, fset.Position(tp.Closing).Offset+1, typeParams, "detach-type-params")
	} else if typeParams != "" {
		emitEdit(edits, path, fset.Position(fd.Type.Params.Opening).Offset, fset.Position(fd.Type.Params.Opening).Offset, typeParams, "detach-type-params")
	}

	// Remove receiver: from opening paren to closing paren + trailing space.
	recvOpen := fset.Position(fd.Recv.Opening).Offset
	recvClose := fset.Position(fd.Recv.Closing).Offset
	recvEnd := recvClose + 1
	for recvEnd < len(src) && src[recvEnd] == ' ' {
		recvEnd++
	}
	edits.Delete(ed.Span{Path: path, Start: recvOpen, End: recvEnd}, "detach-remove-recv")

	// Insert receiver as first parameter.
	paramsOpen := fset.Position(fd.Type.Params.Opening).Offset
	hasParams := fd.Type.Params != nil && len(fd.Type.Params.List) > 0
	insertText := recvParam
	if hasParams {
		insertText += ", "
	}
	edits.Insert(ed.Anchor{Path: path, Offset: paramsOpen + 1}, insertText, ed.SideBefore, "detach-insert-param")
}

// detachRecvParamForTarget returns the receiver text formatted as a
// parameter for a cross-package detach. When the receiver type is
// itself being moved or renamed in the same run, the post-operation
// name and package qualifier are substituted.
func detachRecvParamForTarget(ix *mast.Index, rr *resolvedRelo, fd *ast.FuncDecl, reloByGroup map[*mast.Group]*resolvedRelo) string {
	recvDir, recvNewName := resolvedReceiverLocation(ix, rr, fd, reloByGroup)
	var pkgQualifier string
	if recvDir != finalDir(rr) {
		if recvImportPath := guessImportPath(recvDir); recvImportPath != "" {
			pkgQualifier = packageNameForImport(ix, recvImportPath)
		}
	}
	return formatRecvAsParam(fd.Recv, ix.Fset, pkgQualifier, recvNewName)
}

// detachCallSites rewrites call sites from s.Method(args) so that the
// receiver expression is removed from the selector and inserted as the
// first argument, and method expressions T.Method(t, args) so that the
// type is removed. It only performs structural edits: Delete "recv."
// in the qualifier region and Insert "recv, " as the first argument.
// The receiver argument spells out what the selector did implicitly:
// the embedded fields of a promoted method, and taking the address of
// or dereferencing the operand. For same-package detaches it adds the
// source package qualifier at call sites in other packages; for
// cross-package detaches computeConsumerEdits does. The ident region
// rename is handled by computeRenames. A method value has no call to
// take the receiver argument, and is refused.
func detachCallSites(cc *compileCtx, rr *resolvedRelo, fd *ast.FuncDecl) error {
	ix, edits, imports := cc.ix, cc.edits, cc.imports
	var srcImportPath string
	if !rr.isCrossPackageMove() && rr.File != nil {
		srcImportPath = guessImportPath(rr.SourceDir)
	}
	_, ptrRecv := fd.Recv.List[0].Type.(*ast.StarExpr)

	for _, id := range rr.Group.Idents {
		if id.Kind != mast.IdentUse || id.File == nil {
			continue
		}
		sel, call := enclosingCallExpr(id.File.Syntax, id.Ident)
		if sel == nil {
			continue
		}

		filePath := id.File.Path
		fset := ix.Fset
		src := fileContent(id.File)

		xStart := fset.Position(sel.X.Pos()).Offset
		recvText := cc.receiverText(sel.X, src)

		ms := ix.MethodSel(id.Ident)
		if ms == nil {
			ms = &mast.MethodSel{PtrOperand: ptrRecv}
		}
		switch {
		case ms.Expr && ms.PtrOperand && !ptrRecv:
			return fmt.Errorf("cannot detach %q: method expression %s at %v takes a pointer, but the method has a value receiver",
				rr.Group.Name, recvText+"."+id.Ident.Name, fset.Position(sel.Pos()))
		case !ms.Expr && call == nil:
			return fmt.Errorf("cannot detach %q: method value %s at %v; wrap it in a function literal first",
				rr.Group.Name, recvText+"."+id.Ident.Name, fset.Position(sel.Pos()))
		}

		selStart := fset.Position(sel.Sel.Pos()).Offset

		// Delete the qualifier region [xStart, selStart) — removes "recv.".
		emitEdit(edits, filePath, xStart, selStart, "", "detach-callsite-qualifier")

		// For same-package detaches, add the source package qualifier
		// at cross-package call sites.
		if srcImportPath != "" && id.File.Pkg != rr.File.Pkg {
			site := cc.siteNames(id.File.Syntax, id.Ident.Pos())
			name := addImportEntryAt(imports, ix, filePath, importEntry{Path: srcImportPath}, site)
			emitEdit(edits, filePath, selStart, selStart, name+".", "detach-callsite-pkg-qualifier")
		}

		if ms.Expr {
			continue // the receiver is already the first argument
		}
		arg := recvText
		for _, f := range ms.Path {
			arg += "." + f
		}
		switch {
		case ptrRecv && !ms.PtrOperand:
			arg = "&" + arg
		case !ptrRecv && ms.PtrOperand:
			arg = "*" + arg
		}
		lparen := fset.Position(call.Lparen).Offset
		if len(call.Args) > 0 {
			arg += ", "
		}
		edits.Insert(ed.Anchor{Path: filePath, Offset: lparen + 1}, arg, ed.SideBefore, "detach-callsite-recv-arg")
	}
	return nil
}

// The selector deletion also consumes rename edits inside the receiver.
func (cc *compileCtx) receiverText(expr ast.Expr, src []byte) string {
	tf := cc.ix.Fset.File(expr.Pos())
	start := tf.Offset(expr.Pos())
	var b strings.Builder
	ast.Inspect(expr, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		name := cc.localNames[id]
		if rr := cc.reloByGroup[cc.ix.Group(id)]; rr != nil && !cc.hasStub(rr) {
			name = rr.TargetName
		}
		if name != "" && name != id.Name {
			b.Write(src[start:tf.Offset(id.Pos())])
			b.WriteString(name)
			start = tf.Offset(id.End())
		}
		return true
	})
	b.Write(src[start:tf.Offset(expr.End())])
	return b.String()
}

// attachMethod converts a standalone function to a method.
func attachMethod(cc *compileCtx, rr *resolvedRelo) error {
	ix, reloByGroup, edits := cc.ix, cc.reloByGroup, cc.edits
	if rr.File == nil {
		return nil
	}

	fd := findFuncDecl(rr.File.Syntax, rr.DefIdent.Ident)
	if fd == nil {
		return fmt.Errorf("cannot attach %q: cannot find function declaration", rr.Group.Name)
	}
	if fd.Recv != nil {
		return fmt.Errorf("cannot attach %q: already a method", rr.Group.Name)
	}
	if fd.Type.Params == nil || len(fd.Type.Params.List) == 0 {
		return fmt.Errorf("cannot attach %q as method: no parameters", rr.Group.Name)
	}

	firstField := fd.Type.Params.List[0]
	if _, isEllipsis := firstField.Type.(*ast.Ellipsis); isEllipsis {
		return fmt.Errorf("cannot attach %q as method: first parameter is variadic", rr.Group.Name)
	}
	if len(firstField.Names) == 0 {
		return fmt.Errorf("cannot attach %q as method: first parameter has no name", rr.Group.Name)
	}
	if len(firstField.Names) > 1 {
		return fmt.Errorf("cannot attach %q as method: first parameter field has multiple names", rr.Group.Name)
	}

	recvTypeName := typeExprName(firstField.Type)
	if recvTypeName != rr.Relo.MethodOf {
		return fmt.Errorf("cannot attach %q as method on %q: first parameter type is %q",
			rr.Group.Name, rr.Relo.MethodOf, recvTypeName)
	}
	if err := checkAttachRecvType(ix, rr, firstField.Type, reloByGroup); err != nil {
		return err
	}

	recvParams, err := attachRecvTypeParams(rr, fd, firstField)
	if err != nil {
		return err
	}
	if tp := fd.Type.TypeParams; tp != nil && len(fieldListTypes(tp)) > len(recvParams) {
		if v := rr.File.Pkg.GoVersion; v != "" && version.Compare("go"+v, "go1.27") < 0 {
			return fmt.Errorf("cannot attach %q as method: generic methods require go1.27 or later (module is go%s)", rr.Group.Name, v)
		}
	}

	// Emit declaration edits unconditionally. The cross-file path
	// strips the receiver type's package qualifier when moving into
	// that type's package (self-import removal); the decl edits sit
	// inside the moved span and ride along with the enclosing Move at
	// apply time.
	unqualifyPkgPath := ""
	if rr.isCrossFileMove() {
		unqualifyPkgPath = finalImportPath(rr)
	}
	recvText := attachRecvText(rr.File, ix.Fset, fd, unqualifyPkgPath)
	attachDeclEdits(ix, rr, fd, recvText, recvParams, edits)

	return attachCallSites(cc, rr, firstField.Type, recvParams)
}

// checkAttachRecvType returns an error when the receiver type expression
// typ does not name a type that can have methods declared in the
// package the method ends up in: a type of another package, a
// predeclared type, an interface, a pointer type, or an alias of a type
// that is not declared in the same package.
func checkAttachRecvType(ix *mast.Index, rr *resolvedRelo, typ ast.Expr, reloByGroup map[*mast.Group]*resolvedRelo) error {
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	var id *ast.Ident
	switch x := unwrapIndex(typ).(type) {
	case *ast.Ident:
		id = x
	case *ast.SelectorExpr:
		id = x.Sel
	}
	fail := func(why string) error {
		return fmt.Errorf("cannot attach %q as method on %q: %s", rr.Group.Name, rr.Relo.MethodOf, why)
	}
	var grp *mast.Group
	if id != nil {
		grp = ix.Group(id)
	}
	if grp == nil || grp.Kind != mast.ObjectTypeName {
		return fail("not a type declared in this module")
	}
	def := grp.DefIdent()
	if def == nil || def.File == nil {
		return fail("cannot find the type declaration")
	}
	typeDir := filepath.Dir(def.File.Path)
	if r := reloByGroup[grp]; r != nil {
		typeDir = r.TargetDir
	}
	if typeDir != finalDir(rr) {
		return fail("the type is declared in another package")
	}
	ts := typeSpecFor(ix, id)
	if ts == nil {
		return fail("cannot find the type declaration")
	}
	if ts.Assign.IsValid() {
		target, ok := unwrapIndex(ts.Type).(*ast.Ident)
		var tg *mast.Group
		if ok {
			tg = ix.Group(target)
		}
		if tg == nil || tg.Kind != mast.ObjectTypeName || tg.Pkg != grp.Pkg {
			return fail("the type is an alias of a type declared in another package")
		}
		return nil
	}
	switch ts.Type.(type) {
	case *ast.InterfaceType:
		return fail("the type is an interface")
	case *ast.StarExpr:
		return fail("the type is a pointer type")
	}
	return nil
}

// attachRecvTypeParams returns, for a function becoming a method, the
// positions within fd's type parameter list of the parameters that
// move onto the receiver (the E in `func F[E, G any](l List[E], ...)`
// → `func (l List[E]) F[G any](...)`). The rest stay on the method as
// Go 1.27 generic method type parameters. Returns an error when the
// receiver's type arguments are not distinct type parameters of fd.
func attachRecvTypeParams(rr *resolvedRelo, fd *ast.FuncDecl, firstField *ast.Field) ([]int, error) {
	args := typeArgExprs(firstField.Type)
	if len(args) == 0 {
		return nil, nil
	}
	var names []string
	if fd.Type.TypeParams != nil {
		for _, f := range fd.Type.TypeParams.List {
			for _, n := range f.Names {
				names = append(names, n.Name)
			}
		}
	}
	var positions []int
	for _, a := range args {
		id, ok := a.(*ast.Ident)
		pos := -1
		if ok {
			pos = slices.Index(names, id.Name)
		}
		if pos < 0 || slices.Contains(positions, pos) {
			return nil, fmt.Errorf("cannot attach %q as method: receiver type arguments must be distinct type parameters of the function",
				rr.Group.Name)
		}
		positions = append(positions, pos)
	}
	return positions, nil
}

// attachTypeParamsText returns the rewritten bracketed type parameter
// list of fd with the parameters at the given positions removed, or ""
// when none remain.
func attachTypeParamsText(fd *ast.FuncDecl, removed []int, fset *token.FileSet) string {
	kept := &ast.FieldList{}
	pos := 0
	for _, f := range fd.Type.TypeParams.List {
		nf := &ast.Field{Type: f.Type}
		for _, n := range f.Names {
			if !slices.Contains(removed, pos) {
				nf.Names = append(nf.Names, n)
			}
			pos++
		}
		if len(nf.Names) > 0 {
			kept.List = append(kept.List, nf)
		}
	}
	if len(kept.List) == 0 {
		return ""
	}
	return "[" + formatTypeParams(kept, fset) + "]"
}

// attachDeclEdits emits primitives onto edits that convert a function
// declaration into a method. recvText is the receiver formatted as the
// field inside the method's receiver parens. The declaration rename
// (if any) is handled by the rename pass on the ident region.
func attachDeclEdits(ix *mast.Index, rr *resolvedRelo, fd *ast.FuncDecl, recvText string, recvParams []int, edits *ed.Plan) {
	fset := ix.Fset
	path := rr.File.Path
	firstField := fd.Type.Params.List[0]

	// Drop the type parameters that moved onto the receiver.
	if tp := fd.Type.TypeParams; tp != nil && len(recvParams) > 0 {
		emitEdit(edits, path, fset.Position(tp.Opening).Offset, fset.Position(tp.Closing).Offset+1,
			attachTypeParamsText(fd, recvParams, fset), "attach-type-params")
	}

	// Insert receiver before the function name.
	nameStart := fset.Position(fd.Name.Pos()).Offset
	edits.Insert(ed.Anchor{Path: path, Offset: nameStart},
		"("+recvText+") ", ed.SideBefore, "attach-insert-recv")

	// Remove first parameter from parameter list.
	paramsOpen := fset.Position(fd.Type.Params.Opening).Offset
	paramEnd := fset.Position(firstField.End()).Offset
	removeEnd := paramEnd
	if len(fd.Type.Params.List) > 1 {
		nextStart := fset.Position(fd.Type.Params.List[1].Pos()).Offset
		removeEnd = nextStart
	}
	edits.Delete(ed.Span{Path: path, Start: paramsOpen + 1, End: removeEnd}, "attach-remove-first-param")
}

// attachRecvText returns the receiver text for an attach declaration.
// When unqualifyPkgPath is non-empty and matches the first parameter's
// package qualifier, that qualifier is stripped (self-import removal
// when moving into the receiver type's package). The default — passing
// "" — preserves the literal source text.
func attachRecvText(file *mast.File, fset *token.FileSet, fd *ast.FuncDecl, unqualifyPkgPath string) string {
	if file == nil {
		return ""
	}
	firstField := fd.Type.Params.List[0]
	if unqualifyPkgPath != "" {
		if stripped, ok := strippedRecvText(file, firstField, unqualifyPkgPath); ok {
			return stripped
		}
	}
	paramStart := fset.Position(firstField.Pos()).Offset
	paramEnd := fset.Position(firstField.End()).Offset
	return string(file.Src[paramStart:paramEnd])
}

// strippedRecvText attempts to rewrite a first-parameter field as a
// receiver with its package qualifier removed, returning the new text
// and true when the field's type matches unqualifyPkgPath. Handles
// both value (`s srv.Server`) and pointer (`s *srv.Server`) receivers.
func strippedRecvText(file *mast.File, firstField *ast.Field, unqualifyPkgPath string) (string, bool) {
	nameStr := ""
	if len(firstField.Names) > 0 {
		nameStr = firstField.Names[0].Name + " "
	}
	typ := firstField.Type
	prefix := ""
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
		prefix = "*"
	}
	if sel, ok := typ.(*ast.SelectorExpr); ok {
		if qualIdent, ok := sel.X.(*ast.Ident); ok {
			if findImportPathForIdent(file, qualIdent.Name) == unqualifyPkgPath {
				return nameStr + prefix + sel.Sel.Name, true
			}
		}
	}
	return "", false
}

// findImportPathForIdent returns the import path associated with a package
// qualifier ident name in the given file, or "" if not found.
func findImportPathForIdent(f *mast.File, name string) string {
	if f == nil {
		return ""
	}
	for _, imp := range f.Syntax.Imports {
		localName := importLocalName(imp, importPath(imp))
		if localName == name {
			return importPath(imp)
		}
	}
	return ""
}

// attachCallSites rewrites call sites from Func(s, args) → s.Method(args).
// It edits the qualifier region [editStart, identStart) to replace `pkg.`
// or bare with `recv.`, and emits structural edits to remove the first arg.
// The ident region rename is handled by the rename pass.
func attachCallSites(cc *compileCtx, rr *resolvedRelo, recvType ast.Expr, recvParams []int) error {
	ix, edits := cc.ix, cc.edits
	for _, id := range rr.Group.Idents {
		if id.Kind != mast.IdentUse || id.File == nil {
			continue
		}

		filePath := id.File.Path
		fset := ix.Fset
		src := fileContent(id.File)

		call := enclosingCallOnly(id.File.Syntax, id.Ident)
		if call == nil {
			// A function value needs a method expression with the same signature.
			name := rr.Relo.MethodOf
			if rr.isCrossPackageMove() || len(recvParams) > 0 ||
				(id.Qualifier == nil && cc.inLocalScope(id.File.Syntax, name, id.Ident.Pos())) {
				return fmt.Errorf("cannot attach %q: cannot preserve function value at %v", rr.Group.Name, fset.Position(id.Ident.Pos()))
			}
			end := fset.Position(id.Ident.Pos()).Offset
			start := end
			if id.Qualifier != nil {
				start = fset.Position(id.Qualifier.Pos()).Offset
				name = id.Qualifier.Name + "." + name
			}
			if _, ptr := recvType.(*ast.StarExpr); ptr {
				name = "(*" + name + ")"
			}
			emitEdit(edits, filePath, start, end, name+".", "attach-method-expression")
			continue
		}
		if len(call.Args) == 0 {
			return fmt.Errorf("cannot attach %q: missing receiver at %v", rr.Group.Name, fset.Position(call.Pos()))
		}

		recvText, ok := attachRecvExpr(call.Args[0], src, fset)
		if !ok {
			return fmt.Errorf("cannot attach %q: the call at %v passes an untyped constant as the receiver",
				rr.Group.Name, fset.Position(call.Pos()))
		}

		identStart := fset.Position(id.Ident.Pos()).Offset
		editStart := identStart
		if id.Qualifier != nil {
			editStart = fset.Position(id.Qualifier.Pos()).Offset
		}

		// Edit qualifier region: replace `pkg.` or bare prefix with `recv.`
		// A bare call gets an Insert on SideAfter: the new receiver belongs
		// to the identifier, so an Insert at the same offset that belongs
		// to the preceding token comes first. In f(g(x)), detaching f
		// inserts "x, " right after "(" and attaching g inserts "x."
		// before g, giving f(x, x.g()).
		if editStart == identStart {
			edits.Insert(ed.Anchor{Path: filePath, Offset: identStart}, recvText+".", ed.SideAfter, "attach-callsite-qualifier")
		} else {
			emitEdit(edits, filePath, editStart, identStart, recvText+".", "attach-callsite-qualifier")
		}

		// Drop the receiver's type arguments from an explicit
		// instantiation: Apply[int, string](l, f) → l.Apply[string](f).
		if args := typeArgExprs(call.Fun); len(args) > 0 && len(recvParams) > 0 {
			var kept []string
			for i, a := range args {
				if !slices.Contains(recvParams, i) {
					kept = append(kept, string(src[fset.Position(a.Pos()).Offset:fset.Position(a.End()).Offset]))
				}
			}
			text := ""
			if len(kept) > 0 {
				text = "[" + strings.Join(kept, ", ") + "]"
			}
			emitEdit(edits, filePath, identStart+len(id.Ident.Name), fset.Position(call.Fun.End()).Offset, text, "attach-callsite-type-args")
		}

		lparen := fset.Position(call.Lparen).Offset
		if len(call.Args) > 1 {
			secondArg := call.Args[1]
			secondStart := fset.Position(secondArg.Pos()).Offset
			edits.Delete(ed.Span{Path: filePath, Start: lparen + 1, End: secondStart}, "attach-callsite-strip-recv-arg")
		} else {
			rparen := fset.Position(call.Rparen).Offset
			edits.Delete(ed.Span{Path: filePath, Start: lparen + 1, End: rparen}, "attach-callsite-empty-args")
		}
	}
	return nil
}

// attachRecvExpr returns the text of the call argument arg written as
// the operand of a selector. An operand that is not a primary
// expression is parenthesized: abs(-x) becomes (-x).Abs(), not
// -x.Abs(). inc(&t) becomes t.Inc(), which takes t's address
// implicitly. Reports false for nil and literal constants, which have
// no type to carry the method.
func attachRecvExpr(arg ast.Expr, src []byte, fset *token.FileSet) (string, bool) {
	text := func(e ast.Expr) string {
		return string(src[fset.Position(e.Pos()).Offset:fset.Position(e.End()).Offset])
	}
	switch x := ast.Unparen(arg).(type) {
	case *ast.BasicLit:
		return "", false
	case *ast.Ident:
		if x.Name == "nil" {
			return "", false
		}
	case *ast.UnaryExpr:
		if _, lit := ast.Unparen(x.X).(*ast.BasicLit); lit {
			return "", false
		}
		if x.Op == token.AND {
			switch x.X.(type) {
			case *ast.Ident, *ast.SelectorExpr:
				return text(x.X), true
			}
		}
	}
	switch arg.(type) {
	case *ast.Ident, *ast.SelectorExpr, *ast.CallExpr, *ast.IndexExpr, *ast.IndexListExpr,
		*ast.SliceExpr, *ast.TypeAssertExpr, *ast.ParenExpr:
		return text(arg), true
	}
	return "(" + text(arg) + ")", true
}

// findFuncDecl returns the FuncDecl whose Name matches ident.
func findFuncDecl(file *ast.File, ident *ast.Ident) *ast.FuncDecl {
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fd.Name == ident {
			return fd
		}
	}
	return nil
}

// enclosingCallExpr finds the SelectorExpr containing ident as Sel,
// and optionally the enclosing CallExpr if it's being called.
func enclosingCallExpr(file *ast.File, ident *ast.Ident) (sel *ast.SelectorExpr, call *ast.CallExpr) {
	ast.Inspect(file, func(n ast.Node) bool {
		if sel != nil {
			return false
		}
		switch x := n.(type) {
		case *ast.CallExpr:
			if s, ok := unwrapIndex(x.Fun).(*ast.SelectorExpr); ok && s.Sel == ident {
				sel = s
				call = x
				return false
			}
		case *ast.SelectorExpr:
			if x.Sel == ident {
				sel = x
				return false
			}
		}
		return true
	})
	return
}

// unwrapIndex strips an explicit instantiation (f[T] or f[T, U]) from
// a call's Fun expression, returning the instantiated expression.
func unwrapIndex(e ast.Expr) ast.Expr {
	switch x := e.(type) {
	case *ast.IndexExpr:
		return x.X
	case *ast.IndexListExpr:
		return x.X
	}
	return e
}

// enclosingCallOnly finds the CallExpr where ident is the function being called.
func enclosingCallOnly(file *ast.File, ident *ast.Ident) *ast.CallExpr {
	var result *ast.CallExpr
	ast.Inspect(file, func(n ast.Node) bool {
		if result != nil {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := unwrapIndex(call.Fun).(type) {
		case *ast.Ident:
			if fun == ident {
				result = call
				return false
			}
		case *ast.SelectorExpr:
			if fun.Sel == ident {
				result = call
				return false
			}
		}
		return true
	})
	return result
}

// formatRecvAsParam formats a receiver field list as a parameter string.
// If pkgQualifier is non-empty, the receiver type is qualified (e.g.,
// "s *pkg.Server"). If typeNewName is non-empty, the receiver type's
// base name is replaced (used when the type is being renamed in the
// same run). Pointer indirection and generic type arguments are
// preserved.
func formatRecvAsParam(recv *ast.FieldList, fset *token.FileSet, pkgQualifier, typeNewName string) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	field := recv.List[0]
	var typeStr string
	if typeNewName != "" {
		typeStr = formatTypeWithRenamedIdent(field.Type, fset, typeNewName)
	} else {
		typeStr = nodeString(field.Type, fset)
	}
	if pkgQualifier != "" {
		typeStr = qualifyTypeStr(typeStr, pkgQualifier)
	}
	if len(field.Names) > 0 {
		return field.Names[0].Name + " " + typeStr
	}
	return typeStr
}

// formatTypeWithRenamedIdent serializes a receiver type expression,
// replacing the innermost type-name Ident with newName. Pointer wraps
// and generic type-argument lists are preserved as-is.
func formatTypeWithRenamedIdent(expr ast.Expr, fset *token.FileSet, newName string) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "*" + formatTypeWithRenamedIdent(e.X, fset, newName)
	case *ast.Ident:
		return newName
	case *ast.IndexExpr:
		return newName + "[" + nodeString(e.Index, fset) + "]"
	case *ast.IndexListExpr:
		parts := make([]string, 0, len(e.Indices))
		for _, idx := range e.Indices {
			parts = append(parts, nodeString(idx, fset))
		}
		return newName + "[" + strings.Join(parts, ", ") + "]"
	}
	return nodeString(expr, fset)
}

// qualifyTypeStr prepends a package qualifier to a type string,
// handling pointer indirection (e.g., "*Server" → "*pkg.Server").
func qualifyTypeStr(typeStr, pkg string) string {
	if len(typeStr) > 0 && typeStr[0] == '*' {
		return "*" + pkg + "." + typeStr[1:]
	}
	return pkg + "." + typeStr
}

// typeExprName returns the base type name from a type expression,
// stripping pointer indirection and package qualifiers.
func typeExprName(expr ast.Expr) string {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	expr = unwrapIndex(expr)
	if ident, ok := expr.(*ast.Ident); ok {
		return ident.Name
	}
	if sel, ok := expr.(*ast.SelectorExpr); ok {
		return sel.Sel.Name
	}
	return ""
}
