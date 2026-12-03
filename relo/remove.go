package relo

import (
	"fmt"
	"os"
	"path/filepath"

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
		for _, id := range rr.Group.Idents {
			if id.Kind == mast.IdentUse && id.File != nil && !inRemoved(id) {
				return fmt.Errorf("cannot remove %q: still referenced at %v",
					rr.Group.Name, cc.ix.Fset.Position(id.Ident.Pos()))
			}
		}
	}
	return nil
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
