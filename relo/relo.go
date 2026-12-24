package relo

import (
	"fmt"
	"go/ast"
	"path/filepath"
	"strings"

	ed "github.com/loov/gorelo/edit"
	"github.com/loov/gorelo/mast"
)

// Relo describes a single relocation or rename instruction.
type Relo struct {
	Ident    *ast.Ident // must be tracked by Index.Group(); a use stands for its group's first definition
	MoveTo   string     // target file path, relative to the working directory unless absolute; empty = same file (rename only)
	Rename   string     // new name; empty = keep original
	Detach   bool       // convert method to standalone function
	MethodOf string     // convert function to method on this type
	Remove   bool       // delete the declaration; refused while references remain
}

// FileMove describes a whole-file relocation. Every top-level declaration in
// From is transferred to To, preserving source ordering and file-level
// comments. Cross-package moves additionally rewrite references in consumer
// files via the standard relo machinery.
type FileMove struct {
	From string // source file path (as known to the mast.Index)
	To   string // destination file path
}

// Plan is the result of Compile: a set of file edits that implement the relos.
type Plan struct {
	Edits    []FileEdit
	Warnings Warnings
}

// FileEdit describes a change to a single file.
type FileEdit struct {
	Path     string
	IsNew    bool
	IsDelete bool
	Content  string

	origins []declOrigin // declaration origins for matching pre-existing errors in Verify
	orig    []byte       // content the edit was computed from; Apply refuses a file that differs
}

// Options controls optional behaviors of Compile.
type Options struct {
	Stubs bool // generate //go:fix inline alias stubs

	// NoVerify skips type-checking the edited packages and their
	// importers before Compile returns the plan.
	NoVerify bool
}

func (o *Options) stubsEnabled() bool { return o != nil && o.Stubs }

// compileCtx holds the shared pipeline state threaded through every
// phase of a Compile run. Each field is populated progressively as
// phases execute.
type compileCtx struct {
	finalDecls          map[[2]string]map[string][]finalDecl // immutable after resolution
	ix                  *mast.Index
	opts                *Options
	plan                *Plan
	fmInfos             []*fileMoveInfo
	fileMoveSourcePaths map[string]bool

	resolved    []*resolvedRelo
	spans       map[*resolvedRelo]*span
	edits       *ed.Plan
	imports     *importSet
	localNames  map[*ast.Ident]string
	targetNames map[*mast.Group]string
	movedSpans  movedSpanIndex
	byDef       map[definition]*resolvedRelo

	// consumerRefs holds the consumer idents whose references
	// computeConsumerEdits redirected to the moved symbol's new
	// package (by qualifying them or because they became local).
	consumerRefs map[*ast.Ident]bool

	// Caches populated lazily or once and reused across phases.
	importPathCache map[string]string          // dir → import path
	pkgByDir        map[string]*mast.Package   // dir → non-test package
	byTarget        map[string][]*resolvedRelo // target file → relos
	bySource        map[string][]*resolvedRelo // source file → relos
}

func checkDestination(path string) error {
	if path == "" {
		return nil
	}
	base := filepath.Base(path)
	if !strings.HasSuffix(base, ".go") {
		return fmt.Errorf("destination %q is not a .go file", path)
	}
	if strings.HasPrefix(base, "_") || strings.HasPrefix(base, ".") {
		return fmt.Errorf("destination %q is ignored by Go", path)
	}
	return nil
}

// Compile builds a Plan from a set of Relo and FileMove instructions against
// a mast.Index.
func Compile(ix *mast.Index, relos []Relo, fileMoves []FileMove, opts *Options) (*Plan, error) {
	if opts == nil {
		opts = &Options{}
	}

	cc := &compileCtx{
		ix:              ix,
		opts:            opts,
		plan:            &Plan{},
		importPathCache: make(map[string]string),
		pkgByDir:        buildPkgByDir(ix),
	}

	// Validate user destinations before removals acquire a private sink.
	for _, r := range relos {
		if err := checkDestination(r.MoveTo); err != nil {
			return nil, err
		}
	}
	for _, m := range fileMoves {
		if err := checkDestination(m.To); err != nil {
			return nil, err
		}
	}

	// Expand file moves into per-decl relos and collect the moves for the
	// whole-file assembly pass. userRelos gets mutated so that explicit
	// renames or attaches targeting idents inside a moved file inherit the
	// file-move destination.
	userRelos, locals, err := splitLocalRelos(ix, relos)
	if err != nil {
		return nil, err
	}
	cc.localNames = make(map[*ast.Ident]string)
	for _, r := range locals {
		for _, id := range ix.Group(r.Ident).Idents {
			cc.localNames[id.Ident] = r.Rename
		}
	}
	if err := prepareRemovals(ix, userRelos); err != nil {
		return nil, err
	}
	expanded, fmInfos, err := expandFileMoves(ix, fileMoves, userRelos)
	if err != nil {
		return nil, err
	}
	cc.fmInfos = fmInfos
	cc.fileMoveSourcePaths = collectFileMoveSourcePaths(fmInfos)
	relos = append(userRelos, expanded...)

	// Phase 0-1: validate, deduplicate, synthesize.
	resolved, err := cc.resolve(relos)
	if err != nil {
		return nil, err
	}
	if len(resolved) == 0 && len(locals) == 0 && len(fmInfos) == 0 {
		return cc.plan, nil
	}
	cc.resolved = resolved

	// Post-resolution validators (see validate.go).
	if err := checkMixedBuiltinUses(cc); err != nil {
		return nil, err
	}
	if err := checkUnexportedCrossPkg(cc); err != nil {
		return nil, err
	}
	if err := checkUnexportedDetach(cc); err != nil {
		return nil, err
	}
	if err := checkMoveIntoMovedFile(cc.resolved, cc.fmInfos); err != nil {
		return nil, err
	}

	// Phase 2-3: compute spans with block semantics.
	spans, err := computeSpans(cc)
	if err != nil {
		return nil, err
	}
	cc.spans = spans
	cc.movedSpans = buildMovedSpanIndex(cc.resolved, cc.spans)
	if err := checkRemovals(cc); err != nil {
		return nil, err
	}

	// Phase 4-5: check build constraints and detect conflicts.
	if err := checkConstraints(cc); err != nil {
		return nil, err
	}
	if err := detectConflicts(cc); err != nil {
		return nil, err
	}

	// Phase 6: compute rename edits into the shared edit.Plan.
	cc.edits = &ed.Plan{RejectNestedEdits: true}
	computeRenames(cc)
	if err := computeLocalRenames(cc, locals); err != nil {
		return nil, err
	}

	// Phase 7: import changes accumulate into cc.imports.
	cc.imports = &importSet{byFile: make(map[string]*importChange)}
	reserveMovedNames(cc)
	if err := warnNontransferableImports(cc); err != nil {
		return nil, err
	}

	// Phase 7a: compute detach/attach structural edits.
	if err := computeDetachEdits(cc); err != nil {
		return nil, err
	}

	// Phase 7b: compute consumer qualifier edits (rewrite files that import moved symbols).
	computeConsumerEdits(cc)

	// Phase 7c: rewrite qualifiers inside all cross-file-moved spans
	// (both per-decl extractions and file moves share one loop).
	rewriteAllCrossFileQualifiers(cc)

	// Phase 7d: emit Move primitives — per-span for per-decl
	// extractions, per-file for whole-file moves.
	emitCrossFileExtraction(cc)
	emitFileMoveEdits(cc)

	// Phase 8: assemble file edits.
	if err := assemble(cc); err != nil {
		return nil, err
	}
	dropRemovedFiles(cc.plan)
	if err := checkImportCycles(cc); err != nil {
		return nil, err
	}
	recordOrigins(cc)
	if !opts.NoVerify {
		if err := Verify(ix, cc.plan); err != nil {
			return nil, err
		}
	}

	return cc.plan, nil
}

// reserveMovedNames reserves the identifiers of every cross-file moved
// span in its target file before any import is registered there, so
// that no import alias is chosen that the moved code would shadow.
func reserveMovedNames(cc *compileCtx) {
	for _, rr := range cc.resolved {
		if !rr.isCrossFileMove() || rr.File == nil {
			continue
		}
		s := cc.spans[rr]
		if s == nil {
			continue
		}
		tf := cc.ix.Fset.File(rr.File.Syntax.Pos())
		reserveSpanNames(cc.imports, cc.ix, rr.TargetFile, rr.File.Syntax, tf.Pos(s.Start), tf.Pos(s.End))
	}
}

// qualifyEdit describes how to qualify a reference to a group that is
// moving to a different directory than the observer.
type qualifyEdit struct {
	// LocalRef is true when observer and group end up in the same package —
	// any existing qualifier should be stripped and no import is needed.
	LocalRef bool
	// Qualifier is the package name the observer must use (empty when local).
	Qualifier string
	// ImportPath is the import the observer's file needs (empty when local).
	ImportPath string
}

// classifyRef determines how a reference to a group whose destination is
// groupDir should be qualified from the perspective of code in observerDir.
// Both directories must be absolute paths.
func (cc *compileCtx) classifyRef(groupDir, observerDir string) qualifyEdit {
	if groupDir == observerDir {
		return qualifyEdit{LocalRef: true}
	}
	return cc.qualifiedRef(groupDir)
}

// classifyRefFrom is classifyRef for code in the existing file f. An
// external test package (package x_test) or an ignored generator
// (package main) shares its directory with x but is a different
// package, so it always needs the qualifier.
func (cc *compileCtx) classifyRefFrom(groupDir string, f *mast.File) qualifyEdit {
	observerDir := filepath.Dir(f.Path)
	if groupDir == observerDir && cc.otherPackage(f.Syntax.Name.Name, observerDir) {
		return cc.qualifiedRef(groupDir)
	}
	return cc.classifyRef(groupDir, observerDir)
}

// otherPackage reports whether a file in dir with package clause name
// belongs to a package other than dir's own.
func (cc *compileCtx) otherPackage(name, dir string) bool {
	if strings.HasSuffix(name, "_test") {
		return true
	}
	pkg := cc.cachedPkgForDir(dir)
	return pkg != nil && pkg.Name != name
}

// qualifiedRef returns the qualifier and import needed to reference a
// group in groupDir from another package.
func (cc *compileCtx) qualifiedRef(groupDir string) qualifyEdit {
	impPath := cc.cachedImportPath(groupDir)
	return qualifyEdit{
		Qualifier:  cc.cachedPackageLocalName(groupDir),
		ImportPath: impPath,
	}
}

// cachedImportPath returns guessImportPath(dir) with memoization.
func (cc *compileCtx) cachedImportPath(dir string) string {
	if v, ok := cc.importPathCache[dir]; ok {
		return v
	}
	if cc.importPathCache == nil {
		cc.importPathCache = make(map[string]string)
	}
	v := guessImportPath(dir)
	cc.importPathCache[dir] = v
	return v
}

// cachedPkgForDir returns the non-test package in dir, or nil. Cached.
func (cc *compileCtx) cachedPkgForDir(dir string) *mast.Package {
	return cc.pkgByDir[dir]
}

// cachedPackageLocalName returns the package local name for dir, using
// cached lookups. resolve has already refused moves between directories
// without an import path, so the guess has one to work from.
func (cc *compileCtx) cachedPackageLocalName(dir string) string {
	if pkg := cc.cachedPkgForDir(dir); pkg != nil {
		return pkg.Name
	}
	return guessImportLocalName(cc.cachedImportPath(dir))
}

// initGroupByTargetSource populates byTarget and bySource once.
func (cc *compileCtx) initGroupByTargetSource() {
	if cc.byTarget != nil {
		return
	}
	cc.byTarget = groupByTarget(cc.resolved)
	cc.bySource = groupBySource(cc.resolved)
}

// Apply writes a Plan to disk.
func Apply(plan *Plan) error {
	return applyPlan(plan)
}
