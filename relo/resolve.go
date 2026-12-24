package relo

import (
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/loov/gorelo/internal/buildtags"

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
func (cc *compileCtx) resolve(relos []Relo) ([]*resolvedRelo, error) {
	ix, plan := cc.ix, cc.plan
	// Phase 0: validate each relo.
	seen := make(map[definition]*resolvedRelo)
	var resolved []*resolvedRelo
	renames := make(map[*mast.Group]string)
	sameModule := make(map[[2]string]bool)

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

		// An interface method has no declaration of its own; it can
		// only be renamed. A file move carries it along with its
		// interface, so the destination it inherits is dropped.
		if isInterfaceMethod(grp, defIdent) {
			switch {
			case r.Detach:
				return nil, fmt.Errorf("cannot detach interface method %q; only renaming is supported", grp.Name)
			case r.MoveTo != "" && !cc.fileMoveSourcePaths[defIdent.File.Path]:
				return nil, fmt.Errorf("cannot move interface method %q; move its interface instead", grp.Name)
			}
			r.MoveTo = ""
		}

		// Validate detach/attach.
		if r.Detach && grp.Kind != mast.ObjectMethod {
			return nil, fmt.Errorf("detaching with \"=!\" needs a method, but %q is a %v", grp.Name, grp.Kind)
		}
		if r.MethodOf != "" && grp.Kind != mast.ObjectFunc {
			return nil, fmt.Errorf("attaching with \"=Type.Method\" needs a function, but %q is a %v", grp.Name, grp.Kind)
		}

		// Validate rename target is a valid Go identifier.
		if r.Rename != "" && (!token.IsIdentifier(r.Rename) || r.Rename == "_") {
			return nil, fmt.Errorf("rename target %q is not a valid Go identifier", r.Rename)
		}

		sk := definition{grp, defIdent.File}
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
			if e := existing.Relo; e.MethodOf != r.MethodOf || e.Detach != r.Detach || e.Remove != r.Remove {
				return nil, fmt.Errorf("conflicting relos for %q: they disagree on attach, detach or remove", grp.Name)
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
			// Every relo of a move between two directories asks the
			// same question, and the answer walks the file system.
			dirs := [2]string{rr.SourceDir, rr.TargetDir}
			if !sameModule[dirs] {
				if err := checkSameModule(rr.File.Path, rr.TargetFile); err != nil {
					return nil, err
				}
				sameModule[dirs] = true
			}
			// The directory's own package owns its non-test files, so
			// isCrossPackageMove would miss this package change.
			if name := rr.File.Syntax.Name.Name; rr.SourceDir == rr.TargetDir && !isTestFile(rr.TargetFile) && !isRemoval(rr) && cc.otherPackage(name, rr.SourceDir) {
				return nil, fmt.Errorf("cannot move %q from package %s into non-test file %q", grp.Name, name, rr.TargetFile)
			}
		}

		// Warn when the plan turns a declaration into
		// or out of a func init, or func main of a main package.
		verb := "renaming"
		if isRemoval(rr) {
			verb = "removing"
		} else if rr.isCrossPackageMove() {
			verb = "moving"
		} else if r.Detach {
			verb = "detaching"
		} else if r.MethodOf != "" {
			verb = "attaching"
		}
		wasFunc, isFunc := grp.Kind == mast.ObjectFunc, rr.targetKind() == mast.ObjectFunc && !isRemoval(rr)
		if wasFunc && grp.Name == "init" && !(isFunc && rr.TargetName == "init") {
			plan.Warnings.Addf("%s init function loses automatic execution semantics", verb)
		}
		if !(wasFunc && grp.Name == "init") && isFunc && rr.TargetName == "init" {
			plan.Warnings.Addf("%s %q to init gains automatic execution semantics", verb, grp.Name)
		}
		wasMain := wasFunc && grp.Name == "main" && rr.File != nil && rr.File.Syntax.Name.Name == "main"
		isMain := isFunc && rr.TargetName == "main"
		if isMain {
			pkg := cc.targetPkgName(rr)
			if pkg == "" {
				pkg = guessPackageName(rr.TargetDir)
			}
			isMain = pkg == "main"
		}
		if wasMain && !isMain {
			plan.Warnings.Addf("%s main function in main package loses entry-point semantics", verb)
		}
		if !wasMain && isMain {
			plan.Warnings.Addf("%s %q to main in main package gains entry-point semantics", verb, grp.Name)
		}

		seen[sk] = rr
		resolved = append(resolved, rr)
	}

	tagFileMoves(resolved, cc.fmInfos)
	resolved, err := synthesize(ix, resolved, seen, plan)
	if err != nil {
		return nil, err
	}

	// References across packages are qualified by import path, so a
	// move between directories needs one for both ends.
	for _, rr := range resolved {
		if !rr.isCrossPackageMove() {
			continue
		}
		for _, dir := range []string{rr.SourceDir, rr.TargetDir} {
			if cc.cachedImportPath(dir) == "" {
				return nil, fmt.Errorf("cannot determine import path for %s (no go.mod?)", dir)
			}
		}
	}

	// Include synthesized methods when propagating each group's final name.
	for _, rr := range resolved {
		if rr.TargetName != rr.Group.Name && renames[rr.Group] == "" {
			renames[rr.Group] = rr.TargetName
		}
	}
	for _, rr := range resolved {
		if name := renames[rr.Group]; name != "" {
			rr.TargetName = name
		} else {
			renames[rr.Group] = rr.Group.Name
		}
	}
	cc.targetNames, cc.byDef = renames, seen
	return resolved, nil
}

// Only the name is shared across variants. Each definition can move independently.
type definition struct {
	group *mast.Group
	file  *mast.File
}

// synthesize adds methods for moved types and generates warnings.
func synthesize(ix *mast.Index, resolved []*resolvedRelo, seen map[definition]*resolvedRelo, plan *Plan) ([]*resolvedRelo, error) {
	movedTypes := make(map[string]*mast.Group)
	movedPkgs := make(map[string]bool)
	for _, rr := range resolved {
		key := rr.Group.Pkg + "." + rr.Group.Name
		if rr.Group.Kind == mast.ObjectTypeName {
			movedTypes[key] = rr.Group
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
				typ := movedTypes[pkg.Path+"."+recvType]
				if typ == nil {
					continue
				}
				// A shared method must not follow an arbitrary variant.
				variant := variantDef(typ, file)
				typeRelo := seen[definition{typ, variant}]
				if variant == nil {
					typeRelo = sharedRelocation(typ, seen, nil)
				}
				if typeRelo == nil || !typeRelo.isCrossFileMove() || (typeRelo.FromFileMove != nil && !typeRelo.isCrossPackageMove()) {
					continue
				}

				// Find the group for this method's name ident.
				grp := ix.Group(fd.Name)
				if grp == nil {
					continue
				}
				// An explicit rename of the method follows the type;
				// any other explicit relo for it stands.
				sk := definition{grp, file}
				existing := seen[sk]
				if existing != nil && (existing.isCrossFileMove() || existing.Relo.Detach || existing.Relo.MethodOf != "") {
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
				if typeRelo.File != nil && file.BuildTag != typeRelo.File.BuildTag && !isRemoval(typeRelo) {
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
						plan.Warnings.addAtf(typeRelo, ix,
							"method %q is declared in test file %q and moves into non-test file %q",
							recvType+"."+grp.Name, filepath.Base(file.Path), filepath.Base(targetFile))
					} else {
						targetFile = strings.TrimSuffix(targetFile, ".go") + "_test.go"
					}
				}

				if existing != nil {
					if isRemoval(typeRelo) && existing.Relo.Rename != "" {
						return nil, fmt.Errorf("cannot rename %s.%s: receiver type is removed", recvType, grp.Name)
					}
					existing.TargetFile = targetFile
					existing.Relo.MoveTo = targetFile
					initResolvedDirs(existing)
					continue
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
						if !token.IsExported(targetName) {
							return nil, fmt.Errorf("cannot export method %q, which moves to another package with its type, because its name has no upper-case form; rename it with a rule",
								recvType+"."+grp.Name)
						}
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
				if rename != "" {
					plan.Warnings.addAtf(rr, ix, "automatically exporting method %q as %q", recvType+"."+grp.Name, rename)
				}
				seen[sk] = rr
				resolved = append(resolved, rr)
			}
		}
	}

	// Warnings.
	for _, key := range sortedKeys(movedTypes) {
		typ := movedTypes[key]
		// Only a move to another package leaves the constructor
		// behind; FindDefs falls back to methods, which are not
		// constructors.
		ctorName := "New" + typ.Name
		defs := ix.FindDefs(ctorName, typ.Pkg)
		if len(defs) == 0 || defs[0].Recv != "" {
			continue
		}
		ctor := ix.Group(defs[0].Ident)
		if ctor == nil {
			continue
		}
		for _, id := range typ.Idents {
			rr := seen[definition{typ, id.File}]
			if id.Kind != mast.IdentDef || rr == nil || !rr.isCrossPackageMove() {
				continue
			}
			leftBehind := slices.ContainsFunc(ctor.Idents, func(def *mast.Ident) bool {
				if def.Kind != mast.IdentDef || !buildtags.Overlap(id.File.BuildTag, def.File.BuildTag) {
					return false
				}
				move := seen[definition{ctor, def.File}]
				return move == nil || (!isRemoval(move) && move.TargetDir != rr.TargetDir)
			})
			if leftBehind {
				plan.Warnings.addAtf(rr, ix, "constructor %q exists but is not being moved with type %q", ctorName, typ.Name)
				break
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
			plan.Warnings.addAtf(rr, ix,
				"method %q is being moved but type %q is not",
				recvType+"."+rr.Group.Name, recvType)
		}
	}

	return resolved, nil
}

// isInterfaceMethod reports whether def declares a method in an
// interface type rather than in a FuncDecl.
func isInterfaceMethod(grp *mast.Group, def *mast.Ident) bool {
	if grp.Kind != mast.ObjectMethod || def.File == nil {
		return false
	}
	for _, decl := range def.File.Syntax.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name == def.Ident {
			return false
		}
	}
	return true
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
		if buildtags.Overlap(id.File.BuildTag, file.BuildTag) {
			ambiguous = ambiguous || match != nil
			match = id.File
		}
	}
	if ambiguous {
		return nil
	}
	return match
}

// relocationFor returns the move visible at a use. A shared use can only
// change packages if all possible definitions agree on the destination.
func (cc *compileCtx) relocationFor(grp *mast.Group, file *mast.File) *resolvedRelo {
	if cc.targetNames[grp] == "" {
		return nil
	}
	if def := variantDef(grp, file); def != nil {
		return cc.byDef[definition{grp, def}]
	}
	shared := sharedRelocation(grp, cc.byDef, cc.hasStub)
	if shared != nil && isRemoval(shared) {
		return nil
	}
	return shared
}

// sharedRelocation follows a move only when all definitions agree.
// Callers use stubs to decide whether to rewrite references. Methods
// follow their receiver even when some variants leave stubs behind.
func sharedRelocation(grp *mast.Group, byDef map[definition]*resolvedRelo, hasStub func(*resolvedRelo) bool) *resolvedRelo {
	var shared *resolvedRelo
	for _, id := range grp.Idents {
		if id.Kind != mast.IdentDef || id.File == nil {
			continue
		}
		rr := byDef[definition{grp, id.File}]
		if rr == nil {
			return nil
		}
		if shared != nil && (isRemoval(shared) != isRemoval(rr) || shared.TargetDir != rr.TargetDir ||
			shared.targetKind() != rr.targetKind() || hasStub != nil && hasStub(shared) != hasStub(rr)) {
			return nil
		}
		shared = rr
	}
	return shared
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
	// The destination may be new. Start at its nearest existing
	// ancestor so a symlink cannot hide a move outside the module.
	for {
		physical, err := filepath.EvalSymlinks(dir)
		if err == nil {
			dir = physical
			break
		}
		parent := filepath.Dir(dir)
		if !os.IsNotExist(err) || parent == dir {
			return ""
		}
		dir = parent
	}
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
