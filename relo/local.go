package relo

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"

	"golang.org/x/tools/go/ast/astutil"

	"github.com/loov/gorelo/mast"
)

// isLocalGroup reports whether grp is a function-local declaration:
// a parameter, result, receiver, local variable, constant or type.
func isLocalGroup(grp *mast.Group) bool {
	switch grp.Kind {
	case mast.ObjectVar, mast.ObjectConst, mast.ObjectTypeName:
	default:
		return false
	}
	return grp.DefIdent() != nil && !grp.IsPackageScope()
}

// splitLocalRelos separates renames of function-local declarations from
// the relos that go through the declaration pipeline. Locals never move,
// get no stubs and cannot collide with package-scope names, so they take
// a path of their own.
func splitLocalRelos(ix *mast.Index, relos []Relo) (rest, locals []Relo, err error) {
	renamed := make(map[*mast.Group]string)
	for _, r := range relos {
		grp := ix.Group(r.Ident)
		if grp == nil || !isLocalGroup(grp) {
			rest = append(rest, r)
			continue
		}
		if r.Remove {
			return nil, nil, fmt.Errorf("local %q cannot be removed, only renamed", grp.Name)
		}
		if r.MoveTo != "" || r.Detach || r.MethodOf != "" {
			return nil, nil, fmt.Errorf("local %q cannot be moved, only renamed", grp.Name)
		}
		if grp.Kind != mast.ObjectVar {
			return nil, nil, fmt.Errorf("renaming local %v %q is not supported", grp.Kind, grp.Name)
		}
		if r.Rename == "" || r.Rename == grp.Name || renamed[grp] == r.Rename {
			continue
		}
		if prev := renamed[grp]; prev != "" {
			return nil, nil, fmt.Errorf("conflicting renames of local %q: %q and %q", grp.Name, prev, r.Rename)
		}
		renamed[grp] = r.Rename
		locals = append(locals, r)
	}
	return rest, locals, nil
}

// computeLocalRenames checks and emits the edits for renames of locals.
// It refuses a rename when the new name is already declared in the same
// scope, when a declaration of the new name in an inner scope would
// capture a use of the local, or when the local would capture a
// reference to another declaration of the new name.
func computeLocalRenames(cc *compileCtx, locals []Relo) error {
	ix := cc.ix
	for _, r := range locals {
		grp := ix.Group(r.Ident)
		def := grp.DefIdent()
		newName := r.Rename
		if !token.IsIdentifier(newName) || newName == "_" {
			return fmt.Errorf("rename target %q is not a valid Go identifier", newName)
		}
		file := def.File.Syntax
		pos := func(p token.Pos) token.Position { return ix.Fset.Position(p) }

		var scope posRange
		for _, s := range localScopes(file, grp.Name, nil) {
			if s.decl == def.Ident.Pos() {
				scope = s
			}
		}
		if !scope.start.IsValid() {
			return fmt.Errorf("cannot determine the scope of local %q at %v", grp.Name, pos(def.Ident.Pos()))
		}

		blocks := declBlocks(file, scope.decl)
		for _, other := range localScopes(file, newName, cc.localNames) {
			// A short declaration may assign to an existing variable.
			// localScopes lists every name on its left, including such uses.
			if slices.ContainsFunc(grp.Idents, func(id *mast.Ident) bool { return id.Ident.Pos() == other.decl }) {
				continue
			}
			if slices.ContainsFunc(declBlocks(file, other.decl), func(b ast.Node) bool { return slices.Contains(blocks, b) }) {
				return fmt.Errorf("cannot rename local %q to %q: %q is already declared in that scope at %v",
					grp.Name, newName, newName, pos(other.decl))
			}
			if other.start <= scope.start && scope.end <= other.end {
				continue // outer declaration; checked below as a capture
			}
			for _, id := range grp.Idents {
				p := id.Ident.Pos()
				if id.Kind == mast.IdentUse && other.start <= p && p < other.end {
					return fmt.Errorf("cannot rename local %q to %q: the use at %v would refer to the declaration at %v",
						grp.Name, newName, pos(p), pos(other.decl))
				}
			}
		}

		if id := capturedRef(cc, file, grp, newName, scope); id != nil {
			return fmt.Errorf("cannot rename local %q to %q: the reference to %q at %v would refer to the local",
				grp.Name, newName, newName, pos(id.Pos()))
		}

		for _, id := range grp.Idents {
			off := ix.Fset.Position(id.Ident.Pos()).Offset
			if cc.movedSpans.Contains(id.File.Path, off, off+len(id.Ident.Name)) {
				return fmt.Errorf("cannot rename local %q in code that is also being moved; run the two rules separately", grp.Name)
			}
			emitEdit(cc.edits, id.File.Path, off, off+len(id.Ident.Name), newName, "rename-local")
		}
	}
	return nil
}

// capturedRef returns a bare reference to name inside scope that does
// not belong to grp, which renaming grp to name would capture. Selector
// names, field and method idents, labels and declarations are not
// references in this sense.
func capturedRef(cc *compileCtx, file *ast.File, grp *mast.Group, name string, scope posRange) *ast.Ident {
	selectors := map[*ast.Ident]bool{}
	var found *ast.Ident
	ast.Inspect(file, func(n ast.Node) bool {
		if found != nil || n == nil {
			return false
		}
		if n.End() < scope.start || n.Pos() >= scope.end {
			return false
		}
		switch n := n.(type) {
		case *ast.SelectorExpr:
			selectors[n.Sel] = true
		case *ast.BranchStmt:
			if n.Label != nil {
				selectors[n.Label] = true
			}
		case *ast.LabeledStmt:
			selectors[n.Label] = true
		case *ast.Ident:
			if n.Name != name || cc.localNames[n] != "" || selectors[n] || n.Pos() < scope.start {
				return true
			}
			g := cc.ix.Group(n)
			if target := cc.targetNames[g]; target != "" && target != name {
				if rr := cc.relocationFor(g, grp.DefIdent().File); rr == nil || !cc.hasStub(rr) {
					return true
				}
			}
			if g == grp {
				return true
			}
			// A local declared inside the scope shadows the renamed one
			// wherever its own uses are.
			if g != nil && isLocalGroup(g) {
				if p := g.DefIdent().Ident.Pos(); scope.start <= p && p < scope.end {
					return true
				}
			}
			if g != nil {
				if g.FindIdent(n, mast.IdentDef) != nil {
					return true
				}
				switch g.Kind {
				case mast.ObjectField, mast.ObjectMethod, mast.ObjectLabel:
					return true
				}
			}
			found = n
		}
		return true
	})
	return found
}

// declBlocks returns the blocks a local declared at pos is declared in.
// Parameters, results and receivers belong to the function body. A
// type switch binding is declared in the block of every clause. The
// variables of if, for, switch and range statements belong to the
// statement, not to its body.
func declBlocks(file *ast.File, pos token.Pos) []ast.Node {
	path, _ := astutil.PathEnclosingInterval(file, pos, pos)
	for _, n := range path {
		switch n := n.(type) {
		case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause, *ast.IfStmt,
			*ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt:
			return []ast.Node{n}
		case *ast.TypeSpec:
			if n.Name != path[0] {
				return []ast.Node{n} // a type parameter
			}
		case *ast.TypeSwitchStmt:
			var clauses []ast.Node
			for _, c := range n.Body.List {
				clauses = append(clauses, c)
			}
			return clauses
		case *ast.FuncDecl:
			return []ast.Node{n.Body}
		case *ast.FuncLit:
			return []ast.Node{n.Body}
		}
	}
	return nil
}
