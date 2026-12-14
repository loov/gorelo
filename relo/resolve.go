package relo

import (
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/loov/gorelo/mast"
)

// resolvedRelo is a validated and enriched relo.
type resolvedRelo struct {
	Relo         Relo
	Group        *mast.Group
	DefIdent     *mast.Ident
	File         *mast.File
	TargetFile   string
	TargetName   string
	Synthesized  bool
	FromFileMove *fileMoveInfo // non-nil when this relo was synthesised from a whole-file move

	SourceDir string // filepath.Dir(File.Path), empty when File is nil
	TargetDir string // filepath.Dir(TargetFile)

	Decl ast.Decl // enclosing declaration, populated by computeSpans
}

// targetKind accounts for attach and detach without changing the source index.
func (rr *resolvedRelo) targetKind() mast.ObjectKind {
	if rr.Relo.Detach {
		return mast.ObjectFunc
	}
	if rr.Relo.MethodOf != "" {
		return mast.ObjectMethod
	}
	return rr.Group.Kind
}

// initResolvedDirs computes and caches SourceDir and TargetDir.
func initResolvedDirs(rr *resolvedRelo) {
	if rr.File != nil {
		rr.SourceDir = filepath.Dir(rr.File.Path)
	}
	if rr.TargetFile != "" {
		rr.TargetDir = filepath.Dir(rr.TargetFile)
	}
}

// enclosingDecl returns the cached Decl, falling back to a lookup when
// Decl has not been populated (e.g. in unit tests that skip computeSpans).
func (rr *resolvedRelo) enclosingDecl() ast.Decl {
	if rr.Decl != nil {
		return rr.Decl
	}
	if rr.File != nil && rr.DefIdent != nil {
		rr.Decl = findEnclosingDecl(rr.File.Syntax, rr.DefIdent.Ident)
	}
	return rr.Decl
}

func (rr *resolvedRelo) isCrossFileMove() bool {
	return rr.File != nil && rr.TargetFile != rr.File.Path
}

func (rr *resolvedRelo) isCrossPackageMove() bool {
	return rr.File != nil && rr.SourceDir != rr.TargetDir
}

// resolve validates, deduplicates, and synthesizes relos (phases 0-1).
//
// Phase 0 runs PRE-RESOLUTION validation per relo: kind compatibility,
// rename-target identifier validity, dedup. Checks that depend on the
// full resolved set (e.g. unexported cross-package moves riding along
// with a file move) live in validate.go and run after resolve returns.
func resolve(ix *mast.Index, relos []Relo, fmInfos []*fileMoveInfo, plan *Plan) ([]*resolvedRelo, error) {
	// Phase 0: validate each relo.
	seen := make(map[seenKey]*resolvedRelo)
	var resolved []*resolvedRelo
	renames := make(map[*mast.Group]string)

	for _, r := range relos {
		if r.Ident == nil {
			return nil, fmt.Errorf("relo has nil Ident")
		}
		grp := ix.Group(r.Ident)
		if grp == nil {
			return nil, fmt.Errorf("ident %q at %v is not tracked by the index", r.Ident.Name, r.Ident.Pos())
		}

		// Find the Def ident. Prefer the one matching r.Ident by
		// pointer identity (the user provided the def itself); fall
		// back to the group's first def.
		defIdent := grp.FindIdent(r.Ident, mast.IdentDef)
		if defIdent == nil {
			defIdent = grp.DefIdent()
		}
		if defIdent == nil {
			return nil, fmt.Errorf("no definition found for ident %q", r.Ident.Name)
		}

		// Validate kind.
		switch grp.Kind {
		case mast.ObjectTypeName, mast.ObjectFunc, mast.ObjectMethod, mast.ObjectConst, mast.ObjectVar:
			// OK for both MoveTo and Rename.
		case mast.ObjectField:
			if r.MoveTo != "" {
				return nil, fmt.Errorf("field %q cannot be moved, only renamed", grp.Name)
			}
		case mast.ObjectLabel, mast.ObjectPackageName, mast.ObjectUnknown:
			return nil, fmt.Errorf("cannot relocate %q (kind %v)", grp.Name, grp.Kind)
		}

		// Validate detach/attach.
		if r.Detach && grp.Kind != mast.ObjectMethod {
			return nil, fmt.Errorf("detaching with \"=!\" needs a method, but %q is a %v", grp.Name, grp.Kind)
		}
		if r.MethodOf != "" && grp.Kind != mast.ObjectFunc {
			return nil, fmt.Errorf("attaching with \"=Type.Method\" needs a function, but %q is a %v", grp.Name, grp.Kind)
		}

		// Validate rename target is a valid Go identifier.
		if r.Rename != "" && !token.IsIdentifier(r.Rename) {
			return nil, fmt.Errorf("rename target %q is not a valid Go identifier", r.Rename)
		}

		// Compute the seen key. Normally we deduplicate by group alone,
		// but when the definition comes from a build-constrained file, we
		// include the file path so that same-name declarations from
		// non-overlapping build tags can coexist.
		sk := seenKey{Group: grp}
		if defIdent.File != nil && defIdent.File.BuildTag != "" {
			sk.File = defIdent.File.Path
		}

		// Deduplicate by group (+ optional file).
		if existing, ok := seen[sk]; ok {
			// Two explicit relos for the same key: error if they conflict.
			// Normalize newTarget the same way TargetFile is set below
			// (filepath.Abs) so the comparison works on all platforms.
			newTarget := absMoveTo(r.MoveTo)
			if newTarget == "" && defIdent.File != nil {
				newTarget = defIdent.File.Path
			}
			newName := r.Rename
			if newName == "" {
				newName = grp.Name
			}
			if existing.TargetFile != newTarget || existing.TargetName != newName {
				return nil, fmt.Errorf("conflicting relos for %q: (%q, %q) vs (%q, %q)",
					grp.Name, existing.TargetFile, existing.TargetName, newTarget, newName)
			}
			// Identical — silently deduplicate.
			continue
		}

		// Destinations are per file, but a rename applies to the whole group.
		if r.Rename != "" {
			if prev := renames[grp]; prev != "" && prev != r.Rename {
				return nil, fmt.Errorf("conflicting renames for %q: %q and %q", grp.Name, prev, r.Rename)
			}
			renames[grp] = r.Rename
		}

		rr := &resolvedRelo{
			Relo:       r,
			Group:      grp,
			DefIdent:   defIdent,
			File:       defIdent.File,
			TargetFile: absMoveTo(r.MoveTo),
			TargetName: grp.Name,
		}
		if r.Rename != "" {
			rr.TargetName = r.Rename
		}
		if rr.TargetFile == "" && rr.File != nil {
			// Rename-only: keep the file's own spelling so it never
			// looks like a move to a differently-spelled path.
			rr.TargetFile = rr.File.Path
		}
		initResolvedDirs(rr)
		if r.MoveTo != "" && rr.File != nil {
			if err := checkSameModule(rr.File.Path, rr.TargetFile); err != nil {
				return nil, err
			}
		}

		// Warn about init/main rename semantics.
		if r.Rename != "" && rr.targetKind() == mast.ObjectFunc {
			if grp.Name == "init" && r.Rename != "init" {
				plan.Warnings.Addf("renaming init function loses automatic execution semantics")
			}
			if grp.Name != "init" && r.Rename == "init" {
				plan.Warnings.Addf("renaming %q to init gains automatic execution semantics", grp.Name)
			}
			if defIdent.File != nil && defIdent.File.Pkg != nil && defIdent.File.Pkg.Name == "main" {
				if grp.Name == "main" && r.Rename != "main" {
					plan.Warnings.Addf("renaming main function in main package loses entry-point semantics")
				}
				if grp.Name != "main" && r.Rename == "main" {
					plan.Warnings.Addf("renaming %q to main in main package gains entry-point semantics", grp.Name)
				}
			}
		}

		seen[sk] = rr
		resolved = append(resolved, rr)
	}

	for _, rr := range resolved {
		if name := renames[rr.Group]; name != "" {
			rr.TargetName = name
		}
	}

	// Phase 1: synthesize additional relos.
	tagFileMoves(resolved, fmInfos)
	resolved = synthesize(ix, resolved, seen, plan)

	return resolved, nil
}

// seenKey is used by resolve and synthesize to deduplicate resolved relos.
// When File is empty, it matches any entry for the same Group. When File
// is set (for build-constrained definitions), entries from different files
// can coexist independently.
type seenKey struct {
	Group *mast.Group
	File  string
}

// synthesize adds methods for moved types and generates warnings.
func synthesize(ix *mast.Index, resolved []*resolvedRelo, seen map[seenKey]*resolvedRelo, plan *Plan) []*resolvedRelo {
	// Collect moved type names for method synthesis and warnings.
	movedTypes := make(map[string]*resolvedRelo) // "pkg.TypeName" -> relo
	movedNames := make(map[string]*resolvedRelo) // "pkg.Name" -> relo

	for _, rr := range resolved {
		key := rr.Group.Pkg + "." + rr.Group.Name
		movedNames[key] = rr
		if rr.Group.Kind == mast.ObjectTypeName {
			movedTypes[key] = rr
		}
	}

	// For each moved type, find and auto-add its methods.
	// Methods must be in the same package as the receiver type.
	movedPkgs := make(map[string]bool)
	for _, rr := range resolved {
		if rr.Group.Kind == mast.ObjectTypeName {
			movedPkgs[rr.Group.Pkg] = true
		}
	}
	for _, pkg := range ix.Pkgs {
		if !movedPkgs[pkg.Path] {
			continue
		}
		for _, file := range pkg.Files {
			for _, decl := range file.Syntax.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Recv == nil {
					continue
				}
				recvType := mast.ReceiverTypeName(fd.Recv)
				if recvType == "" {
					continue
				}
				typeKey := pkg.Path + "." + recvType
				typeRelo, ok := movedTypes[typeKey]
				if !ok || !typeRelo.isCrossFileMove() || (typeRelo.FromFileMove != nil && !typeRelo.isCrossPackageMove()) {
					continue
				}

				if isRemoval(typeRelo) {
					owner := variantDef(typeRelo.Group, file)
					if owner == nil {
						continue // checkRemovals rejects ambiguous remaining uses.
					}
					if owner != typeRelo.File {
						typeRelo = seen[seenKey{Group: typeRelo.Group, File: owner.Path}]
						if typeRelo == nil || !isRemoval(typeRelo) {
							continue
						}
					}
				}

				// Find the group for this method's name ident.
				grp := ix.Group(fd.Name)
				if grp == nil {
					continue
				}
				// Per-platform copies of a method share one group, so
				// a method from a build-constrained file is keyed by
				// that file as well.
				sk := seenKey{Group: grp}
				if file.BuildTag != "" {
					sk.File = file.Path
				}
				if _, already := seen[sk]; already {
					continue
				}

				defIdent := grp.FindIdent(fd.Name, mast.IdentDef)
				if defIdent == nil {
					continue
				}

				// A method whose file has a different build constraint
				// than the type's stays in that file when the type
				// remains in the package. Moving it into the type's
				// target file would drop the constraint. A
				// cross-package move puts it in a file of the same
				// name beside the target, which keeps the constraint.
				targetFile := typeRelo.TargetFile
				if typeRelo.File != nil && file.BuildTag != "" && file.BuildTag != typeRelo.File.BuildTag && !isRemoval(typeRelo) {
					if filepath.Dir(file.Path) == typeRelo.TargetDir {
						continue
					}
					targetFile = filepath.Join(typeRelo.TargetDir, filepath.Base(file.Path))
				}

				// Methods declared in a _test.go file stay there when the
				// type remains in the same package. A cross-package move
				// has to take them along, since methods must live in the
				// type's package. With no caller outside the type's own
				// methods they go to a _test.go file beside the target.
				// Otherwise tests left in the source package still call
				// them, which only works if they are in production code,
				// so they go to the target file with a warning.
				if isTestFile(file.Path) && !isTestFile(targetFile) && !isRemoval(typeRelo) {
					if filepath.Dir(file.Path) == typeRelo.TargetDir {
						continue
					}
					if methodHasExternalUses(grp, recvType) {
						plan.Warnings.AddAtf(typeRelo, ix,
							"method %q is declared in test file %q and moves into non-test file %q",
							recvType+"."+grp.Name, filepath.Base(file.Path), filepath.Base(targetFile))
					} else {
						targetFile = strings.TrimSuffix(targetFile, ".go") + "_test.go"
					}
				}

				// Auto-export unexported methods that have external callers
				// when moving cross-package. Methods only called from
				// sibling methods of the same type stay unexported.
				targetName := grp.Name
				var rename string
				if defIdent.File != nil && defIdent.File.Pkg != nil &&
					!isSamePackageDir(defIdent.File.Pkg, targetFile) {
					if !token.IsExported(grp.Name) &&
						methodHasExternalUses(grp, recvType) {
						runes := []rune(grp.Name)
						runes[0] = unicode.ToUpper(runes[0])
						targetName = string(runes)
						rename = targetName
					}
				}

				rr := &resolvedRelo{
					Relo: Relo{
						Ident:  fd.Name,
						MoveTo: targetFile,
						Rename: rename,
					},
					Group:       grp,
					DefIdent:    defIdent,
					File:        defIdent.File,
					TargetFile:  targetFile,
					TargetName:  targetName,
					Synthesized: true,
				}
				initResolvedDirs(rr)
				seen[sk] = rr
				resolved = append(resolved, rr)
			}
		}
	}

	// Warnings.
	for _, key := range sortedKeys(movedTypes) {
		typeRelo := movedTypes[key]
		ctorName := "New" + typeRelo.Group.Name
		ctorKey := typeRelo.Group.Pkg + "." + ctorName
		if _, moved := movedNames[ctorKey]; !moved {
			if ix.FindDef(ctorName, typeRelo.Group.Pkg) != nil {
				plan.Warnings.AddAtf(typeRelo, ix,
					"constructor %q exists but is not being moved with type %q",
					ctorName, typeRelo.Group.Name)
			}
		}
	}

	// Warn about orphaned methods.
	for _, rr := range resolved {
		if rr.targetKind() != mast.ObjectMethod || !rr.isCrossFileMove() || isRemoval(rr) {
			continue
		}
		// Find the receiver type name from the method's function decl.
		recvType := findMethodReceiverType(rr)
		if recvType == "" {
			continue
		}
		typeKey := rr.Group.Pkg + "." + recvType
		if _, ok := movedTypes[typeKey]; !ok {
			plan.Warnings.AddAtf(rr, ix,
				"method %q is being moved but type %q is not",
				recvType+"."+rr.Group.Name, recvType)
		}
	}

	return resolved
}

// findMethodReceiverType finds the receiver type name for a method relo
// by scanning the file's AST for the matching FuncDecl.
func findMethodReceiverType(rr *resolvedRelo) string {
	if rr.File == nil {
		return ""
	}
	for _, decl := range rr.File.Syntax.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Recv == nil {
			continue
		}
		if fd.Name == rr.DefIdent.Ident {
			return mast.ReceiverTypeName(fd.Recv)
		}
	}
	return ""
}

// methodHasExternalUses reports whether grp (a method on recvType) has any
// Use idents that are NOT inside another method of the same receiver type.
// If all uses are within sibling methods (which move together), returning
// false means the method does not need to be exported.
func methodHasExternalUses(grp *mast.Group, recvType string) bool {
	for _, id := range grp.Idents {
		if id.Kind != mast.IdentUse || id.File == nil {
			continue
		}
		enclosing := enclosingFuncDecl(id.File.Syntax, id.Ident.Pos())
		if enclosing == nil || enclosing.Recv == nil {
			return true
		}
		if mast.ReceiverTypeName(enclosing.Recv) != recvType {
			return true
		}
	}
	return false
}

// enclosingFuncDecl returns the FuncDecl containing the given token.Pos,
// or nil if none.
func enclosingFuncDecl(file *ast.File, pos token.Pos) *ast.FuncDecl {
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		if pos >= fd.Pos() && pos < fd.End() {
			return fd
		}
	}
	return nil
}

// buildResolvedGroups returns the set of all groups in the resolved set.
func buildResolvedGroups(resolved []*resolvedRelo) map[*mast.Group]bool {
	m := make(map[*mast.Group]bool, len(resolved))
	for _, rr := range resolved {
		m[rr.Group] = true
	}
	return m
}

// buildReloByGroup maps each group to its first resolvedRelo.
func buildReloByGroup(resolved []*resolvedRelo) map[*mast.Group]*resolvedRelo {
	m := make(map[*mast.Group]*resolvedRelo, len(resolved))
	for _, rr := range resolved {
		if _, ok := m[rr.Group]; !ok {
			m[rr.Group] = rr
		}
	}
	return m
}

// groupByTarget groups resolved relos by target file path.
func groupByTarget(resolved []*resolvedRelo) map[string][]*resolvedRelo {
	m := make(map[string][]*resolvedRelo)
	for _, rr := range resolved {
		m[rr.TargetFile] = append(m[rr.TargetFile], rr)
	}
	return m
}

// groupBySource groups resolved relos by source file path,
// skipping relos with no source file.
func groupBySource(resolved []*resolvedRelo) map[string][]*resolvedRelo {
	m := make(map[string][]*resolvedRelo)
	for _, rr := range resolved {
		if rr.File != nil {
			m[rr.File.Path] = append(m[rr.File.Path], rr)
		}
	}
	return m
}

// hasExternalUses reports whether grp has a Use ident outside the set of
// files being file-moved to targetDir. Uses in files that accompany the def
// to the same destination directory do not count as external.
func hasExternalUses(grp *mast.Group, targetDir string, fileMoveTargetDir map[string]string) bool {
	for _, id := range grp.Idents {
		if id.Kind != mast.IdentUse || id.File == nil {
			continue
		}
		if dir, ok := fileMoveTargetDir[id.File.Path]; ok && dir == targetDir {
			continue
		}
		return true
	}
	return false
}

// isSamePackageDir checks if targetFile is in the same directory as pkg.
func isSamePackageDir(pkg *mast.Package, targetFile string) bool {
	if len(pkg.Files) == 0 {
		return false
	}
	return filepath.Dir(pkg.Files[0].Path) == filepath.Dir(targetFile)
}

// absMoveTo normalizes an explicit MoveTo path; empty stays empty.
func absMoveTo(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// moduleRoot returns the directory holding the nearest go.mod at or above
// dir, or "" when there is none.
func moduleRoot(dir string) string {
	for {
		if mast.ReadModulePath(dir) != "" {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// checkSameModule returns an error when target does not belong to the
// module containing source. Moving code out of its module would write
// files outside the module root and leave references with no valid
// import path.
func checkSameModule(source, target string) error {
	srcRoot := moduleRoot(filepath.Dir(source))
	if srcRoot == "" {
		return nil
	}
	dstRoot := moduleRoot(filepath.Dir(target))
	if dstRoot == srcRoot {
		return nil
	}
	if dstRoot != "" {
		a, errA := os.Stat(srcRoot)
		b, errB := os.Stat(dstRoot)
		if errA == nil && errB == nil && os.SameFile(a, b) {
			return nil
		}
	}
	return fmt.Errorf("destination %q is outside the module rooted at %q", target, srcRoot)
}

// isTestFile reports whether path names a Go test file.
func isTestFile(path string) bool {
	return strings.HasSuffix(path, "_test.go")
}
