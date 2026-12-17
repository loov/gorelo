package relo

import (
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"

	"github.com/loov/gorelo/mast"
)

// validate.go holds POST-RESOLUTION validators. Every function here
// takes []*resolvedRelo (or a derived map keyed by *resolvedRelo) so
// that its decisions see the full resolved move/rename set and the
// expanded file-move relos. This is the enforcement boundary for the
// bug class behind 6f72da8 and d39ff98: a naive per-rule check that
// only looks at one relo at a time loses information about concurrent
// file moves, renames, and attach/detach operations in the same run.
//
// Pre-resolution validation (per-relo kind checks, identifier validity,
// dedup) lives in resolve.go. The per-relo pipeline there uses the raw
// []Relo input and does NOT have access to []*resolvedRelo — by design.
//
// A lint test (TestPostResolutionValidatorsTakeResolved in
// validate_lint_test.go) scans this file and conflict.go to ensure the
// convention cannot silently drift: any function named check*/detect*/
// validate* here must take []*resolvedRelo, a map keyed by
// *resolvedRelo, or *compileCtx.

// checkUnexportedCrossPkg rejects cross-package moves of unexported
// declarations that have references outside the move set. A reference
// inside a declaration that moves to the same destination directory,
// including the moved declaration itself, travels along with the def
// and does not count as external. Whole-file moves expand into such
// per-declaration relos, so their files need no separate handling.
//
// Post-resolution because the decision depends on the full resolved
// set: a per-relo check cannot see which other declarations are
// riding along to the same directory.
func checkUnexportedCrossPkg(resolved []*resolvedRelo, _ []*fileMoveInfo) error {
	byDef := relosByDefIdent(resolved)
	for _, rr := range resolved {
		// Synthesized relos (auto-added methods for a moving type)
		// are handled by synthesize(): unexported methods that are
		// only called from sibling methods of the same type stay
		// unexported on purpose. Skip them so the check keeps its
		// original user-facing scope.
		if rr.Synthesized {
			continue
		}
		if !rr.isCrossPackageMove() {
			continue
		}
		if token.IsExported(rr.TargetName) {
			continue
		}
		for _, id := range rr.Group.Idents {
			if id.Kind != mast.IdentUse || id.File == nil {
				continue
			}
			// Code that stays behind is in another package than the
			// destination, so only code moving there can use the name.
			if dir, moves := useFinalDir(byDef, id); moves && (dir == "" || dir == finalDir(rr)) {
				continue
			}
			return fmt.Errorf("unexported name %q cannot be moved cross-package without a rename to an exported name", rr.Group.Name)
		}
	}
	return nil
}

// checkUnexportedDetach rejects a detach or attach that gives the
// declaration an unexported name while code in another package uses
// it. A method is reached through its receiver from anywhere; the
// function it becomes, or the method a function becomes, is not when
// its name is unexported.
func checkUnexportedDetach(resolved []*resolvedRelo, ix *mast.Index) error {
	byDef := relosByDefIdent(resolved)
	var pkgByDir map[string]*mast.Package
	for _, rr := range resolved {
		if (!rr.Relo.Detach && rr.Relo.MethodOf == "") || token.IsExported(rr.TargetName) {
			continue
		}
		dir := finalDir(rr)
		for _, id := range rr.Group.Idents {
			if id.Kind != mast.IdentUse || id.File == nil || id.File.Pkg == nil {
				continue
			}
			useDir, moves := useFinalDir(byDef, id)
			if moves && useDir == "" {
				continue
			}
			if useDir == dir {
				if moves {
					continue
				}
				if pkgByDir == nil {
					pkgByDir = buildPkgByDir(ix)
				}
				// An external test or ignored file shares the directory
				// but not the package.
				if pkg := pkgByDir[dir]; pkg != nil && pkg.Name == id.File.Syntax.Name.Name {
					continue
				}
			}
			verb := "detach"
			if !rr.Relo.Detach {
				verb = "attach"
			}
			return fmt.Errorf("cannot %s %q as unexported %q: it is used from another package at %v",
				verb, rr.Group.Name, rr.TargetName, ix.Fset.Position(id.Ident.Pos()))
		}
	}
	return nil
}

// relosByDefIdent indexes resolved relos by the ident of the definition
// they relocate.
func relosByDefIdent(resolved []*resolvedRelo) map[*ast.Ident]*resolvedRelo {
	m := make(map[*ast.Ident]*resolvedRelo, len(resolved))
	for _, rr := range resolved {
		if rr.DefIdent != nil {
			m[rr.DefIdent.Ident] = rr
		}
	}
	return m
}

// useFinalDir returns the directory the code holding use id lives in
// after the run, and whether the run moves that code. The code is the
// top-level function, or the spec of a declaration group, around id.
// The directory is "" when the run removes the code.
func useFinalDir(byDef map[*ast.Ident]*resolvedRelo, id *mast.Ident) (string, bool) {
	for _, def := range enclosingDefIdents(id.File.Syntax, id.Ident.Pos()) {
		if rr := byDef[def]; rr != nil {
			if isRemoval(rr) {
				return "", true
			}
			return rr.TargetDir, rr.isCrossFileMove()
		}
	}
	return filepath.Dir(id.File.Path), false
}

// enclosingDefIdents returns the names declared by the top-level
// function, or the spec of a declaration group, that contains pos.
func enclosingDefIdents(file *ast.File, pos token.Pos) []*ast.Ident {
	for _, decl := range file.Decls {
		if pos < decl.Pos() || pos >= decl.End() {
			continue
		}
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			return topLevelDefIdents(decl)
		}
		for _, spec := range gd.Specs {
			if pos >= spec.Pos() && pos < spec.End() {
				return topLevelDefIdents(&ast.GenDecl{Tok: gd.Tok, Specs: []ast.Spec{spec}})
			}
		}
		return nil
	}
	return nil
}

// checkMoveIntoMovedFile rejects moving a declaration into a file that
// a file move in the same run takes away. The declaration would land
// in a file that no longer has its package clause.
func checkMoveIntoMovedFile(resolved []*resolvedRelo, fmInfos []*fileMoveInfo) error {
	for _, info := range fmInfos {
		for _, rr := range resolved {
			if rr.FromFileMove == nil && rr.isCrossFileMove() && rr.TargetFile == info.move.From {
				return fmt.Errorf("cannot move %q into %q: that file moves to %q in the same run; target %q instead",
					rr.Group.Name, filepath.Base(info.move.From), filepath.Base(info.move.To), filepath.Base(info.move.To))
			}
		}
	}
	return nil
}
