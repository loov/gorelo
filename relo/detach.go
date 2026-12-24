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
	"github.com/loov/gorelo/internal/buildtags"
	"github.com/loov/gorelo/mast"
)

// computeDetachEdits emits primitives that detach methods (converting
// to standalone functions) and attach functions (converting to
// methods). Declaration edits land in the shared edits Plan; call-site
// edits are emitted onto the same Plan. For cross-file moves, the decl
// edits sit inside the moved span and ride along with the enclosing
// Move (the whole-file Move for file-move targets).
//
// A declaration with build-tag variants has one resolvedRelo per
// variant, but they share the call sites, which are rewritten once.
func computeDetachEdits(cc *compileCtx) error {
	callSitesDone := make(map[*mast.Group]bool)
	for _, rr := range cc.resolved {
		if !rr.Relo.Detach && rr.Relo.MethodOf == "" {
			continue
		}
		if err := checkAllVariants(cc, rr); err != nil {
			return err
		}
		callSites := !callSitesDone[rr.Group]
		callSitesDone[rr.Group] = true
		var err error
		if rr.Relo.Detach {
			err = detachMethod(cc, rr, callSites)
		} else {
			err = attachMethod(cc, rr, callSites)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checkAllVariants returns an error unless every build variant of
// rr's declaration is detached or attached the same way, since the
// call sites they share can only take one form.
func checkAllVariants(cc *compileCtx, rr *resolvedRelo) error {
	for _, id := range rr.Group.Idents {
		if id.Kind != mast.IdentDef || id.File == nil {
			continue
		}
		other := cc.byDef[definition{rr.Group, id.File}]
		if other == nil || other.Relo.Detach != rr.Relo.Detach || other.Relo.MethodOf != rr.Relo.MethodOf {
			verb := "detach"
			if !rr.Relo.Detach {
				verb = "attach"
			}
			return fmt.Errorf("cannot %s %q: the build variant in %s must be %sed as well; add a rule for it",
				verb, rr.Group.Name, filepath.Base(id.File.Path), verb)
		}
	}
	return nil
}

// detachMethod converts a method to a standalone function.
func detachMethod(cc *compileCtx, rr *resolvedRelo, callSites bool) error {
	ix := cc.ix
	if rr.File == nil {
		return nil
	}

	fd := findFuncDecl(rr.File.Syntax, rr.DefIdent.Ident)
	if fd == nil || fd.Recv == nil {
		return fmt.Errorf("cannot detach %q: cannot find method declaration", rr.Group.Name)
	}

	typeParams, err := detachTypeParams(cc, rr, fd)
	if err != nil {
		return err
	}

	detachDeclEdits(ix, rr, fd, typeParams, cc.edits)
	if !callSites {
		return nil
	}
	return detachCallSites(cc, rr, fd)
}

// Move the original field or expression so renames and import edits travel
// with it. Only discard the surrounding punctuation and whitespace. The
// group keyword includes prefix and suffix, which the renderer captures.
func moveReceiver(edits *ed.Plan, tf *token.File, node ast.Node, remove ed.Span, dest int, prefix, suffix, origin string) {
	span := ed.Span{Path: remove.Path, Start: tf.Offset(node.Pos()), End: tf.Offset(node.End())}
	if remove.Start < span.Start {
		edits.Delete(ed.Span{Path: span.Path, Start: remove.Start, End: span.Start}, origin)
	}
	if span.End < remove.End {
		edits.Delete(ed.Span{Path: span.Path, Start: span.End, End: remove.End}, origin)
	}
	moveWrapped(edits, span, dest, prefix, suffix, origin)
}

func moveWrapped(edits *ed.Plan, span ed.Span, dest int, prefix, suffix, origin string) {
	edits.Move(span, ed.Anchor{Path: span.Path, Offset: dest}, ed.MoveOptions{
		GroupKeyword: origin + "\x00" + prefix + "\x00" + suffix,
		GroupRender: func(items [][]byte) []byte {
			var result []byte
			for _, item := range items {
				result = append(result, prefix...)
				result = append(result, item...)
				result = append(result, suffix...)
			}
			return result
		},
	}, origin)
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

// detachTypeParams returns the receiver parameters to append to the
// detached function, or "" when it has none. The method's own type
// parameters (Go 1.27 generic methods) come first, followed by the
// receiver's type parameters with constraints copied from the type
// declaration. Method parameters go first so explicit instantiations
// at call sites stay valid after rewriting — l.Apply[string](f) becomes
// Apply[string](l, f), with the receiver's type arguments inferred from
// the receiver argument. Returns an error when the receiver type
// parameters cannot be reconstructed.
func detachTypeParams(cc *compileCtx, rr *resolvedRelo, fd *ast.FuncDecl) (string, error) {
	ix := cc.ix
	var parts []string
	args := typeArgExprs(fd.Recv.List[0].Type)
	if len(args) > 0 {
		recvType := receiverTypeIdent(fd.Recv)
		ts := typeSpecFor(ix, recvType)
		var constraints []ast.Expr
		if ts != nil {
			constraints = fieldListTypes(ts.TypeParams)
		}
		if len(constraints) != len(args) {
			return "", fmt.Errorf("cannot detach %q: cannot resolve type parameters of receiver type", rr.Group.Name)
		}
		// The receiver may name the type parameters differently from
		// the type declaration, and constraints can refer to them.
		rename := make(map[*mast.Group]string)
		var params []*ast.Ident
		for _, f := range ts.TypeParams.List {
			params = append(params, f.Names...)
		}
		for i, a := range args {
			id, ok := a.(*ast.Ident)
			if !ok || id.Name == "_" {
				return "", fmt.Errorf("cannot detach %q: receiver type argument is not a named type parameter", rr.Group.Name)
			}
			if g := ix.Group(params[i]); g != nil {
				rename[g] = id.Name
			}
		}
		source := ix.Group(recvType).DefIdent().File
		for i, a := range args {
			text, err := copiedConstraint(cc, rr, source, constraints[i], rename)
			if err != nil {
				return "", err
			}
			parts = append(parts, a.(*ast.Ident).Name+" "+text)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return strings.Join(parts, ", "), nil
}

// copiedConstraint rewrites a copy of the constraint for the detached
// function. Share the destination's imports, but keep the edits separate
// because the type declaration retains its own parameter names.
func copiedConstraint(cc *compileCtx, rr *resolvedRelo, source *mast.File, expr ast.Expr, rename map[*mast.Group]string) (string, error) {
	tf := cc.ix.Fset.File(expr.Pos())
	s := &span{File: source, Start: tf.Offset(expr.Pos()), End: tf.Offset(expr.End())}
	copyCtx := *cc
	copyCtx.edits = &ed.Plan{RejectNestedEdits: true}
	move := *rr
	move.File = source
	rewriteSpanQualifiers(&copyCtx, &move, s, "detach-constraint")
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if name, ok := rename[cc.ix.Group(id)]; ok {
				emitEdit(copyCtx.edits, source.Path, tf.Offset(id.Pos()), tf.Offset(id.End()), name, "detach-type-parameter")
			}
		}
		return true
	})
	// Every edit lies in the constraint, so its start offset is unchanged.
	out, err := copyCtx.edits.Apply(map[string][]byte{source.Path: fileContent(source)[:s.End]})
	if err != nil {
		return "", fmt.Errorf("copying receiver constraint: %w", err)
	}
	return string(out[source.Path][s.Start:]), nil
}

func detachDeclEdits(ix *mast.Index, rr *resolvedRelo, fd *ast.FuncDecl, typeParams string, edits *ed.Plan) {
	fset := ix.Fset
	src := fileContent(rr.File)
	path := rr.File.Path

	// Leave existing constraints in place for renames and import edits.
	if typeParams != "" {
		at, text := fd.Type.Params.Opening, "["+typeParams+"]"
		if tp := fd.Type.TypeParams; tp != nil {
			at, text = tp.List[len(tp.List)-1].End(), ", "+typeParams
		}
		off := fset.Position(at).Offset
		emitEdit(edits, path, off, off, text, "detach-type-params")
	}

	// Remove receiver: from opening paren to closing paren + trailing space.
	recvOpen := fset.Position(fd.Recv.Opening).Offset
	recvClose := fset.Position(fd.Recv.Closing).Offset
	recvEnd := recvClose + 1
	for recvEnd < len(src) && src[recvEnd] == ' ' {
		recvEnd++
	}
	prefix, suffix := "", ""
	if params := fd.Type.Params.List; len(params) > 0 {
		suffix = ", "
		// Parameters are either all named or all unnamed.
		named := len(fd.Recv.List[0].Names) > 0
		switch {
		case !named && len(params[0].Names) > 0:
			prefix = "_ "
		case named && len(params[0].Names) == 0:
			// The first parameter may start at the move's anchor.
			if params[0].Pos() == fd.Type.Params.Opening+1 {
				suffix += "_ "
				params = params[1:]
			}
			for _, param := range params {
				pos := fset.Position(param.Pos()).Offset
				emitEdit(edits, path, pos, pos, "_ ", "detach-unnamed-parameter")
			}
		}
	}
	tf := fset.File(fd.Pos())
	moveReceiver(edits, tf, fd.Recv.List[0], ed.Span{Path: path, Start: recvOpen, End: recvEnd},
		tf.Offset(fd.Type.Params.Opening)+1, prefix, suffix, "detach-receiver")
}

// The receiver argument spells out what the selector did implicitly:
// the embedded fields of a promoted method, and taking the address of
// or dereferencing the operand. For same-package detaches it adds the
// source package qualifier at call sites in other packages; for
// cross-package detaches computeConsumerEdits does. The ident region
// rename is handled by computeRenames. A method value has no call to
// take the receiver argument, and is refused.
func detachCallSites(cc *compileCtx, rr *resolvedRelo, fd *ast.FuncDecl) error {
	ix, edits, imports := cc.ix, cc.edits, cc.imports
	sameSrcPkg := !rr.isCrossPackageMove() && rr.File != nil
	// A shared call has one argument list. Only definitions whose
	// constraints overlap it can determine its receiver shape.
	type variantShape struct {
		tag     string
		pointer bool
	}
	var variants []variantShape
	for _, id := range rr.Group.Idents {
		if id.Kind == mast.IdentDef && id.File != nil {
			other := cc.byDef[definition{rr.Group, id.File}]
			decl, ok := other.enclosingDecl().(*ast.FuncDecl)
			if !ok || decl.Recv == nil {
				return fmt.Errorf("cannot detach %q: missing method declaration in %s", rr.Group.Name, id.File.Path)
			}
			_, ptr := ast.Unparen(decl.Recv.List[0].Type).(*ast.StarExpr)
			variants = append(variants, variantShape{id.File.BuildTag, ptr})
		}
	}

	parents := make(parentsCache)
	for _, id := range rr.Group.Idents {
		if id.Kind != mast.IdentUse || id.File == nil {
			continue
		}
		sel, call := enclosingCallExpr(parents.of(id.File.Syntax), id.Ident)
		if sel == nil {
			continue
		}

		_, ptrRecv := ast.Unparen(fd.Recv.List[0].Type).(*ast.StarExpr)
		if len(variants) > 1 {
			found := false
			for _, variant := range variants {
				if !buildtags.Overlap(id.File.BuildTag, variant.tag) {
					continue
				}
				if found && variant.pointer != ptrRecv {
					return fmt.Errorf("cannot detach %q at %v: receiver differs across build variants", rr.Group.Name, ix.Fset.Position(id.Ident.Pos()))
				}
				ptrRecv, found = variant.pointer, true
			}
		}

		filePath := id.File.Path
		fset := ix.Fset
		xStart := fset.Position(sel.X.Pos()).Offset

		ms := ix.MethodSel(id.Ident)
		if ms == nil {
			return fmt.Errorf("cannot detach %q: no type information for the selector %s at %v",
				rr.Group.Name, nodeString(sel, fset), fset.Position(sel.Pos()))
		}
		switch {
		case ms.Expr && len(ms.Path) > 0 && (call == nil || len(call.Args) == 0):
			return fmt.Errorf("cannot detach %q: promoted method expression %s at %v needs an explicit receiver argument; wrap it in a function literal first",
				rr.Group.Name, nodeString(sel, fset), fset.Position(sel.Pos()))
		case ms.Expr && len(ms.Path) == 0 && ms.PtrOperand && !ptrRecv:
			return fmt.Errorf("cannot detach %q: method expression %s at %v takes a pointer, but the method has a value receiver",
				rr.Group.Name, nodeString(sel, fset), fset.Position(sel.Pos()))
		case !ms.Expr && call == nil:
			return fmt.Errorf("cannot detach %q: method value %s at %v; wrap it in a function literal first",
				rr.Group.Name, nodeString(sel, fset), fset.Position(sel.Pos()))
		}

		if (!ms.Expr || len(ms.Path) > 0) && hasTupleArgument(ix, call) {
			return fmt.Errorf("cannot detach %q: split the multi-valued argument at %v into separate arguments first", rr.Group.Name, fset.Position(call.Pos()))
		}

		selStart := fset.Position(sel.Sel.Pos()).Offset

		// For same-package detaches, add the source package qualifier
		// at cross-package call sites.
		if sameSrcPkg && id.File.Pkg != rr.File.Pkg && !cc.movedSpans.Contains(filePath, selStart, selStart+len(id.Ident.Name)) {
			srcImportPath := cc.cachedImportPath(rr.SourceDir)
			if srcImportPath == "" {
				return fmt.Errorf("cannot detach %q: cannot determine the import path of %s for the call at %v",
					rr.Group.Name, rr.SourceDir, fset.Position(sel.Pos()))
			}
			site := cc.siteNames(id.File.Syntax, id.Ident.Pos())
			name := addImportEntryAt(imports, ix, filePath, importEntry{Path: srcImportPath}, site)
			emitEdit(edits, filePath, selStart, selStart, name+".", "detach-callsite-pkg-qualifier")
		}

		remove := ed.Span{Path: filePath, Start: xStart, End: selStart}
		var prefix, suffix string
		for i, f := range ms.Path {
			if name := cc.targetNames[ms.PathGroups[i]]; name != "" {
				f = name
			}
			suffix += "." + f
		}
		switch {
		case ptrRecv && !ms.PtrOperand:
			prefix = "&"
		case !ptrRecv && ms.PtrOperand:
			prefix = "*"
		}
		if ms.Expr {
			if call == nil && len(typeArgExprs(fd.Recv.List[0].Type)) > 0 {
				detachExpression(edits, fset.File(sel.Pos()), remove, sel, parents.of(id.File.Syntax), fd.Type.TypeParams)
			} else {
				edits.Discard(remove, "detach-method-expression")
			}
			if len(ms.Path) > 0 {
				// The first argument is the outer receiver. Select
				// the promoted method's receiver inside that argument.
				arg := call.Args[0]
				switch arg.(type) {
				case *ast.BinaryExpr, *ast.UnaryExpr, *ast.StarExpr:
					prefix, suffix = prefix+"(", ")"+suffix
				}
				tf := fset.File(arg.Pos())
				if prefix != "" {
					edits.Insert(ed.Anchor{Path: filePath, Offset: tf.Offset(arg.Pos())}, prefix, ed.SideBefore, "detach-expression-argument")
				}
				edits.Insert(ed.Anchor{Path: filePath, Offset: tf.Offset(arg.End())}, suffix, ed.SideBefore, "detach-expression-argument")
			}
			continue
		}
		if len(call.Args) > 0 {
			suffix += ", "
		}
		tf := fset.File(call.Pos())
		moveReceiver(edits, tf, sel.X, remove, tf.Offset(call.Lparen)+1, prefix, suffix, "detach-argument")
	}
	return nil
}

// A method expression used as a value has no receiver argument from
// which to infer the new function's receiver type parameters. Move
// explicit arguments after the method's own arguments so edits inside
// them (such as type renames) are carried along.
func detachExpression(edits *ed.Plan, tf *token.File, remove ed.Span, sel *ast.SelectorExpr, parents parentMap, params *ast.FieldList) {
	const origin = "detach-method-expression"
	t := ast.Unparen(sel.X)
	if ptr, ok := t.(*ast.StarExpr); ok {
		t = ast.Unparen(ptr.X)
	}
	args := typeArgExprs(t)
	at, prefix, suffix := sel.End(), "[", "]"
	if len(args) == 0 {
		edits.Discard(remove, origin)
		return
	}
	if params != nil {
		parent, _ := parents[sel].(ast.Expr)
		explicit := typeArgExprs(parent)
		if len(explicit) != params.NumFields() {
			// Partial instantiation needs inference from context.
			edits.Discard(remove, origin)
			return
		}
		at, prefix, suffix = explicit[len(explicit)-1].End(), ", ", ""
	}
	span := ed.Span{Path: remove.Path, Start: tf.Offset(args[0].Pos()), End: tf.Offset(args[len(args)-1].End())}
	edits.Discard(ed.Span{Path: span.Path, Start: remove.Start, End: span.Start}, origin)
	edits.Discard(ed.Span{Path: span.Path, Start: span.End, End: remove.End}, origin)
	moveWrapped(edits, span, tf.Offset(at), prefix, suffix, origin)
}

// attachMethod converts a standalone function to a method.
func attachMethod(cc *compileCtx, rr *resolvedRelo, callSites bool) error {
	ix, edits := cc.ix, cc.edits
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
	if err := checkAttachRecvType(cc, rr, firstField.Type); err != nil {
		return err
	}

	recvParams, err := attachRecvTypeParams(rr, fd, firstField)
	if err != nil {
		return err
	}
	if tp := fd.Type.TypeParams; tp != nil && len(fieldListTypes(tp)) > len(recvParams) {
		if rr.File.Pkg == nil {
			return fmt.Errorf("cannot attach %q as method: unknown package of %s", rr.Group.Name, rr.File.Path)
		}
		if v := rr.File.Pkg.GoVersion; v != "" && version.Compare("go"+v, "go1.27") < 0 {
			return fmt.Errorf("cannot attach %q as method: generic methods require go1.27 or later (module is go%s)", rr.Group.Name, v)
		}
	}

	warnAttachConstraints(cc, rr, fd, recvParams)
	attachDeclEdits(ix, rr, fd, recvParams, edits)
	if !callSites {
		return nil
	}
	return attachCallSites(cc, rr, firstField.Type, recvParams)
}

// checkAttachRecvType returns an error when the receiver type expression
// typ does not name a type that can have methods declared in the
// package the method ends up in: a type of another package, a
// predeclared type, an interface, a pointer type, or an alias of a type
// that is not declared in the same package.
func checkAttachRecvType(cc *compileCtx, rr *resolvedRelo, typ ast.Expr) error {
	ix := cc.ix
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
	if r := cc.relocationFor(grp, rr.File); r != nil {
		typeDir = r.TargetDir
	}
	if typeDir != rr.TargetDir {
		return fail("the type is declared in another package")
	}
	ts := typeSpecFor(ix, id)
	if ts == nil {
		return fail("cannot find the type declaration")
	}
	// Follow defined types and aliases declared in the module to the
	// underlying type. A cycle is a type error, so the walk is bounded.
	for range 32 {
		if ts.Assign.IsValid() {
			switch ts.Type.(type) {
			case *ast.IndexExpr, *ast.IndexListExpr:
				return fail("the type is an alias of an instantiated generic type")
			}
			target, ok := ts.Type.(*ast.Ident)
			var tg *mast.Group
			if ok {
				tg = ix.Group(target)
			}
			if tg == nil || tg.Kind != mast.ObjectTypeName || tg.Pkg != grp.Pkg {
				return fail("the type is an alias of a type declared in another package")
			}
		}
		var next *ast.Ident
		switch t := unwrapIndex(ts.Type).(type) {
		case *ast.InterfaceType:
			return fail("the type is an interface")
		case *ast.StarExpr:
			return fail("the type is a pointer type")
		case *ast.Ident:
			next = t
		case *ast.SelectorExpr:
			next = t.Sel
		}
		if next == nil {
			return nil
		}
		if ix.Group(next) == nil && (next.Name == "error" || next.Name == "any" || next.Name == "comparable") {
			return fail("the type is an interface")
		}
		if ts = typeSpecFor(ix, next); ts == nil {
			return nil
		}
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
	names := fieldNames(fd.Type.TypeParams)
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

// A method takes its receiver constraints from the type declaration.
// The body may still compile even when this broadens the method's API.
// Compare spellings conservatively: equivalent constraints written
// differently can also trigger a warning.
func warnAttachConstraints(cc *compileCtx, rr *resolvedRelo, fd *ast.FuncDecl, positions []int) {
	if len(positions) == 0 {
		return
	}
	recv := fd.Type.Params.List[0].Type
	ts := typeSpecFor(cc.ix, embeddedTypeIdent(recv))
	if ts == nil {
		return
	}
	from, to := fieldListTypes(fd.Type.TypeParams), fieldListTypes(ts.TypeParams)
	if len(to) != len(positions) {
		return // an invalid instantiation, reported by verification
	}
	params := fieldNames(fd.Type.TypeParams)
	for i, pos := range positions {
		before := nodeString(from[pos], cc.ix.Fset)
		after := nodeString(to[i], cc.ix.Fset)
		if before != after {
			cc.plan.Warnings.addAtf(rr, cc.ix,
				"attaching %q to %q replaces constraint %q on %q with %q, which may broaden the method's API",
				rr.Group.Name, rr.Relo.MethodOf, before, params[pos], after)
		} else if !slices.Equal(constraintPackages(cc.ix, from[pos]), constraintPackages(cc.ix, to[i])) {
			cc.plan.Warnings.addAtf(rr, cc.ix,
				"attaching %q to %q: constraint %q on %q refers to a different package in the receiver declaration",
				rr.Group.Name, rr.Relo.MethodOf, before, params[pos])
		}
	}
}

// Matching qualifiers can denote different packages in different files.
func constraintPackages(ix *mast.Index, expr ast.Expr) []string {
	var pkgs []string
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if g := ix.Group(id); g != nil && g.Kind != mast.ObjectPackageName {
				pkgs = append(pkgs, g.Pkg)
			}
		}
		return true
	})
	return pkgs
}

// dropReceiverParams removes runs of names or whole fields, keeping
// edits to the constraints that remain on the method.
func dropReceiverParams(edits *ed.Plan, path string, tf *token.File, tp *ast.FieldList, removed []int) {
	drop := func(start, end token.Pos) {
		edits.Discard(ed.Span{Path: path, Start: tf.Offset(start), End: tf.Offset(end)}, "attach-type-params")
	}
	if len(removed) == len(fieldListTypes(tp)) {
		drop(tp.Pos(), tp.End())
		return
	}
	// Remove the following comma, or the preceding one for a
	// trailing run. The caller handles lists with no survivors.
	dropRuns := func(nodes []ast.Node, remove []bool) {
		for i := 0; i < len(nodes); {
			if !remove[i] {
				i++
				continue
			}
			start := i
			for i < len(nodes) && remove[i] {
				i++
			}
			if i < len(nodes) {
				drop(nodes[start].Pos(), nodes[i].Pos())
			} else {
				drop(nodes[start-1].End(), nodes[i-1].End())
			}
		}
	}
	var fields []ast.Node
	var dropFields []bool
	pos := 0
	for _, f := range tp.List {
		var names []ast.Node
		var dropNames []bool
		for _, name := range f.Names {
			names = append(names, name)
			dropNames = append(dropNames, slices.Contains(removed, pos))
			pos++
		}
		whole := !slices.Contains(dropNames, false)
		if !whole {
			dropRuns(names, dropNames)
		}
		fields = append(fields, f)
		dropFields = append(dropFields, whole)
	}
	dropRuns(fields, dropFields)
}

func attachDeclEdits(ix *mast.Index, rr *resolvedRelo, fd *ast.FuncDecl, recvParams []int, edits *ed.Plan) {
	fset := ix.Fset
	path := rr.File.Path
	firstField := fd.Type.Params.List[0]

	// Drop the type parameters that moved onto the receiver.
	if tp := fd.Type.TypeParams; tp != nil && len(recvParams) > 0 {
		dropReceiverParams(edits, path, fset.File(tp.Pos()), tp, recvParams)
	}

	tf := fset.File(fd.Pos())
	remove := ed.Span{Path: path, Start: tf.Offset(fd.Type.Params.Opening) + 1, End: tf.Offset(fd.Type.Params.Closing)}
	if len(fd.Type.Params.List) > 1 {
		remove.End = tf.Offset(fd.Type.Params.List[1].Pos())
	}
	moveReceiver(edits, tf, firstField, remove, tf.Offset(fd.Name.Pos()), "(", ") ", "attach-receiver")
}

// attachCallSites rewrites call sites from Func(s, args) → s.Method(args).
// Move the first argument before the method name and drop any package qualifier.
// The ident region rename is handled by the rename pass.
func attachCallSites(cc *compileCtx, rr *resolvedRelo, recvType ast.Expr, recvParams []int) error {
	ix, edits := cc.ix, cc.edits
	// The method expression names the receiver type by its final name.
	typeName := rr.Relo.MethodOf
	star, ptrRecv := recvType.(*ast.StarExpr)
	if ptrRecv {
		recvType = star.X
	}
	if tid, ok := unwrapIndex(recvType).(*ast.Ident); ok {
		if name := cc.targetNames[ix.Group(tid)]; name != "" {
			typeName = name
		}
	}
	parents := make(parentsCache)
	for _, id := range rr.Group.Idents {
		if id.Kind != mast.IdentUse || id.File == nil {
			continue
		}

		filePath := id.File.Path
		fset := ix.Fset
		call := enclosingCallOnly(parents.of(id.File.Syntax), id.Ident)
		if call == nil {
			// A function value needs a method expression with the same signature.
			name := typeName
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
			if ptrRecv {
				name = "(*" + name + ")"
			}
			emitEdit(edits, filePath, start, end, name+".", "attach-method-expression")
			continue
		}
		if len(call.Args) == 0 {
			return fmt.Errorf("cannot attach %q: missing receiver at %v", rr.Group.Name, fset.Position(call.Pos()))
		}

		if hasTupleArgument(ix, call) {
			return fmt.Errorf("cannot attach %q: split the multi-valued argument at %v into separate arguments first", rr.Group.Name, fset.Position(call.Pos()))
		}
		recv, parens := attachRecvExpr(ix, parents, call.Args[0])
		if recv == nil {
			return fmt.Errorf("cannot attach %q: the call at %v passes an untyped constant as the receiver",
				rr.Group.Name, fset.Position(call.Pos()))
		}

		identStart := fset.Position(id.Ident.Pos()).Offset
		if id.Qualifier != nil {
			edits.Delete(ed.Span{Path: filePath, Start: fset.Position(id.Qualifier.Pos()).Offset, End: identStart}, "attach-callsite-qualifier")
		}

		tf := fset.File(call.Pos())
		// Leave retained type arguments in place so their own edits survive.
		args := typeArgExprs(call.Fun)
		for i := 0; i < len(args); {
			if !slices.Contains(recvParams, i) {
				i++
				continue
			}
			first := i
			for i < len(args) && slices.Contains(recvParams, i) {
				i++
			}
			var start, end token.Pos
			switch {
			case first == 0 && i == len(args):
				start, end = id.Ident.End(), call.Fun.End()
			case i == len(args):
				start, end = args[first-1].End(), args[i-1].End()
			default:
				start, end = args[first].Pos(), args[i].Pos()
			}
			edits.Discard(ed.Span{Path: filePath, Start: tf.Offset(start), End: tf.Offset(end)}, "attach-callsite-type-args")
		}

		remove := ed.Span{Path: filePath, Start: tf.Offset(call.Lparen) + 1, End: tf.Offset(call.Rparen)}
		if len(call.Args) > 1 {
			remove.End = tf.Offset(call.Args[1].Pos())
		}
		prefix, suffix := "", "."
		if parens {
			prefix, suffix = "(", ")."
		}
		moveReceiver(edits, tf, recv, remove, identStart, prefix, suffix, "attach-argument")
	}
	return nil
}

// A multi-valued call only expands when it is the entire argument
// list. Moving a receiver into or out of that list would break it.
func hasTupleArgument(ix *mast.Index, call *ast.CallExpr) bool {
	if len(call.Args) != 1 {
		return false
	}
	arg, ok := ast.Unparen(call.Args[0]).(*ast.CallExpr)
	return ok && ix.MultiValueCall(arg)
}

// attachRecvExpr returns the selector operand and whether it needs
// parentheses. An untyped constant has no type to carry a method.
func attachRecvExpr(ix *mast.Index, parents parentsCache, arg ast.Expr) (ast.Expr, bool) {
	if untypedConst(ix, parents, arg, 0) {
		return nil, false
	}
	if x, ok := ast.Unparen(arg).(*ast.UnaryExpr); ok && x.Op == token.AND {
		switch x.X.(type) {
		case *ast.Ident, *ast.SelectorExpr:
			return x.X, false
		}
	}
	switch arg.(type) {
	case *ast.Ident, *ast.SelectorExpr, *ast.CallExpr, *ast.IndexExpr, *ast.IndexListExpr,
		*ast.SliceExpr, *ast.TypeAssertExpr, *ast.ParenExpr:
		return arg, false
	}
	return arg, true
}

// untypedConst reports whether e is an untyped constant expression:
// literals, nil, true, false, iota, constants declared without a type
// and operators applied to them. The index has no type information, so
// constant calls such as len("x") are not recognized.
func untypedConst(ix *mast.Index, parents parentsCache, e ast.Expr, depth int) bool {
	if depth > 16 {
		return false // a constant cycle, which does not compile
	}
	switch x := ast.Unparen(e).(type) {
	case *ast.BasicLit:
		return true
	case *ast.UnaryExpr:
		return x.Op != token.AND && x.Op != token.ARROW && untypedConst(ix, parents, x.X, depth+1)
	case *ast.BinaryExpr:
		return untypedConst(ix, parents, x.X, depth+1) && untypedConst(ix, parents, x.Y, depth+1)
	case *ast.Ident:
		grp := ix.Group(x)
		if grp == nil {
			switch x.Name {
			case "nil", "true", "false", "iota":
				return true
			}
			return false
		}
		def := grp.DefIdent()
		if grp.Kind != mast.ObjectConst || def == nil || def.File == nil {
			return false
		}
		m := parents.of(def.File.Syntax)
		spec, ok := m[def.Ident].(*ast.ValueSpec)
		if !ok {
			return false
		}
		i := slices.Index(spec.Names, def.Ident)
		// A spec without values repeats the previous one in its group.
		if gd, ok := m[spec].(*ast.GenDecl); ok && len(spec.Values) == 0 && spec.Type == nil {
			for _, sp := range gd.Specs[:slices.Index(gd.Specs, ast.Spec(spec))] {
				if vs := sp.(*ast.ValueSpec); len(vs.Values) > 0 || vs.Type != nil {
					spec = vs
				}
			}
		}
		if spec.Type != nil || i >= len(spec.Values) {
			return false
		}
		return untypedConst(ix, parents, spec.Values[i], depth+1)
	}
	return false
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

// parentMap maps each node of a file to its parent.
type parentMap map[ast.Node]ast.Node

// parentsCache builds the parent map of each file once.
type parentsCache map[*ast.File]parentMap

func (c parentsCache) of(file *ast.File) parentMap {
	if m, ok := c[file]; ok {
		return m
	}
	m := make(parentMap)
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if len(stack) > 0 {
			m[n] = stack[len(stack)-1]
		}
		stack = append(stack, n)
		return true
	})
	c[file] = m
	return m
}

// callOf returns the CallExpr whose Fun is fun, possibly with an
// explicit instantiation, or nil.
func (m parentMap) callOf(fun ast.Expr) *ast.CallExpr {
	p := m[fun]
	if ix, ok := p.(*ast.IndexExpr); ok && ix.X == fun {
		fun, p = ix, m[ix]
	} else if ix, ok := p.(*ast.IndexListExpr); ok && ix.X == fun {
		fun, p = ix, m[ix]
	}
	if call, ok := p.(*ast.CallExpr); ok && call.Fun == fun {
		return call
	}
	return nil
}

// enclosingCallExpr finds the SelectorExpr containing ident as Sel,
// and optionally the enclosing CallExpr if it's being called.
func enclosingCallExpr(m parentMap, ident *ast.Ident) (*ast.SelectorExpr, *ast.CallExpr) {
	sel, ok := m[ident].(*ast.SelectorExpr)
	if !ok || sel.Sel != ident {
		return nil, nil
	}
	return sel, m.callOf(sel)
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

// enclosingCallOnly finds the CallExpr where ident, possibly
// qualified, is the function being called.
func enclosingCallOnly(m parentMap, ident *ast.Ident) *ast.CallExpr {
	var fun ast.Expr = ident
	if sel, ok := m[ident].(*ast.SelectorExpr); ok && sel.Sel == ident {
		fun = sel
	}
	return m.callOf(fun)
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
