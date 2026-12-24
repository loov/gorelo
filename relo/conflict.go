package relo

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"

	"github.com/loov/gorelo/internal/buildtags"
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
		if err := compatibleTarget(filepath.Base(fm.move.From), fm.srcFile, fm.srcFile.BuildTag, target, tags[target]); err != nil {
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
			srcTag := rr.File.BuildTag
			if srcTag != tag {
				srcTag = declBuildTag(rr.File)
			}
			if err := compatibleTarget(rr.Group.Name, rr.File, srcTag, target, tag); err != nil {
				return err
			}
		}
	}
	return nil
}

func compatibleTarget(name string, src *mast.File, srcTag, target, tag string) error {
	if !isTestFile(src.Path) && isTestFile(target) {
		return fmt.Errorf("cannot move %q from %q into test file %q", name, filepath.Base(src.Path), filepath.Base(target))
	}
	if srcTag != tag {
		return fmt.Errorf("cannot move %q from %q (build constraint %q) into %q (build constraint %q)",
			name, filepath.Base(src.Path), srcTag, filepath.Base(target), tag)
	}
	return nil
}

// declBuildTag returns the build constraint that a declaration from f
// needs in another file. It leaves out the cgo term that importing "C"
// adds: a declaration that uses C takes the import, and with it the
// term, along.
func declBuildTag(f *mast.File) string {
	if f.Syntax == nil {
		return f.BuildTag
	}
	for _, imp := range f.Syntax.Imports {
		if imp.Path.Value == `"C"` {
			header := f.Src[:f.Syntax.Package-f.Syntax.FileStart]
			return mast.BuildTag(f.Path, append(slices.Clip(header), "package p\n"...))
		}
	}
	return f.BuildTag
}

// detectConflicts checks for naming and movement conflicts (phase 5).
func detectConflicts(cc *compileCtx) error {
	ix, resolved := cc.ix, cc.resolved
	plan := cc.plan

	// Check naming conflicts in target packages: every name placed into
	// a directory must be free there once the whole plan has run.
	type targetEntry struct {
		pkgName  string
		name     string
		buildTag string
		rr       *resolvedRelo
	}
	byTargetDir := make(map[string][]targetEntry)
	for _, rr := range resolved {
		if !holdsPackageName(rr.targetKind(), rr.TargetName) || isRemoval(rr) {
			continue
		}
		tag := ""
		if rr.File != nil {
			tag = rr.File.BuildTag
		}
		byTargetDir[rr.TargetDir] = append(byTargetDir[rr.TargetDir], targetEntry{
			pkgName:  cc.targetPkgName(rr),
			name:     rr.TargetName,
			buildTag: tag,
			rr:       rr,
		})
	}

	// Check for inter-relo collisions: two different relos with the same
	// TargetName going to the same package.
	for _, dir := range sortedKeys(byTargetDir) {
		entries := byTargetDir[dir]
		for i := range entries {
			for j := i + 1; j < len(entries); j++ {
				if entries[i].name != entries[j].name || entries[i].pkgName != entries[j].pkgName {
					continue
				}
				if entries[i].rr.Group == entries[j].rr.Group {
					continue
				}
				if !constraintsMayOverlap(entries[i].buildTag, entries[j].buildTag) {
					continue
				}
				return fmt.Errorf("name collision: multiple declarations named %q end up in %q",
					entries[i].name, dir)
			}
		}
	}

	// Check against the declarations that still hold a name in the
	// target package after the run.
	finalDecls := make(map[[2]string]map[string][]finalDecl)
	for _, dir := range sortedKeys(byTargetDir) {
		for _, entry := range byTargetDir[dir] {
			pkgName := entry.pkgName
			if pkgName == "" {
				continue
			}
			key := [2]string{dir, pkgName}
			decls, ok := finalDecls[key]
			if !ok {
				decls = cc.finalPackageDecls(dir, pkgName)
				finalDecls[key] = decls
			}
			for _, fd := range decls[entry.name] {
				if (fd.group == entry.rr.Group && fd.file == entry.rr.File) || !constraintsMayOverlap(entry.buildTag, fd.file.BuildTag) {
					continue
				}
				return fmt.Errorf("name collision: %q already exists in %q",
					entry.name, fd.file.Path)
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
		if rr.File == nil || rr.enclosingDecl() == nil || !rr.isCrossFileMove() || isRemoval(rr) {
			continue
		}
		if rr.Group.Kind == mast.ObjectFunc && rr.Group.Name == "init" && rr.TargetName == "init" &&
			!rr.isCrossPackageMove() && reordersInit(cc, rr) {
			plan.Warnings.addAtf(rr, ix, "moving init may change the execution order of init functions")
		}
		if rr.Group.Kind == mast.ObjectVar && initializerCalls(rr) {
			plan.Warnings.addAtf(rr, ix, "moving var %q may change the initialization order of calls or receives", rr.Group.Name)
		}
		if declDirective(rr.Decl, rr.DefIdent.Ident, "go:embed") {
			plan.Warnings.addAtf(rr, ix,
				"moved decl %q has a //go:embed directive", rr.Group.Name)
		}
		if declDirective(rr.Decl, rr.DefIdent.Ident, "go:generate") {
			plan.Warnings.addAtf(rr, ix,
				"moved decl %q has a //go:generate directive", rr.Group.Name)
		}
	}

	// Warn about cross-package moves referencing unexported symbols or
	// symbols in package main that stay behind.
	checkCrossPkgRefs(cc)

	return nil
}

// checkCrossPkgRefs warns when a declaration being moved cross-package
// references unexported package-scope symbols or symbols in package main
// that do not end up in the same package as the moved code.
func checkCrossPkgRefs(cc *compileCtx) {
	ix := cc.ix
	for _, rr := range cc.resolved {
		if !rr.isCrossPackageMove() {
			continue
		}

		s := cc.spans[rr]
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
			if grp == nil || warned[grp] {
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
			name, dir := cmp.Or(cc.targetNames[grp], grp.Name), srcPkgDir(grp)
			if other := cc.relocationFor(grp, rr.File); other != nil {
				dir = other.TargetDir
			}
			if dir == rr.TargetDir {
				return
			}

			warned[grp] = true
			if srcPkg.Name == "main" {
				cc.plan.Warnings.addAtf(rr, ix,
					"moved decl %q references %q which stays in package main (main cannot be imported)",
					rr.Group.Name, name)
			} else if !token.IsExported(name) {
				cc.plan.Warnings.addAtf(rr, ix,
					"moved decl %q references unexported %q which is not in the move set",
					rr.Group.Name, name)
			}
		})
	}
}

// srcPkgDir returns the directory of grp's definition.
func srcPkgDir(grp *mast.Group) string {
	if def := grp.DefIdent(); def != nil && def.File != nil {
		return filepath.Dir(def.File.Path)
	}
	return ""
}

// constraintsMayOverlap returns true if two build constraints could coexist.
func constraintsMayOverlap(a, b string) bool {
	a, b = extractConstraintTag(a), extractConstraintTag(b)
	if a == "" || b == "" || a == b {
		return true
	}
	if a == "!"+b || b == "!"+a {
		return false
	}
	if a == "unix" && buildtags.KnownOS[b] {
		return buildtags.IsUnix(b)
	}
	if b == "unix" && buildtags.KnownOS[a] {
		return buildtags.IsUnix(a)
	}
	if buildtags.KnownOS[a] && buildtags.KnownOS[b] {
		return buildtags.MatchOS(a, b) || buildtags.MatchOS(b, a)
	}
	return !buildtags.KnownArch[a] || !buildtags.KnownArch[b]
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
			if other := cc.byDef[definition{cc.ix.Group(fd.Name), file}]; other != nil {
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

// declDirective reports whether the part of decl that defines def
// carries a comment with the given directive: the doc of a function, or
// the doc of the spec holding def together with the doc of the group
// when that spec is its only one. A nil def checks every spec.
func declDirective(decl ast.Decl, def *ast.Ident, directive string) bool {
	var docs []*ast.CommentGroup
	switch d := decl.(type) {
	case *ast.FuncDecl:
		docs = append(docs, d.Doc)
	case *ast.GenDecl:
		if len(d.Specs) == 1 {
			docs = append(docs, d.Doc)
		}
		for _, spec := range d.Specs {
			if def != nil && (def.Pos() < spec.Pos() || def.Pos() >= spec.End()) {
				continue
			}
			switch s := spec.(type) {
			case *ast.TypeSpec:
				docs = append(docs, s.Doc)
			case *ast.ValueSpec:
				docs = append(docs, s.Doc)
			}
		}
	}
	prefix := "//" + directive
	for _, doc := range docs {
		if doc == nil {
			continue
		}
		for _, c := range doc.List {
			if strings.HasPrefix(c.Text, prefix) {
				return true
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
		isStruct := true
		switch rr.targetKind() {
		case mast.ObjectTypeName:
			// A renamed embedded type also renames its implicit struct field.
			embeds.init(cc)
			for _, owner := range embeds.embedders[rr.Group] {
				members := embeds.types[owner].members
				if !slices.ContainsFunc(members, func(id *ast.Ident) bool {
					return cc.ix.Group(id) == rr.Group
				}) {
					continue
				}
				for _, id := range members {
					if cc.ix.Group(id) != rr.Group && memberName(cc, id) == rr.TargetName {
						return fmt.Errorf("name collision: type %q already has a field or method named %q",
							owner.Name, rr.TargetName)
					}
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
				typeName, fields, isStruct = enclosingMemberList(rr.File.Syntax, rr.DefIdent.Ident)
			} else {
				fields = typeMemberList(cc, rr, typeName)
			}
		case mast.ObjectField:
			typeName, fields, isStruct = enclosingMemberList(rr.File.Syntax, rr.DefIdent.Ident)
		default:
			continue
		}

		var members []*ast.Ident
		if fields != nil {
			for _, f := range fields.List {
				if len(f.Names) == 0 {
					// An embedded struct field is a member; an embedded
					// interface only contributes its methods.
					if id := embeddedTypeIdent(f.Type); id != nil && isStruct {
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
			name := memberName(cc, id)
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
	var byDef map[*ast.Ident]*resolvedRelo
	for _, rr := range cc.resolved {
		if rr.File == nil || rr.isCrossPackageMove() ||
			!token.IsExported(rr.Group.Name) || token.IsExported(rr.TargetName) {
			continue
		}
		if byDef == nil {
			byDef = relosByDefIdent(cc.resolved)
		}
		for _, id := range rr.Group.Idents {
			if id.Kind != mast.IdentUse || id.File == nil {
				continue
			}
			samePkg := id.File.Pkg == rr.File.Pkg
			if dir, moves := useFinalDir(byDef, id); moves {
				samePkg = dir == "" || dir == rr.TargetDir
			}
			if !samePkg {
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
// The match is by name. It ignores signatures, receiver kinds, embedded
// interface requirements and ambiguity between promoted methods, so it
// can refuse a rename that would have been safe.
func checkInterfaceMethodRenames(cc *compileCtx) error {
	var methods map[string][]*ast.Ident // "pkg.Type" -> method names
	for _, rr := range cc.resolved {
		if rr.targetKind() != mast.ObjectMethod || rr.TargetName == rr.Group.Name ||
			rr.File == nil || rr.Relo.MethodOf != "" || findMethodReceiverType(rr) != "" {
			continue
		}
		ifaceName, list, _ := enclosingMemberList(rr.File.Syntax, rr.DefIdent.Ident)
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
			var embeds embedIndex
			embeds.init(cc)
			methods = make(map[string][]*ast.Ident)
			for typ, info := range embeds.types {
				if !info.isInterface && !info.isAlias {
					methods[typ.Pkg+"."+typ.Name] = embeds.methodSet(cc.ix, typ)
				}
			}
		}

		var impls []string
		for _, key := range sortedKeys(methods) {
			var match *ast.Ident
			found := 0
			for _, name := range need {
				for _, id := range methods[key] {
					if id.Name == name && (token.IsExported(name) || cc.ix.Group(id).Pkg == rr.Group.Pkg) {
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
			if memberName(cc, match) == rr.TargetName {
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

// memberName returns the name a member has after the run, or "" if
// it no longer belongs to the type.
func memberName(cc *compileCtx, id *ast.Ident) string {
	grp := cc.ix.Group(id)
	if grp != nil && grp.Kind == mast.ObjectMethod {
		if def := grp.FindIdent(id, mast.IdentDef); def != nil {
			rr := cc.byDef[definition{grp, def.File}]
			if rr != nil && (isRemoval(rr) || rr.Relo.Detach) {
				return ""
			}
		}
	}
	return cmp.Or(cc.targetNames[grp], id.Name)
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
	isAlias     bool
	isInterface bool
	members     []*ast.Ident // fields, embedded field names, methods
	embeds      []*mast.Group
}

// methodSet lists methods in breadth-first order, so a direct method
// takes precedence over a promoted method of the same name.
func (ei *embedIndex) methodSet(ix *mast.Index, typ *mast.Group) []*ast.Ident {
	var methods []*ast.Ident
	seen := make(map[*mast.Group]bool)
	queue := []*mast.Group{typ}
	for len(queue) > 0 {
		t := queue[0]
		queue = queue[1:]
		info := ei.types[t]
		if seen[t] || info == nil {
			continue
		}
		seen[t] = true
		for _, id := range info.members {
			if g := ix.Group(id); g != nil && g.Kind == mast.ObjectMethod {
				methods = append(methods, id)
			}
		}
		queue = append(queue, info.embeds...)
	}
	return methods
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
	link := func(grp *mast.Group, id *ast.Ident) {
		tm := get(grp)
		if eg := cc.ix.Group(id); eg != nil && eg.Kind == mast.ObjectTypeName && !slices.Contains(tm.embeds, eg) {
			tm.embeds = append(tm.embeds, eg)
			ei.embedders[eg] = append(ei.embedders[eg], grp)
		}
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
				if grp == nil {
					continue
				}
				// An embedded alias keeps its own field name but promotes
				// the members of the type it names.
				if ts.Assign.IsValid() {
					if id := embeddedTypeIdent(ast.Unparen(ts.Type)); id != nil {
						get(grp).isAlias = true
						link(grp, id)
						continue
					}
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
				tm.isInterface = !isStruct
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
					link(grp, id)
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
// interface type containing ident, the name of the type it declares when
// that type literal is the whole of a package-level type spec, and
// whether it is a struct.
func enclosingMemberList(file *ast.File, ident *ast.Ident) (string, *ast.FieldList, bool) {
	var typeName string
	var list *ast.FieldList
	var specName string
	isStruct := false
	local := false
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil || ident.Pos() < n.Pos() || ident.Pos() >= n.End() {
			return false
		}
		switch t := n.(type) {
		case *ast.BlockStmt:
			// A type declared in a function body has no methods and is
			// not the package-level type of the same name.
			local = true
		case *ast.TypeSpec:
			specName = t.Name.Name
			if local {
				specName = ""
			}
			if _, ok := t.Type.(*ast.StructType); !ok {
				if _, ok := t.Type.(*ast.InterfaceType); !ok {
					specName = ""
				}
			}
		case *ast.StructType:
			typeName, list, specName, isStruct = specName, t.Fields, "", true
		case *ast.InterfaceType:
			typeName, list, specName, isStruct = specName, t.Methods, "", false
		}
		return true
	})
	return typeName, list, isStruct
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

// packageFiles returns every loaded file of rr's package, including its
// in-package test files.
func packageFiles(cc *compileCtx, rr *resolvedRelo) []*mast.File {
	for _, pkg := range cc.ix.Pkgs {
		if pkg.Path == rr.Group.Pkg {
			return pkg.Files
		}
	}
	return nil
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
		tag     string
		syntax  *ast.File
		content string
	}
	files := make(map[string]fileState)
	for path, f := range cc.ix.FilesByPath {
		files[path] = fileState{dir: filepath.Dir(path), tag: f.BuildTag, syntax: f.Syntax}
	}
	for _, fe := range cc.plan.Edits {
		if fe.IsDelete {
			delete(files, fe.Path)
			continue
		}
		files[fe.Path] = fileState{dir: filepath.Dir(fe.Path), tag: mast.BuildTag(fe.Path, []byte(fe.Content)), content: fe.Content}
	}

	type edge struct {
		from, to string
		tag      string
		test     bool
	}
	var edges []edge
	// Import pruning can remove a name when its last use moves out.
	// Compare new declarations against the imports left after assembly.
	type packageKey struct{ dir, name string }
	newNames := make(map[packageKey]map[string]bool)
	for _, rr := range cc.resolved {
		if introducesPackageName(rr) {
			key := packageKey{rr.TargetDir, cc.targetPkgName(rr)}
			if newNames[key] == nil {
				newNames[key] = make(map[string]bool)
			}
			newNames[key][rr.TargetName] = true
		}
	}
	all := make(importGraph)
	for _, path := range sortedKeys(files) {
		fs := files[path]
		syntax := fs.syntax
		if syntax == nil {
			var err error
			syntax, err = parser.ParseFile(token.NewFileSet(), path, fs.content, parser.ImportsOnly)
			if err != nil {
				return fmt.Errorf("planned edit does not parse: %w", err)
			}
		}
		if names := newNames[packageKey{fs.dir, syntax.Name.Name}]; names != nil {
			for _, imp := range syntax.Imports {
				var name string
				if imp.Name != nil {
					name = imp.Name.Name
				} else {
					name = packageNameForImport(cc.ix, importPath(imp))
				}
				if names[name] {
					return fmt.Errorf("name collision: %q is also the name of an import in %q", name, path)
				}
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
		for _, imp := range syntax.Imports {
			to := importPath(imp)
			all.add(from, to)
			edges = append(edges, edge{from, to, fs.tag, isTestFile(path)})
		}
	}

	// Most modules are acyclic even with all files included. Only
	// enumerate configurations when the combined graph has a cycle.
	if all.check() == nil {
		return nil
	}
	var exprs []constraint.Expr
	index := make(map[string]int)
	for _, e := range edges {
		if _, ok := index[e.tag]; ok || e.tag == "" || all[e.to] == nil {
			continue
		}
		expr, err := constraint.Parse("//go:build " + e.tag)
		if err != nil {
			return err
		}
		index[e.tag] = len(exprs)
		exprs = append(exprs, expr)
	}
	configs, err := configsForTags(exprs)
	if err != nil {
		return err
	}
	for _, cfg := range configs {
		if len(cfg.selection) != len(exprs) {
			continue // the user's extra host build has no explicit selection
		}
		graph, tests := make(importGraph), make(importGraph)
		for _, e := range edges {
			if all[e.to] == nil || e.tag != "" && cfg.selection[index[e.tag]] == 0 {
				continue
			}
			if e.test {
				tests.add(e.from, e.to)
			} else {
				graph.add(e.from, e.to)
			}
		}
		if err := graph.check(); err != nil {
			return err
		}
		// In-package tests see their own test files, but imported
		// packages contribute only their ordinary files.
		for _, pkg := range sortedKeys(tests) {
			ordinary := graph[pkg]
			for dep := range ordinary {
				tests.add(pkg, dep)
			}
			graph[pkg] = tests[pkg]
			if err := graph.check(pkg); err != nil {
				return err
			}
			graph[pkg] = ordinary
		}
	}
	return nil
}

type importGraph map[string]map[string]bool

func (graph importGraph) add(from, to string) {
	if graph[from] == nil {
		graph[from] = make(map[string]bool)
	}
	graph[from][to] = true
}

func (graph importGraph) check(roots ...string) error {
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
	if len(roots) == 0 {
		roots = sortedKeys(graph)
	}
	for _, pkg := range roots {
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
		rr := cc.relocationFor(grp, id.File)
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
		name, groupDir := cmp.Or(cc.targetNames[grp], grp.Name), filepath.Dir(def.File.Path)
		groupPkg := def.File.Syntax.Name.Name
		if rr != nil {
			groupDir = rr.TargetDir
			groupPkg = cc.targetPkgName(rr)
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
			(!moved && id.File.Syntax.Name.Name != groupPkg)) {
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
			if grp == nil || cc.targetNames[grp] != "" {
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

func introducesPackageName(rr *resolvedRelo) bool {
	if rr.File == nil || isRemoval(rr) || !rr.Group.IsPackageScope() || (rr.TargetName == rr.Group.Name && !rr.isCrossPackageMove() && !rr.Relo.Detach) {
		return false
	}
	switch rr.targetKind() {
	case mast.ObjectFunc, mast.ObjectConst, mast.ObjectVar, mast.ObjectTypeName:
		return true
	}
	return false
}

// checkFileScopeClashes rejects names that shadow a builtin in code
// that remains in or moves into the destination package.
func checkFileScopeClashes(cc *compileCtx) error {
	ix := cc.ix
	for _, rr := range cc.resolved {
		if !introducesPackageName(rr) || types.Universe.Lookup(rr.TargetName) == nil {
			continue
		}
		name := rr.TargetName

		type region struct {
			file       *ast.File
			start, end token.Pos
			skip       movedSpanIndex
		}
		var regions []region
		pkgName := cc.targetPkgName(rr)
		for _, path := range sortedKeys(ix.FilesByPath) {
			f := ix.FilesByPath[path]
			if filepath.Dir(path) != rr.TargetDir || f.Syntax.Name.Name != pkgName {
				continue
			}
			regions = append(regions, region{f.Syntax, f.Syntax.Pos(), f.Syntax.End(), cc.movedSpans})
		}
		for _, other := range cc.resolved {
			s := cc.spans[other]
			if s != nil && other.TargetDir == rr.TargetDir && other.isCrossFileMove() && !isRemoval(other) && cc.targetPkgName(other) == pkgName {
				tf := ix.Fset.File(other.File.Syntax.Pos())
				regions = append(regions, region{other.File.Syntax, tf.Pos(s.Start), tf.Pos(s.End), nil})
			}
		}
		for _, r := range regions {
			if use := predeclaredUse(ix, r.file, r.start, r.end, name, r.skip); use.IsValid() {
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
		pkgName := cc.targetPkgName(rr)
		if pkgName == "" {
			continue
		}
		targetDecls := cc.finalPackageDecls(rr.TargetDir, pkgName)
		tf := ix.Fset.File(rr.File.Syntax.Pos())
		checked := make(map[string]bool)
		for _, name := range universeNamesIn(ix, rr.File.Syntax, tf.Pos(s.Start), tf.Pos(s.End)) {
			if checked[name] {
				continue
			}
			checked[name] = true
			if fds := targetDecls[name]; len(fds) > 0 {
				return fmt.Errorf("moved decl %q uses the predeclared %q, which %q declares at %v",
					rr.Group.Name, name, filepath.Base(rr.TargetDir), ix.Fset.Position(fds[0].decl.Pos()))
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
func predeclaredUse(ix *mast.Index, file *ast.File, start, end token.Pos, name string, skip movedSpanIndex) token.Pos {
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
				pos := ix.Fset.PositionFor(n.Pos(), false)
				if !skip.Contains(pos.Filename, pos.Offset, pos.Offset+len(name)) {
					found = n.Pos()
				}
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
				// The binding of a type switch is scoped to its clauses.
				if ts, ok := stack[len(stack)-1].(*ast.TypeSwitchStmt); !ok || ts.Assign != n {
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
