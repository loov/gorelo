package relo

import (
	"cmp"
	"go/ast"
	"path/filepath"

	"github.com/loov/gorelo/internal/buildtags"
	"github.com/loov/gorelo/mast"
)

// finalOf returns the name, directory and kind that the definition of grp in
// file has after the run, and whether the run removes it. Checks that
// ask whether a name is free in a package after the plan should go
// through here rather than inferring it from moves or renames alone.
func (cc *compileCtx) finalOf(grp *mast.Group, file *mast.File) (name, dir string, kind mast.ObjectKind, removed bool) {
	if rr := cc.byDef[definition{grp, file}]; rr != nil {
		return rr.TargetName, rr.TargetDir, rr.targetKind(), isRemoval(rr)
	}
	return cmp.Or(cc.targetNames[grp], grp.Name), filepath.Dir(file.Path), grp.Kind, false
}

// holdsPackageName excludes members and the special init function.
func holdsPackageName(kind mast.ObjectKind, name string) bool {
	return !kind.TravelsWithType() && !(kind == mast.ObjectFunc && name == "init")
}

// finalPackageDecls returns, for each top-level declaration of a file in
// dir whose package clause is pkgName, the def idents that still hold
// their name in dir after the run, keyed by that final name. Definitions
// the run moves, renames or removes are reported under their final name
// only when they stay in dir, so a vacated name is free.
func (cc *compileCtx) finalPackageDecls(dir, pkgName string) map[string][]finalDecl {
	if cc.finalDecls == nil {
		cc.finalDecls = make(map[[2]string]map[string][]finalDecl)
	}
	key := [2]string{dir, pkgName}
	if decls := cc.finalDecls[key]; decls != nil {
		return decls
	}
	out := make(map[string][]finalDecl)
	cc.finalDecls[key] = out
	for _, path := range sortedKeys(cc.ix.FilesByPath) {
		f := cc.ix.FilesByPath[path]
		if filepath.Dir(path) != dir || f.Syntax.Name.Name != pkgName {
			continue
		}
		for _, decl := range f.Syntax.Decls {
			for _, id := range topLevelDefIdents(decl) {
				if id.Name == "_" {
					continue
				}
				// A redeclared name has no group; it stays as it is.
				name := id.Name
				grp := cc.ix.Group(id)
				if grp != nil {
					var finalDir string
					var kind mast.ObjectKind
					var removed bool
					name, finalDir, kind, removed = cc.finalOf(grp, f)
					if removed || finalDir != dir || !holdsPackageName(kind, name) {
						continue
					}
				} else if fd, ok := decl.(*ast.FuncDecl); ok && (fd.Recv != nil || name == "init") {
					continue
				}
				out[name] = append(out[name], finalDecl{grp, f, decl})
			}
		}
	}
	return out
}

// finalDecl is a declaration that holds a name in its package after the run.
type finalDecl struct {
	group *mast.Group
	file  *mast.File
	decl  ast.Decl
}

// targetPkgName returns the package clause of the file rr moves into,
// or "" when its directory has no package yet.
func (cc *compileCtx) targetPkgName(rr *resolvedRelo) string {
	if rr.FromFileMove != nil {
		return fileMovePackageName(cc, rr.TargetDir, rr.File)
	}
	if f := cc.ix.FilesByPath[rr.TargetFile]; f != nil {
		return f.Syntax.Name.Name
	}
	if rr.File != nil && rr.SourceDir == rr.TargetDir {
		return rr.File.Syntax.Name.Name
	}
	if pkg := cc.cachedPkgForDir(rr.TargetDir); pkg != nil {
		return pkg.Name
	}
	return ""
}

// finalPackageDecl finds a declaration that can coexist with a reference
// carrying tag. A nil result covers names freed by the same plan.
func (cc *compileCtx) finalPackageDecl(dir, pkgName, name, tag string) *finalDecl {
	for _, d := range cc.finalPackageDecls(dir, pkgName)[name] {
		if buildtags.Overlap(d.file.BuildTag, tag) {
			return &d
		}
	}
	return nil
}

// enclosingPackage follows the declaration that holds id, including
// fields that move with their type. A zero key means the code is removed.
func (cc *compileCtx) enclosingPackage(id *mast.Ident) [2]string {
	for _, def := range enclosingDefIdents(id.File.Syntax, id.Ident.Pos()) {
		if rr := cc.byDef[definition{cc.ix.Group(def), id.File}]; rr != nil {
			if isRemoval(rr) {
				return [2]string{}
			}
			return [2]string{rr.TargetDir, cc.targetPkgName(rr)}
		}
	}
	return [2]string{filepath.Dir(id.File.Path), id.File.Syntax.Name.Name}
}

// receiverOwner identifies the actual receiver even when an attachment
// moves across packages or a method was declared through an alias.
func (cc *compileCtx) receiverOwner(rr *resolvedRelo, fd *ast.FuncDecl) *mast.Group {
	if rr.Relo.MethodOf == "" {
		return cc.ix.ReceiverGroup(fd)
	}
	if fd.Type.Params == nil || len(fd.Type.Params.List) == 0 {
		return nil
	}
	id := embeddedTypeIdent(ast.Unparen(fd.Type.Params.List[0].Type))
	seen := map[*ast.Ident]bool{}
	for id != nil && !seen[id] {
		seen[id] = true
		ts := typeSpecFor(cc.ix, id)
		if ts == nil || !ts.Assign.IsValid() {
			return cc.ix.Group(id)
		}
		id = embeddedTypeIdent(ast.Unparen(ts.Type))
	}
	return nil
}
