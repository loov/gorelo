package relo

import (
	"cmp"
	"go/ast"
	"go/token"
	"slices"
	"sort"

	ed "github.com/loov/gorelo/edit"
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
	movedSpans, edits, imports := cc.movedSpans, cc.edits, cc.imports
	movedGroups := make(map[*mast.Group]bool)
	for _, rr := range resolved {
		if !rr.isCrossPackageMove() {
			continue
		}
		movedGroups[rr.Group] = true
	}

	if len(movedGroups) == 0 {
		return
	}
	cc.consumerRefs = make(map[*ast.Ident]bool)

	// Iterate movedGroups in a stable order so addImportEntryAt's
	// first-come-first-served alias collision resolution gives
	// deterministic results across runs.
	sortedGroups := make([]*mast.Group, 0, len(movedGroups))
	for grp := range movedGroups {
		sortedGroups = append(sortedGroups, grp)
	}
	// Groups can share a package and name (methods of different types),
	// so the position of the first ident breaks ties.
	firstPos := func(g *mast.Group) token.Position {
		if len(g.Idents) == 0 {
			return token.Position{}
		}
		return ix.Fset.Position(g.Idents[0].Ident.Pos())
	}
	slices.SortFunc(sortedGroups, func(a, b *mast.Group) int {
		pa, pb := firstPos(a), firstPos(b)
		return cmp.Or(
			cmp.Compare(a.Pkg, b.Pkg),
			cmp.Compare(a.Name, b.Name),
			cmp.Compare(pa.Filename, pb.Filename),
			cmp.Compare(pa.Offset, pb.Offset),
		)
	})

	for _, grp := range sortedGroups {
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

			info := cc.relocationFor(grp, id.File)
			if info == nil || !info.isCrossPackageMove() {
				continue
			}
			qualifier, rewrite := cc.consumerQualifier(info, id)
			if !rewrite {
				continue
			}
			cc.consumerRefs[id.Ident] = true
			if qualifier == "" {
				if qualified {
					qualOff := ix.Fset.Position(id.Qualifier.Pos()).Offset
					emitEdit(edits, filePath, qualOff, identOff, "", "consumer-qualifier")
				}
				continue
			}
			if !qualified {
				edits.Insert(ed.Anchor{Path: filePath, Offset: identOff}, qualifier+".", ed.SideAfter, "consumer-qualifier")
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

// consumerQualifier chooses the final qualifier for a reference that
// stays in its original file, including references in stub signatures.
// An empty qualifier removes the prefix. A false result leaves the
// original reference in place.
func (cc *compileCtx) consumerQualifier(info *resolvedRelo, id *mast.Ident) (string, bool) {
	qe := cc.classifyRefFrom(info.TargetDir, id.File)
	if qe.LocalRef {
		return "", true
	}
	if cc.hasStub(info) || info.targetKind().TravelsWithType() {
		return "", false
	}
	if qe.ImportPath == "" {
		return qe.Qualifier, true
	}
	if dotImports(id.File.Syntax, qe.ImportPath) && !cc.inLocalScope(id.File.Syntax, info.TargetName, id.Ident.Pos()) {
		return "", true
	}
	site := cc.siteNames(id.File.Syntax, id.Ident.Pos())
	return addImportEntryAt(cc.imports, cc.ix, id.File.Path, importEntry{Path: qe.ImportPath}, site), true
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
func (cc *compileCtx) inLocalScope(file *ast.File, name string, pos token.Pos) bool {
	for _, r := range localScopes(file, name, cc.localNames) {
		if pos >= r.start && pos < r.end {
			return true
		}
	}
	return false
}
