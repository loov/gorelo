package relo

import (
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"slices"

	"github.com/loov/gorelo/mast"
)

// removedFile is the base name of the file a removed declaration moves
// into. Removal reuses the move pipeline, which already cleans up the
// source (emptied groups, unused imports, emptied files) and takes a
// type's methods along; dropRemovedFiles then discards the destination.
const removedFile = ".gorelo-removed.go"

// prepareRemovals points every removal at a removedFile next to the
// declaration.
func prepareRemovals(ix *mast.Index, relos []Relo) error {
	for i := range relos {
		r := &relos[i]
		if !r.Remove {
			continue
		}
		grp := ix.Group(r.Ident)
		if grp == nil {
			continue // resolve reports untracked idents
		}
		switch grp.Kind {
		case mast.ObjectTypeName, mast.ObjectFunc, mast.ObjectMethod, mast.ObjectConst, mast.ObjectVar:
		default:
			return fmt.Errorf("cannot remove %v %q", grp.Kind, grp.Name)
		}
		def := grp.FindIdent(r.Ident, mast.IdentDef)
		if def == nil {
			def = grp.DefIdent()
		}
		if def == nil || def.File == nil {
			return fmt.Errorf("no definition found for %q", grp.Name)
		}
		r.MoveTo = filepath.Join(filepath.Dir(def.File.Path), removedFile)
		if _, err := os.Stat(r.MoveTo); err == nil {
			return fmt.Errorf("cannot remove %q: %s exists", grp.Name, r.MoveTo)
		}
	}
	return nil
}

// isRemoval reports whether rr deletes its declaration, either because a
// rule asked for it or because its receiver type is being removed.
func isRemoval(rr *resolvedRelo) bool {
	return filepath.Base(rr.TargetFile) == removedFile
}

// Prefer the definition with the same constraint, then the only possible
// definition. An ambiguous reference must not trigger method deletion.
func variantDef(grp *mast.Group, file *mast.File) *mast.File {
	var match *mast.File
	ambiguous := false
	for _, id := range grp.Idents {
		if id.Kind != mast.IdentDef || id.File == nil {
			continue
		}
		if id.File.BuildTag == file.BuildTag {
			return id.File
		}
		if constraintsMayOverlap(id.File.BuildTag, file.BuildTag) {
			ambiguous = ambiguous || match != nil
			match = id.File
		}
	}
	if ambiguous {
		return nil
	}
	return match
}

// checkRemovals refuses the plan when code that stays still refers to a
// removed declaration. It cannot see a method that is only needed to
// satisfy an interface.
func checkRemovals(cc *compileCtx) error {
	var removed []*resolvedRelo
	for _, rr := range cc.resolved {
		if isRemoval(rr) {
			removed = append(removed, rr)
		}
	}
	inRemoved := func(id *mast.Ident) bool {
		off := cc.ix.Fset.Position(id.Ident.Pos()).Offset
		for _, rr := range removed {
			if s := cc.spans[rr]; s != nil && s.File == id.File && off >= s.Start && off < s.End {
				return true
			}
		}
		return false
	}
	for _, rr := range removed {
		if rr.Group.Kind == mast.ObjectVar && initializerCalls(rr) {
			cc.plan.Warnings.AddAtf(rr, cc.ix,
				"removing var %q drops its initializer, which makes a call; any side effects of that call are lost",
				rr.Group.Name)
		}
		for _, id := range rr.Group.Idents {
			if id.Kind == mast.IdentUse && id.File != nil && !inRemoved(id) {
				if def := variantDef(rr.Group, id.File); def != nil && def != rr.File {
					continue
				}
				return fmt.Errorf("cannot remove %q: still referenced at %v",
					rr.Group.Name, cc.ix.Fset.Position(id.Ident.Pos()))
			}
		}
	}
	return nil
}

// initializerCalls reports whether the value spec declaring rr's var
// contains a call or receive. Named conversions look like calls here.
func initializerCalls(rr *resolvedRelo) bool {
	gd, ok := rr.enclosingDecl().(*ast.GenDecl)
	if !ok {
		return false
	}
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok || !slices.Contains(vs.Names, rr.DefIdent.Ident) {
			continue
		}
		found := false
		for _, v := range vs.Values {
			ast.Inspect(v, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.FuncLit:
					return false
				case *ast.CallExpr:
					switch ast.Unparen(n.Fun).(type) {
					case *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.StructType, *ast.InterfaceType, *ast.FuncType:
						return true // Inspect the conversion argument for calls.
					}
					found = true
				case *ast.UnaryExpr:
					found = found || n.Op == token.ARROW
				}
				return !found
			})
		}
		return found
	}
	return false
}

// dropRemovedFiles discards the edits that write removedFile.
func dropRemovedFiles(plan *Plan) {
	kept := plan.Edits[:0]
	for _, e := range plan.Edits {
		if filepath.Base(e.Path) != removedFile {
			kept = append(kept, e)
		}
	}
	plan.Edits = kept
}
