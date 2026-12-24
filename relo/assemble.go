package relo

import (
	"bytes"
	"cmp"
	"fmt"
	"go/ast"
	"go/format"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/loov/gorelo/mast"
)

// assembler holds assembly-specific state built on top of compileCtx.
type assembler struct {
	*compileCtx

	out map[string]FileEdit

	// moveSource maps each file-move target to its source path.
	moveSource map[string]string
}

// assemble builds the final FileEdit list (phase 8).
func assemble(cc *compileCtx) error {
	cc.initGroupByTargetSource()
	a := &assembler{
		compileCtx: cc,
		out:        make(map[string]FileEdit),
		moveSource: make(map[string]string, len(cc.fmInfos)),
	}
	for _, info := range cc.fmInfos {
		a.moveSource[info.move.To] = info.move.From
	}
	inputs, originals, err := a.gatherInputs()
	if err != nil {
		return err
	}

	outputs, err := a.edits.Apply(inputs)
	if err != nil {
		return fmt.Errorf("applying edits: %w", err)
	}

	return a.postProcess(outputs, originals)
}

func collectFileMoveSourcePaths(infos []*fileMoveInfo) map[string]bool {
	m := make(map[string]bool, len(infos))
	for _, info := range infos {
		m[info.move.From] = true
	}
	return m
}

// applyImportsPass adds importSet entries to each affected file's
// post-Apply content. It runs after the main assembly so it operates
// on the final layout produced by plan.Apply, and before
// removeUnusedImportsText so any imports it adds that turn out to be
// unused get pruned in the same run. Entries are pre-deduped and
// alias-resolved at addition time (see addImportEntryAt); addImports
// handles the actual insertion.
func (a *assembler) applyImportsPass() error {
	for _, filePath := range sortedKeys(a.imports.byFile) {
		ic := a.imports.byFile[filePath]
		if ic == nil || len(ic.Add) == 0 {
			continue
		}
		fe, ok := a.out[filePath]
		if !ok || fe.IsDelete {
			continue
		}
		sorted := slices.Clone(ic.Add)
		slices.SortStableFunc(sorted, func(x, y importEntry) int {
			return cmp.Or(strings.Compare(x.Path, y.Path), strings.Compare(x.Alias, y.Alias))
		})
		content, warnings, err := addImports(fe.Content, sorted)
		if err != nil {
			return fmt.Errorf("adding imports to %s: %w", filePath, err)
		}
		a.plan.Warnings.Add(warnings...)
		fe.Content = content
		a.out[filePath] = fe
	}
	return nil
}

// gatherInputs collects the byte contents for every file that
// plan.Apply must see: source files, target files (existing or new),
// and consumer files. New target files are pre-seeded with the
// package preamble so Move at offset -1 lands after it. File-move
// targets start empty (the whole-file Move populates them).
// originals holds the loaded content of files that already exist; it
// sets FileEdit.IsNew and lets Apply detect later changes on disk.
func (a *assembler) gatherInputs() (inputs, originals map[string][]byte, err error) {
	inputPaths := make(map[string]bool)
	for path := range a.bySource {
		inputPaths[path] = true
	}
	for path := range a.byTarget {
		inputPaths[path] = true
	}
	maps.Copy(inputPaths, planEditPaths(a.edits))

	inputs = make(map[string][]byte, len(inputPaths))
	originals = make(map[string][]byte, len(inputPaths))
	for path := range inputPaths {
		// File moves are create-only. Never adopt a destination that
		// appeared after expansion as an original we may overwrite.
		if _, ok := a.moveSource[path]; ok {
			continue
		}
		if f := a.ix.FilesByPath[path]; f != nil {
			inputs[path] = f.Src
			originals[path] = f.Src
			continue
		}
		if data, err := os.ReadFile(path); err == nil {
			inputs[path] = data
			originals[path] = data
			continue
		} else if !os.IsNotExist(err) {
			return nil, nil, err
		}
		// New target file — pre-seed with preamble so Move at offset -1
		// lands after it. File-move targets start empty because the
		// whole-file Move carries the complete content including the
		// package clause.
		if rrs, ok := a.byTarget[path]; ok {
			inputs[path] = []byte(buildTargetPreamble(a.compileCtx, rrs))
		}
	}
	return inputs, originals, nil
}

// postProcess converts plan.Apply outputs into FileEdits. For each
// output file it appends stubs, cleans up empty declaration blocks
// and blank-line runs, marks emptied source files for deletion, adds
// queued imports, removes unused imports, and materializes plan.Edits
// in path-sorted order.
func (a *assembler) postProcess(outputs, originals map[string][]byte) error {
	stubs := a.generateAllStubs()

	for _, path := range sortedKeys(outputs) {
		text := string(outputs[path])
		if stub, has := stubs[path]; has {
			text += stub
		}
		text = removeEmptyDeclBlocks(text)
		text = cleanBlankLines(text)
		if _, isSource := a.bySource[path]; isSource || a.fileMoveSourcePaths[path] {
			if sourceFileIsEmpty(text) {
				a.out[path] = FileEdit{Path: path, IsDelete: true, orig: originals[path]}
				continue
			}
		}
		orig, existed := originals[path]
		a.out[path] = FileEdit{Path: path, Content: text, IsNew: !existed, orig: orig}
	}

	if err := a.applyImportsPass(); err != nil {
		return err
	}

	for path, fe := range a.out {
		if fe.IsDelete {
			continue
		}
		fe.Content = removeUnusedImportsText(fe.Content, a.importPruning(path))
		fe.Content = a.gofmt(path, fe.Content)
		a.out[path] = fe
	}
	a.plan.Edits = make([]FileEdit, 0, len(a.out))
	for _, path := range sortedKeys(a.out) {
		a.plan.Edits = append(a.plan.Edits, a.out[path])
	}
	return nil
}

// gofmt formats the output for path when its original content (the
// move source, for a file-move target) was gofmt-clean or it is a new
// file. The text edits leave blank-line runs and import order that
// gofmt would change. A file that was not formatted before is left
// alone so unrelated lines do not change, and output that does not
// parse is returned as is.
func (a *assembler) gofmt(path, content string) string {
	if orig := a.origFile(path); orig != nil {
		if clean, err := format.Source(orig.Src); err != nil || !bytes.Equal(clean, orig.Src) {
			return content
		}
	} else if _, err := os.Stat(path); err == nil {
		return content
	}
	out, err := format.Source([]byte(content))
	if err != nil {
		return content
	}
	return string(out)
}

// origFile returns the original content of the output file at path:
// the move source for a file-move target, else the file itself. It
// returns nil for a new file.
func (a *assembler) origFile(path string) *mast.File {
	if from, ok := a.moveSource[path]; ok {
		path = from
	}
	return a.ix.FilesByPath[path]
}

// importPruning returns which imports of the output file at path may
// be pruned: those relo added, and those the file's original content
// (the move source, for a file-move target) referenced. An import the
// original did not reference was either unused already or is used
// under a name relo cannot tell, and is left alone.
func (a *assembler) importPruning(path string) importPruning {
	prunable := make(map[string]bool)
	var names map[string]string
	if ic := a.imports.byFile[path]; ic != nil {
		for _, e := range ic.Add {
			prunable[e.Path] = true
		}
	}
	orig := a.origFile(path)
	if orig != nil {
		names = importNames(a.ix, orig.Syntax)
		for impPath := range names {
			prunable[impPath] = true
		}
	}
	return importPruning{
		prunable: prunable,
		deadDot:  a.deadDotImports(path, orig),
		name: func(impPath string) string {
			if n, ok := names[impPath]; ok {
				return n
			}
			return packageNameForImport(a.ix, impPath)
		},
	}
}

// deadDotImports returns the dot-imported paths of orig whose every
// unqualified reference was redirected by computeConsumerEdits or, when
// orig is the file at path itself, moves out with a moved declaration.
// Those imports are unused after the edit.
func (a *assembler) deadDotImports(path string, orig *mast.File) map[string]bool {
	if orig == nil {
		return nil
	}
	dotPaths := make(map[string]bool)
	for _, imp := range orig.Syntax.Imports {
		if imp.Name != nil && imp.Name.Name == "." {
			dotPaths[importPath(imp)] = true
		}
	}
	if len(dotPaths) == 0 {
		return nil
	}
	gone := make(map[string]bool)
	stillUsed := make(map[string]bool)
	selectors := make(map[*ast.Ident]bool)
	ast.Inspect(orig.Syntax, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			selectors[n.Sel] = true
		case *ast.Ident:
			if selectors[n] {
				return true
			}
			grp := a.ix.Group(n)
			if grp == nil || !dotPaths[grp.Pkg] {
				return true
			}
			switch grp.Kind {
			case mast.ObjectPackageName, mast.ObjectLabel, mast.ObjectField, mast.ObjectMethod:
				return true
			}
			off := a.ix.Fset.Position(n.Pos()).Offset
			movesOut := orig.Path == path && a.movedSpans.Contains(path, off, off+len(n.Name))
			if movesOut || a.consumerRefs[n] {
				gone[grp.Pkg] = true
			} else {
				stillUsed[grp.Pkg] = true
			}
		}
		return true
	})
	dead := make(map[string]bool)
	for p := range gone {
		if !stillUsed[p] {
			dead[p] = true
		}
	}
	return dead
}

// buildTargetPreamble returns the package preamble that pre-seeds a
// new target file's input to plan.Apply: an optional `//go:build`
// constraint (when all contributing rrs share one), then the package
// clause. Move primitives at offset -1 land after this preamble.
func buildTargetPreamble(cc *compileCtx, rrs []*resolvedRelo) string {
	targetPkgName := determineTargetPkgName(cc, rrs)
	constraint := collectBuildConstraint(rrs)
	var b strings.Builder
	if constraint != "" {
		b.WriteString("//go:build ")
		b.WriteString(constraint)
		b.WriteString("\n\n")
	}
	b.WriteString("package ")
	b.WriteString(targetPkgName)
	b.WriteString("\n")
	return b.String()
}

// generateAllStubs produces backward-compatibility stub text per source
// file (one block per cross-package target directory) and registers
// the matching imports on the importSet. Returns the per-file text to
// append to plan.Apply's source output. Empty when @stubs is off or
// no cross-package moves apply.
func (a *assembler) generateAllStubs() map[string]string {
	out := make(map[string]string)
	if !a.opts.stubsEnabled() {
		return out
	}
	sortedSources := sortedKeys(a.bySource)
	for _, sourcePath := range sortedSources {
		rrs := a.bySource[sourcePath]
		crossByDir := make(map[string][]*resolvedRelo)
		for _, rr := range rrs {
			if a.stubCandidate(rr) {
				tgtDir := rr.TargetDir
				crossByDir[tgtDir] = append(crossByDir[tgtDir], rr)
			}
		}
		var b strings.Builder
		for _, tDir := range sortedKeys(crossByDir) {
			group := crossByDir[tDir]
			ar := a.generateAliases(group, a.cachedImportPath(tDir))
			a.plan.Warnings.Add(ar.Warnings...)
			if len(ar.Stubs) == 0 {
				continue
			}
			b.WriteString("\n")
			b.WriteString(strings.Join(ar.Stubs, "\n\n"))
			b.WriteString("\n")
		}
		if b.Len() > 0 {
			out[sourcePath] = b.String()
		}
	}
	return out
}

// determineTargetPkgName figures out the package name for a new target file.
func determineTargetPkgName(cc *compileCtx, rrs []*resolvedRelo) string {
	for _, rr := range rrs {
		if rr.File != nil && rr.File.Pkg != nil {
			if isSamePackageDir(rr.File.Pkg, rr.TargetFile) {
				return rr.File.Syntax.Name.Name
			}
		}
	}
	if len(rrs) > 0 {
		targetDir := filepath.Dir(rrs[0].TargetFile)
		if pkg := cc.cachedPkgForDir(targetDir); pkg != nil {
			return pkg.Name
		}
		return guessPackageName(targetDir)
	}
	return "unable_to_determine_package"
}

// collectBuildConstraint determines constraint for a new target file.
func collectBuildConstraint(rrs []*resolvedRelo) string {
	seen := make(map[string]bool)
	for _, rr := range rrs {
		if rr.File != nil {
			seen[declBuildTag(rr.File)] = true
		}
	}
	hasUnconstrained := seen[""]
	delete(seen, "")
	if len(seen) == 0 || hasUnconstrained || len(seen) > 1 {
		return ""
	}
	for c := range seen {
		return c
	}
	return ""
}

// guessPackageName derives a package name for a new package in dir.
// It must agree with the name consumers qualify references with, which
// comes from the directory's import path, so the directory name is
// used only when there is no import path.
func guessPackageName(dir string) string {
	impPath := guessImportPath(dir)
	if impPath == "" {
		impPath = filepath.ToSlash(dir)
	}
	return guessImportLocalName(impPath)
}

// sortedKeys returns sorted keys of a map.
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// fileContent returns the source bytes of a mast.File.
func fileContent(f *mast.File) []byte {
	if f == nil {
		return nil
	}
	return f.Src
}
