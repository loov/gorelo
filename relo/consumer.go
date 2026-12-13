package relo

import (
	"go/ast"
	"go/token"
	"sort"

	"github.com/loov/gorelo/mast"
)

// computeConsumerEdits emits qualifier-region edits for files that
// reference cross-package-moved groups. It only touches the qualifier
// region [qualStart, identStart); ident renames are handled by
// computeRenames on the non-overlapping ident region. Groups whose
// kind TravelsWithType (methods, fields) are skipped in external
// packages — they are accessed via receivers, not package qualifiers.
func computeConsumerEdits(cc *compileCtx) {
	ix, resolved := cc.ix, cc.resolved
	movedSpans, edits, imports, opts := cc.movedSpans, cc.edits, cc.imports, cc.opts

	// Groups that cannot rely on stubs: file-move groups (source file
	// is deleted) and detach/attach groups (calling convention changes,
	// so stubs don't provide the old access pattern), and vars, which
	// get no stub.
	noStubGroups := make(map[*mast.Group]bool)
	for _, rr := range resolved {
		if rr.FromFileMove != nil || rr.Relo.Detach || rr.Relo.MethodOf != "" || rr.Group.Kind == mast.ObjectVar {
			noStubGroups[rr.Group] = true
		}
	}

	// Collect cross-package moved groups and their target directories.
	type groupInfo struct {
		targetDir string
	}
	movedGroups := make(map[*mast.Group]*groupInfo)

	for _, rr := range resolved {
		if !rr.isCrossPackageMove() {
			continue
		}
		movedGroups[rr.Group] = &groupInfo{targetDir: finalDir(rr)}
	}

	if len(movedGroups) == 0 {
		return
	}
	cc.consumerRefs = make(map[*ast.Ident]bool)

	// Iterate movedGroups in a stable order so addImportEntry's
	// first-come-first-served alias collision resolution gives
	// deterministic results across runs.
	sortedGroups := make([]*mast.Group, 0, len(movedGroups))
	for grp := range movedGroups {
		sortedGroups = append(sortedGroups, grp)
	}
	sort.Slice(sortedGroups, func(i, j int) bool {
		if sortedGroups[i].Pkg != sortedGroups[j].Pkg {
			return sortedGroups[i].Pkg < sortedGroups[j].Pkg
		}
		return sortedGroups[i].Name < sortedGroups[j].Name
	})

	for _, grp := range sortedGroups {
		info := movedGroups[grp]
		// When stubs are enabled and a source file exists to hold them,
		// consumers keep using the source package's names. File-move
		// groups always need rewriting because the source file is deleted.
		stubsHandled := opts.stubsEnabled() && !noStubGroups[grp]

		for _, id := range grp.Idents {
			if id.Kind != mast.IdentUse || id.File == nil {
				continue
			}
			filePath := id.File.Path
			identOff := ix.Fset.Position(id.Ident.Pos()).Offset
			identEnd := identOff + len(id.Ident.Name)
			qualified := id.Qualifier != nil

			if movedSpans.Contains(filePath, identOff, identEnd) {
				continue
			}

			qe := cc.classifyRefFrom(info.targetDir, id.File)

			if qe.LocalRef {
				cc.consumerRefs[id.Ident] = true
				if qualified {
					qualOff := ix.Fset.Position(id.Qualifier.Pos()).Offset
					selOff := ix.Fset.Position(id.Ident.Pos()).Offset
					emitEdit(edits, filePath, qualOff, selOff, "", "consumer-qualifier")
				}
				continue
			}

			// External reference — stubs handle the rewrite for these groups.
			if stubsHandled || grp.Kind.TravelsWithType() {
				continue
			}

			cc.consumerRefs[id.Ident] = true
			// A file that dot-imports the destination refers to the
			// moved declaration unqualified.
			if qe.ImportPath != "" && dotImports(id.File.Syntax, qe.ImportPath) &&
				!inLocalScope(id.File.Syntax, cc.reloByGroup[grp].TargetName, id.Ident.Pos()) {
				if qualified {
					qualOff := ix.Fset.Position(id.Qualifier.Pos()).Offset
					emitEdit(edits, filePath, qualOff, identOff, "", "consumer-qualifier")
				}
				continue
			}
			// The import may end up under an alias (an existing import
			// of the path, or a collision with another import), so the
			// qualifier comes from the registered import.
			qualifier := qe.Qualifier
			if qe.ImportPath != "" {
				site := siteNames(ix, id.File.Syntax, id.Ident.Pos())
				qualifier = addImportEntryAt(imports, ix, filePath, importEntry{Path: qe.ImportPath}, site)
			}
			if !qualified {
				emitEdit(edits, filePath, identOff, identOff, qualifier+".", "consumer-qualifier")
			} else {
				qualOff := ix.Fset.Position(id.Qualifier.Pos()).Offset
				qualEnd := qualOff + len(id.Qualifier.Name)
				if id.Qualifier.Name != qualifier {
					emitEdit(edits, filePath, qualOff, qualEnd, qualifier, "consumer-qualifier")
				}
			}
		}
	}

	// Sort each affected file's queued imports for deterministic output.
	for _, ic := range imports.byFile {
		sort.Slice(ic.Add, func(i, j int) bool {
			return ic.Add[i].Path < ic.Add[j].Path
		})
	}
}

// dotImports reports whether file imports impPath with a dot import.
func dotImports(file *ast.File, impPath string) bool {
	for _, imp := range file.Imports {
		if imp.Name != nil && imp.Name.Name == "." && importPath(imp) == impPath {
			return true
		}
	}
	return false
}

// inLocalScope reports whether a function-local declaration of name is
// in scope at pos.
func inLocalScope(file *ast.File, name string, pos token.Pos) bool {
	for _, r := range localScopes(file, name, nil) {
		if pos >= r.start && pos < r.end {
			return true
		}
	}
	return false
}
