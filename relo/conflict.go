package relo

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"

	"github.com/loov/gorelo/mast"
)

// checkConstraints compares the actual destination header and filename
// with each source, including whole files without named declarations.
func checkConstraints(cc *compileCtx) error {
	cc.initGroupByTargetSource()
	tags := make(map[string]string)
	for _, fm := range cc.fmInfos {
		target := fm.move.To
		tags[target] = mast.BuildTag(target, fm.srcFile.Src)
		if err := compatibleTarget(filepath.Base(fm.move.From), fm.srcFile, target, tags[target]); err != nil {
			return err
		}
	}
	for _, target := range sortedKeys(cc.byTarget) {
		rrs := cc.byTarget[target]
		for _, rr := range rrs {
			if !rr.isCrossFileMove() || rr.FromFileMove != nil || isRemoval(rr) {
				continue
			}
			tag, ok := tags[target]
			if !ok {
				if f := cc.ix.FilesByPath[target]; f != nil {
					tag = f.BuildTag
				} else {
					tag = mast.BuildTag(target, []byte(buildTargetPreamble(cc, rrs)))
				}
				tags[target] = tag
			}
			if err := compatibleTarget(rr.Group.Name, rr.File, target, tag); err != nil {
				return err
			}
		}
	}
	return nil
}

func compatibleTarget(name string, src *mast.File, target, tag string) error {
	if !isTestFile(src.Path) && isTestFile(target) {
		return fmt.Errorf("cannot move %q from %q into test file %q", name, src.Path, target)
	}
	if src.BuildTag != tag {
		return fmt.Errorf("cannot move %q from %q (build constraint %q) into %q (build constraint %q)",
			name, filepath.Base(src.Path), src.BuildTag, filepath.Base(target), tag)
	}
	return nil
}

// detectConflicts checks for naming and movement conflicts (phase 5).
func detectConflicts(cc *compileCtx) error {
	ix, resolved, spans := cc.ix, cc.resolved, cc.spans
	resolvedGroups, plan := cc.resolvedGroups, cc.plan
	// Check movement conflicts: same group moved to two different targets.
	// Use a composite key of (group, source file path) so that declarations
	// from non-overlapping build constraints can target different files.
	type moveKey struct {
		group *mast.Group
		file  string // source file path, non-empty for build-constrained files
	}
	targetsByKey := make(map[moveKey]string)
	for _, rr := range resolved {
		mk := moveKey{group: rr.Group}
		if rr.File != nil && rr.File.BuildTag != "" {
			mk.file = rr.File.Path
		}
		if existing, ok := targetsByKey[mk]; ok {
			if existing != rr.TargetFile {
				return fmt.Errorf("conflicting moves: %q targeted to both %q and %q",
					rr.Group.Name, existing, rr.TargetFile)
			}
		}
		targetsByKey[mk] = rr.TargetFile
	}

	// Check naming conflicts in target packages.
	// Build a map of names being placed into each target directory.
	type targetEntry struct {
		name      string
		buildTag  string
		reloGroup *mast.Group
	}
	byTargetDir := make(map[string][]targetEntry)
	for _, rr := range resolved {
		if rr.targetKind().TravelsWithType() || (rr.targetKind() == mast.ObjectFunc && rr.TargetName == "init") {
			continue
		}
		dir := rr.TargetDir
		tag := ""
		if rr.File != nil {
			tag = rr.File.BuildTag
		}
		byTargetDir[dir] = append(byTargetDir[dir], targetEntry{
			name:      rr.TargetName,
			buildTag:  tag,
			reloGroup: rr.Group,
		})
	}

	// Check for inter-relo collisions: two different relos with the same
	// TargetName going to the same directory.
	for _, dir := range sortedKeys(byTargetDir) {
		entries := byTargetDir[dir]
		for i := range entries {
			for j := i + 1; j < len(entries); j++ {
				if entries[i].name != entries[j].name {
					continue
				}
				if entries[i].reloGroup == entries[j].reloGroup {
					continue
				}
				if !constraintsMayOverlap(entries[i].buildTag, entries[j].buildTag) {
					continue
				}
				return fmt.Errorf("name collision: multiple declarations named %q are being moved to %q",
					entries[i].name, dir)
			}
		}
	}

	// Check against existing declarations in target packages.
	for _, dir := range sortedKeys(byTargetDir) {
		entries := byTargetDir[dir]
		targetPkg := cc.cachedPkgForDir(dir)
		if targetPkg == nil {
			continue
		}

		// Build set of groups being moved out of this package, keyed by
		// their original name.  We use this to skip collision checks when
		// the existing declaration at that name is the one being moved away.
		movedFromGroups := make(map[*mast.Group]bool)
		movedFromNames := make(map[string]bool)
		for _, rr := range resolved {
			if rr.isCrossFileMove() && rr.File.Pkg == targetPkg {
				movedFromGroups[rr.Group] = true
				// Only mark the name as vacated when moving to a different
				// package. Same-package moves keep the name in the package.
				if rr.TargetDir != dir {
					movedFromNames[rr.Group.Name] = true
				}
			}
		}

		// Build a set of groups that are leaving this package entirely
		// (cross-package moves). These vacate their names.
		leavingGroups := make(map[*mast.Group]bool)
		for _, rr := range resolved {
			if rr.File != nil && rr.File.Pkg == targetPkg && rr.TargetDir != dir {
				leavingGroups[rr.Group] = true
			}
		}

		for _, entry := range entries {
			// If this entry's group is leaving the package entirely,
			// it vacates the name — skip collision check.
			if leavingGroups[entry.reloGroup] {
				continue
			}
			for _, file := range targetPkg.Files {
				// Skip declarations whose name is being vacated
				// (cross-package moves that remove the name).
				if movedFromNames[entry.name] {
					continue
				}

				if !constraintsMayOverlap(entry.buildTag, file.BuildTag) {
					continue
				}

				for _, decl := range file.Syntax.Decls {
					if !nameConflicts(decl, entry.name) {
						continue
					}
					// Don't flag the entry's own declaration as a collision.
					if movedFromGroups[entry.reloGroup] && declDefinesGroup(ix, decl, entry.reloGroup) {
						continue
					}
					return fmt.Errorf("name collision: %q already exists in %q",
						entry.name, file.Path)
				}
			}
		}
	}

	if err := checkMemberCollisions(cc); err != nil {
		return err
	}
	if err := checkUnexportingRenames(cc); err != nil {
		return err
	}
	if err := checkInterfaceMethodRenames(cc); err != nil {
		return err
	}
	if err := checkGenericStubs(cc); err != nil {
		return err
	}
	if err := checkLocalCaptures(cc); err != nil {
		return err
	}
	if err := checkFileScopeClashes(cc); err != nil {
		return err
	}
	if err := checkPredeclaredCaptures(cc); err != nil {
		return err
	}

	// Warn about order-sensitive initializers and file directives.
	for _, rr := range resolved {
		if rr.File == nil || rr.enclosingDecl() == nil {
			continue
		}
		if rr.Group.Kind == mast.ObjectFunc && rr.Group.Name == "init" && rr.TargetName == "init" &&
			rr.isCrossFileMove() && !rr.isCrossPackageMove() && !isRemoval(rr) && reordersInit(cc, rr) {
			plan.Warnings.AddAtf(rr, ix, "moving init may change the execution order of init functions")
		}
		if rr.Group.Kind == mast.ObjectVar && rr.isCrossFileMove() && !isRemoval(rr) && initializerCalls(rr) {
			plan.Warnings.AddAtf(rr, ix, "moving var %q may change the initialization order of calls or receives", rr.Group.Name)
		}
		if hasDirective(rr.Decl, rr.File.Syntax, ix.Fset, "go:embed") {
			plan.Warnings.AddAtf(rr, ix,
				"moved decl %q has a //go:embed directive", rr.Group.Name)
		}
		if hasDirective(rr.Decl, rr.File.Syntax, ix.Fset, "go:generate") {
			plan.Warnings.AddAtf(rr, ix,
				"moved decl %q has a //go:generate directive", rr.Group.Name)
		}
	}

	// Warn about cross-package moves referencing unexported symbols or
	// symbols in package main that stay behind.
	checkCrossPkgRefs(ix, resolved, spans, resolvedGroups, plan)

	return nil
}

// checkCrossPkgRefs warns when a declaration being moved cross-package
// references unexported package-scope symbols or symbols in package main
// that are not part of the move set.
func checkCrossPkgRefs(ix *mast.Index, resolved []*resolvedRelo, spans map[*resolvedRelo]*span, resolvedGroups map[*mast.Group]bool, plan *Plan) {
	for _, rr := range resolved {
		if !rr.isCrossPackageMove() {
			continue
		}

		s := spans[rr]
		if s == nil {
			continue
		}

		srcPkg := rr.File.Pkg
		if srcPkg == nil {
			continue
		}

		// Walk idents within the span to find references to the source
		// package's symbols that are staying behind.
		warned := make(map[*mast.Group]bool)
		walkRange(rr.File.Syntax, ix.Fset, s.Start, s.End, func(n ast.Node) {
			ident, ok := n.(*ast.Ident)
			if !ok {
				return
			}
			grp := ix.Group(ident)
			if grp == nil || warned[grp] || resolvedGroups[grp] {
				return
			}
			// Only check package-scope symbols in the source package.
			if grp.Pkg != srcPkg.Path {
				return
			}
			// Only check kinds that represent package-scope declarations.
			switch grp.Kind {
			case mast.ObjectFunc, mast.ObjectConst, mast.ObjectVar, mast.ObjectTypeName:
				// These are the kinds that matter.
			default:
				return
			}
			// Skip local variables and parameters — they move with the
			// declaration body. A package-scope group always has at
			// least one Def ident at file top-level (outside any FuncDecl).
			if !grp.IsPackageScope() {
				return
			}
			// Skip qualified references (pkg.Name) — those already have imports.
			for _, id := range grp.Idents {
				if id.Ident == ident && id.Qualifier != nil {
					return
				}
			}

			warned[grp] = true
			if srcPkg.Name == "main" {
				plan.Warnings.AddAtf(rr, ix,
					"moved decl %q references %q which stays in package main (main cannot be imported)",
					rr.Group.Name, grp.Name)
			} else if !token.IsExported(grp.Name) {
				plan.Warnings.AddAtf(rr, ix,
					"moved decl %q references unexported %q which is not in the move set",
					rr.Group.Name, grp.Name)
			}
		})
	}
}

// constraintsMayOverlap returns true if two build constraints could coexist.
func constraintsMayOverlap(a, b string) bool {
	if a == "" || b == "" {
		return true
	}
	if a == b {
		return true
	}

	aTag := extractConstraintTag(a)
	bTag := extractConstraintTag(b)
	if aTag != "" && bTag != "" {
		// Direct negation: "linux" and "!linux" are mutually exclusive.
		if aTag == "!"+bTag || bTag == "!"+aTag {
			return false
		}

		aNeg := strings.HasPrefix(aTag, "!")
		bNeg := strings.HasPrefix(bTag, "!")
		aBase := strings.TrimPrefix(aTag, "!")
		bBase := strings.TrimPrefix(bTag, "!")

		// Resolve implies relationships (e.g. ios→darwin, android→linux).
		aResolved := resolveImplied(aBase)
		bResolved := resolveImplied(bBase)

		if aBase != bBase {
			switch {
			case !aNeg && !bNeg:
				// Two different positive exclusive tags: exclusive only if
				// neither implies the other and both are in the same
				// exclusive set.
				if aResolved != bBase && bResolved != aBase {
					if exclusiveOSTags[aBase] && exclusiveOSTags[bBase] {
						return false
					}
					if exclusiveArchTags[aBase] && exclusiveArchTags[bBase] {
						return false
					}
				}
			case aNeg && bNeg:
				// Two different negated exclusive tags: e.g. !linux and
				// !darwin both hold on FreeBSD → they overlap.
				// (conservative: return true)
			default:
				// One negated, one positive from the same exclusive set:
				// e.g. !linux and darwin → darwin implies !linux → overlap.
				// (conservative: return true)
			}
		}
	}
	return true
}

// osImplies maps GOOS values that imply another build tag.
var osImplies = map[string]string{
	"ios":     "darwin",
	"android": "linux",
}

// resolveImplied returns the tag that base implies, or "" if none.
func resolveImplied(base string) string {
	if v, ok := osImplies[base]; ok {
		return v
	}
	return ""
}

// extractConstraintTag extracts a single simple tag from a build constraint expression.
// Returns "" if the constraint is compound (contains operators or parentheses).
func extractConstraintTag(constraint string) string {
	tag := strings.TrimSpace(constraint)
	check := strings.TrimPrefix(tag, "!")
	if strings.ContainsAny(check, "&|!() ") {
		return ""
	}
	return tag
}

var exclusiveOSTags = map[string]bool{
	"linux": true, "darwin": true, "windows": true, "freebsd": true,
	"openbsd": true, "netbsd": true, "dragonfly": true, "solaris": true,
	"illumos": true, "plan9": true, "aix": true, "js": true, "wasip1": true,
	"ios": true, "android": true,
}

var exclusiveArchTags = map[string]bool{
	"amd64": true, "arm64": true, "arm": true, "386": true,
	"ppc64": true, "ppc64le": true, "mips": true, "mipsle": true,
	"mips64": true, "mips64le": true, "s390x": true, "riscv64": true,
	"wasm": true, "loong64": true,
}

// declDefinesGroup checks if a declaration's defining ident belongs to the given group.
func declDefinesGroup(ix *mast.Index, decl ast.Decl, grp *mast.Group) bool {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		return ix.Group(d.Name) == grp
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			switch s := spec.(type) {
			case *ast.TypeSpec:
				if ix.Group(s.Name) == grp {
					return true
				}
			case *ast.ValueSpec:
				for _, n := range s.Names {
					if ix.Group(n) == grp {
						return true
					}
				}
			}
		}
	}
	return false
}

// The go command presents files in lexical order. A declaration moved
// into an existing file runs after its existing init functions.
func reordersInit(cc *compileCtx, rr *resolvedRelo) bool {
	for _, file := range packageFiles(cc, rr) {
		if !constraintsMayOverlap(rr.File.BuildTag, file.BuildTag) {
			continue
		}
		for _, decl := range file.Syntax.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd == rr.Decl || fd.Recv != nil || fd.Name.Name != "init" {
				continue
			}
			target := file.Path
			if other := cc.reloByGroup[cc.ix.Group(fd.Name)]; other != nil {
				if other.TargetName != "init" || other.isCrossPackageMove() || isRemoval(other) || other.TargetFile == rr.TargetFile {
					continue
				}
				target = other.TargetFile
			}
			before := rr.File.Path < file.Path || (rr.File == file && rr.Decl.Pos() < fd.Pos())
			if before != (rr.TargetFile < target) {
				return true
			}
		}
	}
	return false
}

// nameConflicts checks if a declaration defines the given name.
func nameConflicts(decl ast.Decl, name string) bool {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		// A package may declare any number of init functions.
		if d.Recv == nil && d.Name.Name == name && name != "init" {
			return true
		}
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			switch s := spec.(type) {
			case *ast.TypeSpec:
				if s.Name.Name == name {
					return true
				}
			case *ast.ValueSpec:
				for _, n := range s.Names {
					if n.Name == name {
						return true
					}
				}
			}
		}
	}
	return false
}

// hasDirective checks if a declaration has a comment with the given directive.
func hasDirective(decl ast.Decl, file *ast.File, fset *token.FileSet, directive string) bool {
	prefix := "//" + directive

	var doc *ast.CommentGroup
	switch d := decl.(type) {
	case *ast.FuncDecl:
		doc = d.Doc
	case *ast.GenDecl:
		doc = d.Doc
	}
	if doc != nil {
		for _, c := range doc.List {
			if strings.HasPrefix(c.Text, prefix) {
				return true
			}
		}
	}

	// Check comments near the decl.
	declPos := decl.Pos()
	declEnd := decl.End()
	for _, cg := range file.Comments {
		if cg.Pos() >= declPos && cg.End() <= declEnd {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, prefix) {
					return true
				}
			}
		}
		if cg.End() <= declPos {
			endLine := fset.Position(cg.End()).Line
			declLine := fset.Position(declPos).Line
			if declLine-endLine <= 1 {
				for _, c := range cg.List {
					if strings.HasPrefix(c.Text, prefix) {
						return true
					}
				}
			}
		}
	}
	return false
}

// checkMemberCollisions returns an error when a method or field rename
// would clash with another method or field of the same type, directly or
// through embedding.
func checkMemberCollisions(cc *compileCtx) error {
	var embeds embedIndex
	for _, rr := range cc.resolved {
		if rr.File == nil || (rr.TargetName == rr.Group.Name && rr.Relo.MethodOf == "") {
			continue
		}
		var typeName string
		var fields *ast.FieldList
		switch rr.targetKind() {
		case mast.ObjectTypeName:
			// A renamed embedded type also renames its implicit struct field.
			embeds.init(cc)
			for _, owner := range embeds.embedders[rr.Group] {
				if !slices.ContainsFunc(embeds.types[owner].members, func(id *ast.Ident) bool {
					return cc.ix.Group(id) == rr.Group
				}) {
					continue
				}
				if err := checkPromotedCollisions(cc, &embeds, rr, owner); err != nil {
					return err
				}
			}
			continue
		case mast.ObjectMethod:
			typeName = rr.Relo.MethodOf
			if typeName == "" {
				typeName = findMethodReceiverType(rr)
			}
			if typeName == "" {
				// Interface method: siblings live in the interface.
				typeName, fields = enclosingMemberList(rr.File.Syntax, rr.DefIdent.Ident)
			} else {
				fields = typeMemberList(cc, rr, typeName)
			}
		case mast.ObjectField:
			typeName, fields = enclosingMemberList(rr.File.Syntax, rr.DefIdent.Ident)
		default:
			continue
		}

		var members []*ast.Ident
		if fields != nil {
			for _, f := range fields.List {
				if len(f.Names) == 0 {
					if id := embeddedTypeIdent(f.Type); id != nil {
						members = append(members, id)
					}
					continue
				}
				members = append(members, f.Names...)
			}
		}
		if typeName != "" {
			members = append(members, typeMethodIdents(cc, rr, typeName)...)
		}

		for _, id := range members {
			grp := cc.ix.Group(id)
			if grp == rr.Group {
				continue
			}
			name := id.Name
			if other := cc.reloByGroup[grp]; grp != nil && other != nil {
				name = other.TargetName
			}
			if name == rr.TargetName {
				label := typeName
				if label == "" {
					label = "struct"
				}
				return fmt.Errorf("name collision: type %q already has a field or method named %q",
					label, rr.TargetName)
			}
		}
		if typeName != "" {
			if err := checkPromotedCollisions(cc, &embeds, rr, findTypeGroup(cc, rr.Group.Pkg, typeName)); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkUnexportingRenames returns an error when an exported name is
// renamed to an unexported one while another package uses it. That
// package cannot reach the new name: the use either stops compiling or,
// when the other package has its own member or dot-imported declaration
// of that name, silently binds to it.
func checkUnexportingRenames(cc *compileCtx) error {
	for _, rr := range cc.resolved {
		if rr.File == nil || rr.isCrossPackageMove() ||
			!token.IsExported(rr.Group.Name) || token.IsExported(rr.TargetName) {
			continue
		}
		for _, id := range rr.Group.Idents {
			if id.Kind == mast.IdentUse && id.File != nil && id.File.Pkg != rr.File.Pkg {
				return fmt.Errorf("cannot rename %q to unexported %q: used outside its package at %v",
					rr.Group.Name, rr.TargetName, cc.ix.Fset.Position(id.Ident.Pos()))
			}
		}
	}
	return nil
}

// checkInterfaceMethodRenames returns an error when an interface method
// is renamed while a type in the loaded packages has methods with the
// names of all the interface's methods, unless the run renames that
// type's method too. mast does not link implementations to interface
// methods, so such a type would silently stop implementing the
// interface where it is only checked at run time.
//
// The match is by name: it ignores signatures, receiver kinds, embedded
// interfaces and promoted methods, so it can refuse a rename that would
// have been safe.
func checkInterfaceMethodRenames(cc *compileCtx) error {
	var methods map[string][]*ast.Ident // "pkg.Type" -> method names
	for _, rr := range cc.resolved {
		if rr.targetKind() != mast.ObjectMethod || rr.TargetName == rr.Group.Name ||
			rr.File == nil || rr.Relo.MethodOf != "" || findMethodReceiverType(rr) != "" {
			continue
		}
		ifaceName, list := enclosingMemberList(rr.File.Syntax, rr.DefIdent.Ident)
		if list == nil {
			continue
		}
		var need []string
		for _, f := range list.List {
			for _, n := range f.Names {
				need = append(need, n.Name)
			}
		}

		if methods == nil {
			methods = make(map[string][]*ast.Ident)
			for _, path := range sortedKeys(cc.ix.FilesByPath) {
				file := cc.ix.FilesByPath[path]
				if file.Pkg == nil {
					continue
				}
				for _, decl := range file.Syntax.Decls {
					if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv != nil {
						key := file.Pkg.Path + "." + mast.ReceiverTypeName(fd.Recv)
						methods[key] = append(methods[key], fd.Name)
					}
				}
			}
		}

		var impls []string
		for _, key := range sortedKeys(methods) {
			if !token.IsExported(rr.Group.Name) && !strings.HasPrefix(key, rr.Group.Pkg+".") {
				continue
			}
			var match *ast.Ident
			found := 0
			for _, name := range need {
				for _, id := range methods[key] {
					if id.Name == name {
						found++
						if name == rr.Group.Name {
							match = id
						}
						break
					}
				}
			}
			if found < len(need) || match == nil {
				continue
			}
			if other := cc.reloByGroup[cc.ix.Group(match)]; other != nil && other.TargetName == rr.TargetName {
				continue
			}
			impls = append(impls, key)
		}
		if len(impls) > 0 {
			return fmt.Errorf("renaming interface method %q of %q would not rename it on implementing types: %s; rename their methods in the same run",
				rr.Group.Name, ifaceName, strings.Join(impls, ", "))
		}
	}
	return nil
}

// checkPromotedCollisions returns an error when renaming a member of
// typeName to rr.TargetName changes which member a selector picks
// through embedding. Within the renamed type, the new name would shadow
// a member promoted from an embedded type. In a type that embeds it, the
// promoted member would shadow, or be ambiguous with, a member of the
// same name the embedder already reaches. Both apply to embedded
// interfaces too.
func checkPromotedCollisions(cc *compileCtx, ei *embedIndex, rr *resolvedRelo, owner *mast.Group) error {
	if owner == nil {
		return nil
	}
	ei.init(cc)

	// clash returns the first type reachable from start through
	// embedding, skipping start's own members when skipStart is set and
	// never entering skip, that has a member called rr.TargetName.
	clash := func(start, skip *mast.Group, skipStart bool) *mast.Group {
		seen := map[*mast.Group]bool{skip: true}
		queue := []*mast.Group{start}
		for len(queue) > 0 {
			t := queue[0]
			queue = queue[1:]
			if seen[t] {
				continue
			}
			seen[t] = true
			info := ei.types[t]
			if info == nil {
				continue
			}
			if !(skipStart && t == start) {
				for _, id := range info.members {
					if cc.ix.Group(id) != rr.Group && memberName(cc, id) == rr.TargetName &&
						(token.IsExported(rr.TargetName) || t.Pkg == owner.Pkg) {
						return t
					}
				}
			}
			queue = append(queue, info.embeds...)
		}
		return nil
	}

	if from := clash(owner, nil, true); from != nil {
		return fmt.Errorf("name collision: %q on type %q would shadow the %q promoted from %q",
			rr.TargetName, owner.Name, rr.TargetName, from.Name)
	}

	seen := map[*mast.Group]bool{owner: true}
	queue := slices.Clone(ei.embedders[owner])
	for len(queue) > 0 {
		outer := queue[0]
		queue = queue[1:]
		if seen[outer] {
			continue
		}
		seen[outer] = true
		if from := clash(outer, owner, false); from != nil {
			return fmt.Errorf("name collision: %q promoted from %q would clash with %q in embedding type %q",
				rr.TargetName, owner.Name, from.Name+"."+rr.TargetName, outer.Name)
		}
		queue = append(queue, ei.embedders[outer]...)
	}
	return nil
}

// memberName returns the name a member ident has after the run.
func memberName(cc *compileCtx, id *ast.Ident) string {
	if other := cc.reloByGroup[cc.ix.Group(id)]; other != nil {
		return other.TargetName
	}
	return id.Name
}

// findTypeGroup returns the group of the type named name declared in pkg.
func findTypeGroup(cc *compileCtx, pkg, name string) *mast.Group {
	for _, p := range cc.ix.Pkgs {
		if p.Path != pkg {
			continue
		}
		for _, f := range p.Files {
			for _, decl := range f.Syntax.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, spec := range gd.Specs {
					if ts := spec.(*ast.TypeSpec); ts.Name.Name == name {
						return cc.ix.Group(ts.Name)
					}
				}
			}
		}
	}
	return nil
}

// embedIndex records, for every loaded struct and interface type, its
// members and the types it embeds, and the reverse embedding relation.
type embedIndex struct {
	types     map[*mast.Group]*typeMembers
	embedders map[*mast.Group][]*mast.Group
}

type typeMembers struct {
	members []*ast.Ident // fields, embedded field names, methods
	embeds  []*mast.Group
}

func (ei *embedIndex) init(cc *compileCtx) {
	if ei.types != nil {
		return
	}
	ei.types = make(map[*mast.Group]*typeMembers)
	ei.embedders = make(map[*mast.Group][]*mast.Group)
	get := func(grp *mast.Group) *typeMembers {
		tm := ei.types[grp]
		if tm == nil {
			tm = &typeMembers{}
			ei.types[grp] = tm
		}
		return tm
	}
	byPkgType := make(map[string]*mast.Group) // "pkg.Type" -> group
	var methods []*ast.FuncDecl
	var methodPkgs []string
	for _, path := range sortedKeys(cc.ix.FilesByPath) {
		file := cc.ix.FilesByPath[path]
		pkg := ""
		if file.Pkg != nil {
			pkg = file.Pkg.Path
		}
		for _, decl := range file.Syntax.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv != nil {
				methods = append(methods, fd)
				methodPkgs = append(methodPkgs, pkg)
				continue
			}
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts := spec.(*ast.TypeSpec)
				grp := cc.ix.Group(ts.Name)
				if grp == nil || ts.Assign.IsValid() {
					continue
				}
				byPkgType[pkg+"."+ts.Name.Name] = grp
				var list *ast.FieldList
				isStruct := false
				switch t := ts.Type.(type) {
				case *ast.StructType:
					list, isStruct = t.Fields, true
				case *ast.InterfaceType:
					list = t.Methods
				}
				if list == nil {
					continue
				}
				tm := get(grp)
				for _, f := range list.List {
					if len(f.Names) > 0 {
						tm.members = append(tm.members, f.Names...)
						continue
					}
					id := embeddedTypeIdent(f.Type)
					if id == nil {
						continue
					}
					if isStruct {
						tm.members = append(tm.members, id)
					}
					if eg := cc.ix.Group(id); eg != nil && eg.Kind == mast.ObjectTypeName && !slices.Contains(tm.embeds, eg) {
						tm.embeds = append(tm.embeds, eg)
						ei.embedders[eg] = append(ei.embedders[eg], grp)
					}
				}
			}
		}
	}
	for i, fd := range methods {
		if grp := byPkgType[methodPkgs[i]+"."+mast.ReceiverTypeName(fd.Recv)]; grp != nil {
			tm := get(grp)
			tm.members = append(tm.members, fd.Name)
		}
	}
}

// enclosingMemberList returns the field list of the innermost struct or
// interface type containing ident, and the name of the type it declares
// when that type literal is the whole of a type spec.
func enclosingMemberList(file *ast.File, ident *ast.Ident) (string, *ast.FieldList) {
	var typeName string
	var list *ast.FieldList
	var specName string
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil || ident.Pos() < n.Pos() || ident.Pos() >= n.End() {
			return false
		}
		switch t := n.(type) {
		case *ast.TypeSpec:
			specName = t.Name.Name
			if _, ok := t.Type.(*ast.StructType); !ok {
				if _, ok := t.Type.(*ast.InterfaceType); !ok {
					specName = ""
				}
			}
		case *ast.StructType:
			typeName, list, specName = specName, t.Fields, ""
		case *ast.InterfaceType:
			typeName, list, specName = specName, t.Methods, ""
		}
		return true
	})
	return typeName, list
}

// typeMemberList returns the fields of the struct type typeName declared
// in rr's package, or nil.
func typeMemberList(cc *compileCtx, rr *resolvedRelo, typeName string) *ast.FieldList {
	for _, file := range packageFiles(cc, rr) {
		for _, decl := range file.Syntax.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts := spec.(*ast.TypeSpec)
				if ts.Name.Name != typeName {
					continue
				}
				if st, ok := ts.Type.(*ast.StructType); ok {
					return st.Fields
				}
			}
		}
	}
	return nil
}

// typeMethodIdents returns the name idents of methods declared on
// typeName in rr's package.
func typeMethodIdents(cc *compileCtx, rr *resolvedRelo, typeName string) []*ast.Ident {
	var out []*ast.Ident
	for _, file := range packageFiles(cc, rr) {
		if !constraintsMayOverlap(rr.File.BuildTag, file.BuildTag) {
			continue
		}
		for _, decl := range file.Syntax.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if ok && fd.Recv != nil && mast.ReceiverTypeName(fd.Recv) == typeName {
				out = append(out, fd.Name)
			}
		}
	}
	return out
}

// packageFiles returns every loaded file of rr's package, including test
// variants, without duplicates.
func packageFiles(cc *compileCtx, rr *resolvedRelo) []*mast.File {
	var out []*mast.File
	seen := make(map[string]bool)
	for _, pkg := range cc.ix.Pkgs {
		if pkg.Path != rr.Group.Pkg {
			continue
		}
		for _, f := range pkg.Files {
			if !seen[f.Path] {
				seen[f.Path] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// embeddedTypeIdent returns the type name ident of an embedded field.
func embeddedTypeIdent(expr ast.Expr) *ast.Ident {
	for {
		switch t := expr.(type) {
		case *ast.StarExpr:
			expr = t.X
		case *ast.IndexExpr:
			expr = t.X
		case *ast.IndexListExpr:
			expr = t.X
		case *ast.SelectorExpr:
			return t.Sel
		case *ast.Ident:
			return t
		default:
			return nil
		}
	}
}

// checkImportCycles returns an error when the planned edits leave the
// module's packages with an import cycle. It rebuilds the import graph
// from the final contents of every loaded file, so it sees imports added
// by moved code, consumers and stubs alike.
func checkImportCycles(cc *compileCtx) error {
	type fileState struct {
		dir     string
		syntax  *ast.File
		content string
	}
	files := make(map[string]fileState)
	for path, f := range cc.ix.FilesByPath {
		files[path] = fileState{dir: filepath.Dir(path), syntax: f.Syntax}
	}
	for _, fe := range cc.plan.Edits {
		if fe.IsDelete {
			delete(files, fe.Path)
			continue
		}
		files[fe.Path] = fileState{dir: filepath.Dir(fe.Path), content: fe.Content}
	}

	graph := make(map[string]map[string]bool)
	for _, path := range sortedKeys(files) {
		fs := files[path]
		syntax := fs.syntax
		if syntax == nil {
			var err error
			syntax, err = parser.ParseFile(token.NewFileSet(), path, fs.content, parser.ImportsOnly)
			if err != nil {
				continue
			}
		}
		// External test packages and ignored generators may import the
		// package in their directory.
		if cc.otherPackage(syntax.Name.Name, fs.dir) {
			continue
		}
		from := cc.cachedImportPath(fs.dir)
		if from == "" {
			continue
		}
		if graph[from] == nil {
			graph[from] = make(map[string]bool)
		}
		for _, imp := range syntax.Imports {
			graph[from][importPath(imp)] = true
		}
	}

	const (
		unvisited = iota
		active
		done
	)
	state := make(map[string]int)
	var stack []string
	var visit func(pkg string) []string
	visit = func(pkg string) []string {
		state[pkg] = active
		stack = append(stack, pkg)
		for _, dep := range sortedKeys(graph[pkg]) {
			if _, internal := graph[dep]; !internal {
				continue
			}
			switch state[dep] {
			case active:
				i := slices.Index(stack, dep)
				return append(slices.Clone(stack[i:]), dep)
			case unvisited:
				if cycle := visit(dep); cycle != nil {
					return cycle
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[pkg] = done
		return nil
	}
	for _, pkg := range sortedKeys(graph) {
		if state[pkg] != unvisited {
			continue
		}
		if cycle := visit(pkg); cycle != nil {
			return fmt.Errorf("import cycle not allowed: %s", strings.Join(cycle, " -> "))
		}
	}
	return nil
}

// checkLocalCaptures returns an error when a reference to a package-scope
// declaration would, after the run, be spelled as a bare name that a
// local declaration in scope at that point shadows. This happens when the
// declaration is renamed to the local's name, or when a qualified
// reference loses its qualifier because the code and the declaration end
// up in the same package. Either way the result compiles but refers to the
// local. It also rejects references that become qualified with the name
// of an import the file already has when a local of that name is in scope.
func checkLocalCaptures(cc *compileCtx) error {
	ix := cc.ix
	scopes := make(map[localScopeKey][]posRange)

	// observer returns the file the code at id will live in, and
	// whether that code moves.
	observer := func(id *mast.Ident) (string, bool) {
		off := ix.Fset.Position(id.Ident.Pos()).Offset
		for _, rr := range cc.resolved {
			s := cc.spans[rr]
			if s != nil && rr.isCrossFileMove() && s.File == id.File && off >= s.Start && off < s.End {
				return rr.TargetFile, true
			}
		}
		return id.File.Path, false
	}

	// captured returns the local declaration of name in scope at id.
	captured := func(id *mast.Ident, name string) (token.Pos, bool) {
		key := localScopeKey{file: id.File.Syntax, name: name}
		ranges, ok := scopes[key]
		if !ok {
			ranges = localScopes(id.File.Syntax, name, cc.localNames)
			scopes[key] = ranges
		}
		pos := id.Ident.Pos()
		for _, r := range ranges {
			if pos >= r.start && pos < r.end {
				return r.decl, true
			}
		}
		return token.NoPos, false
	}

	check := func(grp *mast.Group, id *mast.Ident, ctx string) error {
		if id.Kind != mast.IdentUse || id.File == nil || !grp.IsPackageScope() {
			return nil
		}
		rr := cc.reloByGroup[grp]
		kind := grp.Kind
		if rr != nil {
			kind = rr.targetKind()
		}
		switch kind {
		case mast.ObjectFunc, mast.ObjectConst, mast.ObjectVar, mast.ObjectTypeName:
		default:
			return nil
		}
		def := grp.DefIdent()
		if def == nil || def.File == nil {
			return nil
		}
		name, groupDir := grp.Name, filepath.Dir(def.File.Path)
		if rr != nil {
			name, groupDir = rr.TargetName, rr.TargetDir
		}
		obsFile, moved := observer(id)
		// An unqualified use from another package goes through a dot
		// import and stays unqualified, so it can also be captured by
		// a package-scope declaration of that package.
		dotImported := !moved && id.Qualifier == nil && id.File.Pkg != def.File.Pkg &&
			groupDir == filepath.Dir(def.File.Path)
		if dotImported && name != id.Ident.Name {
			if decl := packageScopeDecl(id.File.Pkg, name); decl.IsValid() {
				return fmt.Errorf("rename of %q to %q would be captured by a declaration at %v in a package that dot-imports it",
					grp.Name, name, ix.Fset.Position(decl))
			}
		}
		if !dotImported && (groupDir != filepath.Dir(obsFile) ||
			(!moved && strings.HasSuffix(id.File.Syntax.Name.Name, "_test"))) {
			// The reference ends up qualified. Import naming picks a
			// name no local shadows at the use site, importing the
			// path again when the file's existing name is shadowed.
			return nil
		}
		// A detached method's call sites drop their receiver, so
		// t.Start() becomes the bare Start(t) even without a rename.
		detached := rr != nil && rr.Relo.Detach
		if name == id.Ident.Name && id.Qualifier == nil && !detached {
			return nil // spelling unchanged
		}
		if decl, ok := captured(id, name); ok {
			if detached && ctx == "" {
				return fmt.Errorf("detached call to %q would be captured by a local declaration at %v",
					name, ix.Fset.Position(decl))
			}
			if ctx != "" {
				return fmt.Errorf("reference to %q in %q would be captured by a local declaration at %v",
					name, ctx, ix.Fset.Position(decl))
			}
			return fmt.Errorf("rename of %q to %q would be captured by a local declaration at %v",
				grp.Name, name, ix.Fset.Position(decl))
		}
		return nil
	}

	// Uses of every renamed or moved declaration.
	for _, rr := range cc.resolved {
		for _, id := range rr.Group.Idents {
			if err := check(rr.Group, id, ""); err != nil {
				return err
			}
		}
	}

	// References inside moved code, which may lose their qualifier.
	for _, rr := range cc.resolved {
		s := cc.spans[rr]
		if s == nil || !rr.isCrossPackageMove() {
			continue
		}
		var err error
		walkRange(rr.File.Syntax, ix.Fset, s.Start, s.End, func(n ast.Node) {
			ident, ok := n.(*ast.Ident)
			if !ok || err != nil {
				return
			}
			grp := ix.Group(ident)
			if grp == nil || cc.reloByGroup[grp] != nil {
				return
			}
			if id := grp.FindIdent(ident, mast.IdentUse); id != nil {
				err = check(grp, id, rr.Group.Name)
			}
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// packageScopeDecl returns the position of a package-scope declaration
// of name in pkg, or token.NoPos.
func packageScopeDecl(pkg *mast.Package, name string) token.Pos {
	if pkg == nil {
		return token.NoPos
	}
	for _, f := range pkg.Files {
		for _, decl := range f.Syntax.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv != nil {
				continue
			}
			for _, id := range topLevelDefIdents(decl) {
				if id.Name == name {
					return id.Pos()
				}
			}
		}
	}
	return token.NoPos
}

// checkFileScopeClashes returns an error when a declaration renamed or
// moved into a package takes a name that a file of that package imports,
// which the compiler rejects, or a predeclared name such as len that
// code in the package uses, which would then refer to the declaration.
func checkFileScopeClashes(cc *compileCtx) error {
	ix := cc.ix
	for _, rr := range cc.resolved {
		if rr.File == nil || (rr.TargetName == rr.Group.Name && !rr.isCrossPackageMove()) {
			continue
		}
		switch rr.targetKind() {
		case mast.ObjectFunc, mast.ObjectConst, mast.ObjectVar, mast.ObjectTypeName:
		default:
			continue
		}
		if !rr.Group.IsPackageScope() {
			continue
		}
		name := rr.TargetName

		type region struct {
			file       *ast.File
			start, end token.Pos
		}
		var regions []region
		for _, path := range sortedKeys(ix.FilesByPath) {
			f := ix.FilesByPath[path]
			if filepath.Dir(path) != rr.TargetDir || strings.HasSuffix(f.Syntax.Name.Name, "_test") {
				continue
			}
			for _, imp := range f.Syntax.Imports {
				impName := packageNameForImport(ix, importPath(imp))
				if imp.Name != nil {
					impName = imp.Name.Name
				}
				if impName == name {
					return fmt.Errorf("name collision: %q is also the name of an import in %q",
						name, path)
				}
			}
			regions = append(regions, region{f.Syntax, f.Syntax.Pos(), f.Syntax.End()})
		}
		if types.Universe.Lookup(name) == nil {
			continue
		}
		for _, other := range cc.resolved {
			s := cc.spans[other]
			if s != nil && other.TargetDir == rr.TargetDir && other.isCrossPackageMove() {
				tf := ix.Fset.File(other.File.Syntax.Pos())
				regions = append(regions, region{other.File.Syntax, tf.Pos(s.Start), tf.Pos(s.End)})
			}
		}
		for _, r := range regions {
			if use := predeclaredUse(ix, r.file, r.start, r.end, name); use.IsValid() {
				return fmt.Errorf("name collision: %q would shadow the predeclared %q used at %v",
					name, name, ix.Fset.Position(use))
			}
		}
	}
	return nil
}

// checkPredeclaredCaptures returns an error when code moved into another
// package refers to a predeclared identifier such as len or any that the
// destination package declares itself. After the move the reference
// would bind to that declaration instead.
func checkPredeclaredCaptures(cc *compileCtx) error {
	ix := cc.ix
	for _, rr := range cc.resolved {
		s := cc.spans[rr]
		if s == nil || !rr.isCrossPackageMove() {
			continue
		}
		var targetDecls []ast.Decl
		for _, path := range sortedKeys(ix.FilesByPath) {
			f := ix.FilesByPath[path]
			if filepath.Dir(path) == rr.TargetDir && !strings.HasSuffix(f.Syntax.Name.Name, "_test") {
				targetDecls = append(targetDecls, f.Syntax.Decls...)
			}
		}
		if len(targetDecls) == 0 {
			continue
		}
		tf := ix.Fset.File(rr.File.Syntax.Pos())
		checked := make(map[string]bool)
		for _, name := range universeNamesIn(ix, rr.File.Syntax, tf.Pos(s.Start), tf.Pos(s.End)) {
			if checked[name] {
				continue
			}
			checked[name] = true
			for _, decl := range targetDecls {
				if nameConflicts(decl, name) {
					return fmt.Errorf("moved decl %q uses the predeclared %q, which %q declares at %v",
						rr.Group.Name, name, filepath.Base(rr.TargetDir), ix.Fset.Position(decl.Pos()))
				}
			}
		}
	}
	return nil
}

// universeNamesIn returns the predeclared identifiers referenced in
// [start, end) of file, in source order.
func universeNamesIn(ix *mast.Index, file *ast.File, start, end token.Pos) []string {
	var names []string
	selectors := make(map[*ast.Ident]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil || n.End() <= start || n.Pos() >= end {
			return false
		}
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.SelectorExpr:
			selectors[n.Sel] = true
		case *ast.Ident:
			if !selectors[n] && n.Pos() >= start && ix.Group(n) == nil && types.Universe.Lookup(n.Name) != nil {
				names = append(names, n.Name)
			}
		}
		return true
	})
	return names
}

// predeclaredUse returns the position of a reference to the predeclared
// identifier name in [start, end) of file, or token.NoPos. Identifiers
// that mast links to a declaration are not predeclared references, and
// neither are selectors.
func predeclaredUse(ix *mast.Index, file *ast.File, start, end token.Pos, name string) token.Pos {
	found := token.NoPos
	selectors := make(map[*ast.Ident]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		if found.IsValid() || n == nil || n.End() <= start || n.Pos() >= end {
			return false
		}
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.SelectorExpr:
			selectors[n.Sel] = true
		case *ast.Ident:
			if n.Name == name && n != file.Name && !selectors[n] && n.Pos() >= start && ix.Group(n) == nil {
				found = n.Pos()
			}
		}
		return true
	})
	return found
}

type localScopeKey struct {
	file *ast.File
	name string
}

// posRange is the region in which a local declaration is visible.
type posRange struct {
	decl       token.Pos
	start, end token.Pos
}

// localScopes returns the regions of file in which a function-local
// declaration of name is in scope. It follows the Go scoping rules for
// parameters, results, receivers, type parameters, short variable
// declarations, var/const/type declarations, range variables and
// type-switch bindings.
func localScopes(file *ast.File, name string, renamed map[*ast.Ident]string) []posRange {
	var out []posRange
	var stack []ast.Node

	// scopeEnd is the end of the innermost block-like node on the stack.
	scopeEnd := func() token.Pos {
		for i := len(stack) - 1; i >= 0; i-- {
			switch n := stack[i].(type) {
			case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause, *ast.IfStmt,
				*ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt,
				*ast.SelectStmt, *ast.FuncLit, *ast.FuncDecl:
				return n.End()
			}
		}
		return token.NoPos
	}
	add := func(id *ast.Ident, start, end token.Pos) {
		if id != nil && cmp.Or(renamed[id], id.Name) == name && end.IsValid() {
			out = append(out, posRange{decl: id.Pos(), start: start, end: end})
		}
	}
	addFields := func(fl *ast.FieldList, start, end token.Pos) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, id := range f.Names {
				add(id, start, end)
			}
		}
	}
	addFunc := func(recv *ast.FieldList, ft *ast.FuncType, body *ast.BlockStmt) {
		if body == nil {
			return
		}
		addFields(recv, body.Pos(), body.End())
		addFields(ft.Params, body.Pos(), body.End())
		addFields(ft.Results, body.Pos(), body.End())
	}

	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		switch n := n.(type) {
		case *ast.TypeSpec:
			addFields(n.TypeParams, n.Name.End(), n.End())
		case *ast.FuncDecl:
			addFields(n.Type.TypeParams, n.Name.End(), n.End())
			if n.Recv != nil && len(n.Recv.List) > 0 {
				for _, arg := range typeArgExprs(n.Recv.List[0].Type) {
					id, _ := arg.(*ast.Ident)
					add(id, n.Recv.End(), n.End())
				}
			}
			addFunc(n.Recv, n.Type, n.Body)
		case *ast.FuncLit:
			addFunc(nil, n.Type, n.Body)
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE && len(stack) > 0 {
				if _, ok := stack[len(stack)-1].(*ast.TypeSwitchStmt); !ok {
					for _, lhs := range n.Lhs {
						id, _ := lhs.(*ast.Ident)
						add(id, n.End(), scopeEnd())
					}
				}
			}
		case *ast.DeclStmt:
			gd := n.Decl.(*ast.GenDecl)
			for _, spec := range gd.Specs {
				switch sp := spec.(type) {
				case *ast.ValueSpec:
					for _, id := range sp.Names {
						add(id, sp.End(), scopeEnd())
					}
				case *ast.TypeSpec:
					add(sp.Name, sp.Name.Pos(), scopeEnd())
				}
			}
		case *ast.RangeStmt:
			if n.Tok == token.DEFINE {
				key, _ := n.Key.(*ast.Ident)
				value, _ := n.Value.(*ast.Ident)
				add(key, n.Body.Pos(), n.Body.End())
				add(value, n.Body.Pos(), n.Body.End())
			}
		case *ast.TypeSwitchStmt:
			if as, ok := n.Assign.(*ast.AssignStmt); ok && len(as.Lhs) == 1 {
				id, _ := as.Lhs[0].(*ast.Ident)
				add(id, n.Body.Pos(), n.Body.End())
			}
		}
		stack = append(stack, n)
		return true
	})
	return out
}
