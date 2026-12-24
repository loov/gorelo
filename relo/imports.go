package relo

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/loov/gorelo/internal/buildtags"
	"github.com/loov/gorelo/mast"
)

// importChange describes import modifications needed for a file.
// Existing is loaded lazily from the file's parsed AST on the first
// call to addImportEntryAt; Add accumulates new imports. Each entry's
// Alias field carries any explicit alias (from the source spec, the
// package's real name when it differs from the path basename, or
// collision resolution).
type importChange struct {
	Existing       []importEntry
	existingLoaded bool
	Add            []importEntry

	// used maps local name → import path for all entries in Existing and Add.
	// Maintained incrementally by loadExistingImports and addImportEntryAt.
	used map[string]string

	// reserved holds identifiers declared or referenced in the file (or
	// declared at package scope) that a new import must not be named
	// after, since they would shadow or clash with it.
	reserved map[string]bool
}

// importEntry is a single import to add.
type importEntry struct {
	Path  string
	Alias string
	// Dup marks a second import of a path the file already imports
	// under a name that is shadowed where this one is used.
	Dup bool
}

// importSet holds import changes organized by file.
type importSet struct {
	byFile map[string]*importChange
}

// warnNontransferableImports emits a warning for every dot or blank
// import in a source file that declarations move out of, once per
// source and target file. These imports cannot be auto-transferred to
// the destination; the user must reproduce them manually if the moved
// code relies on them. The exceptions are the blank imports of embed
// and unsafe that a moved //go:embed or //go:linkname directive
// requires; those are added to the destination. A file move takes its
// imports along and needs neither. It returns an error for a
// //go:embed declaration moving to another directory, since its
// patterns are relative to the source directory. A rename must also
// preserve the local name referenced by any //go:linkname directive.
func warnNontransferableImports(cc *compileCtx) error {
	ix, resolved, plan := cc.ix, cc.resolved, cc.plan
	// This is the first step of the import phase that adds imports.
	loadFileMoveImports(cc)

	type filePair struct{ source, target string }
	var pairs []filePair
	first := make(map[filePair]*resolvedRelo)
	needs := make(map[filePair]map[string]bool)
	links := make(map[*mast.Package]map[string][]linkname)
	for _, rr := range resolved {
		if rr.File == nil {
			continue
		}
		if pkg := rr.File.Pkg; pkg != nil && (rr.Group.Kind == mast.ObjectFunc || rr.Group.Kind == mast.ObjectVar) {
			if links[pkg] == nil {
				links[pkg] = linknameFiles(pkg)
			}
			for _, link := range links[pkg][rr.Group.Name] {
				if !buildtags.Overlap(link.file.BuildTag, rr.File.BuildTag) {
					continue
				}
				target := cc.linknameTarget(link)
				if filepath.Base(target) == removedFile {
					continue
				}
				if isRemoval(rr) || rr.TargetName != rr.Group.Name || rr.Relo.MethodOf != "" || filepath.Dir(target) != rr.TargetDir {
					return fmt.Errorf("cannot change %q: referenced by //go:linkname in %s", rr.Group.Name, link.file.Path)
				}
			}
		}
		if isRemoval(rr) {
			continue
		}
		if !rr.isCrossFileMove() {
			continue
		}
		if rr.enclosingDecl() != nil && declDirective(rr.Decl, rr.DefIdent.Ident, "go:embed") && rr.isCrossPackageMove() {
			return fmt.Errorf("cannot move %q to another directory: its //go:embed patterns are relative to %q",
				rr.Group.Name, rr.SourceDir)
		}
		if rr.FromFileMove != nil {
			continue
		}
		key := filePair{rr.File.Path, rr.TargetFile}
		if first[key] == nil {
			first[key] = rr
			needs[key] = make(map[string]bool)
			pairs = append(pairs, key)
		}
		if rr.enclosingDecl() != nil {
			if declDirective(rr.Decl, rr.DefIdent.Ident, "go:embed") {
				needs[key]["embed"] = true
			}
			if declDirective(rr.Decl, rr.DefIdent.Ident, "go:linkname") {
				needs[key]["unsafe"] = true
			}
		}
	}
	for _, key := range pairs {
		rr := first[key]
		for _, p := range sortedKeys(needs[key]) {
			addBlankImport(cc.imports, ix, key.target, p)
		}
		for _, imp := range rr.File.Syntax.Imports {
			impPath := importPath(imp)
			localName := importLocalName(imp, impPath)
			switch {
			case localName == ".":
				plan.Warnings.addAtf(rr, ix,
					"moved decl %q uses dot import %s which cannot be automatically transferred",
					rr.Group.Name, imp.Path.Value)
			case localName == "_" && !needs[key][impPath]:
				plan.Warnings.addAtf(rr, ix,
					"moved decl %q has blank import %s for side effects which cannot be automatically transferred",
					rr.Group.Name, imp.Path.Value)
			}
		}
	}
	return nil
}

type linkname struct {
	file *mast.File
	pos  token.Pos
}

// A directive follows the span containing it, which need not be
// the declaration it names.
func (cc *compileCtx) linknameTarget(link linkname) string {
	for _, move := range cc.fmInfos {
		if move.srcFile == link.file {
			return move.move.To
		}
	}
	off := cc.ix.Fset.Position(link.pos).Offset
	for _, r := range cc.resolved {
		if r.File == link.file && r.isCrossFileMove() {
			if s := cc.spans[r]; s != nil && s.Start <= off && off < s.End {
				return r.TargetFile
			}
		}
	}
	return link.file.Path
}

// A //go:linkname directive can live apart from the declaration.
// Index local names once per package even when many names change.
func linknameFiles(pkg *mast.Package) map[string][]linkname {
	files := make(map[string][]linkname)
	for _, f := range pkg.Files {
		for _, group := range f.Syntax.Comments {
			for _, comment := range group.List {
				rest, ok := strings.CutPrefix(comment.Text, "//go:linkname ")
				if !ok {
					continue
				}
				if fields := strings.Fields(rest); len(fields) > 0 {
					files[fields[0]] = append(files[fields[0]], linkname{f, comment.Pos()})
				}
			}
		}
	}
	return files
}

// addBlankImport queues `import _ "impPath"` for filePath unless the
// file already imports impPath under any name. addImportEntryAt drops
// the blank import again if a named import of the path follows.
func addBlankImport(is *importSet, ix *mast.Index, filePath, impPath string) {
	ic := is.ensureFile(filePath)
	loadExistingImports(ic, ix, filePath)
	if ic.hasPath(impPath) {
		return
	}
	ic.Add = append(ic.Add, importEntry{Path: impPath, Alias: "_"})
}

// addImportEntryAt registers entry as an import to add to filePath and
// returns the local name the file will use for it. On the first call
// for a file, the file's pre-existing imports are loaded from the index
// into ic.Existing. When entry.Alias is empty and the package's real
// name (per ix.Pkgs) differs from the guess from its path, an explicit
// alias is set so the rewritten code's qualifier resolves. An entry
// without an explicit alias reuses an existing or queued import of the
// same path. If the desired local name is taken by another import or
// by a name in the file, a parent-prefixed alias or a numeric suffix
// is used. The names in site are declared at the use site and would
// shadow an import: an import of the path under such a name is not
// reused, and the path is imported again under a free name.
// applyImportsPass picks the entries up after assembly.
func addImportEntryAt(is *importSet, ix *mast.Index, filePath string, entry importEntry, site map[string]bool) string {
	ic := is.ensureFile(filePath)
	loadExistingImports(ic, ix, filePath)

	if entry.Alias == "" {
		if name, ok := ic.localNameOf(entry.Path, site); ok {
			return name
		}
		if real := packageNameForImport(ix, entry.Path); real != guessImportLocalName(entry.Path) {
			entry.Alias = real
		}
	}

	desired := importEntryLocalName(entry)
	if owner, exists := ic.used[desired]; exists && owner == entry.Path && !site[desired] {
		return desired // already imported (existing or queued)
	}
	taken := func(name string) bool {
		_, used := ic.used[name]
		return used || ic.reserved[name] || site[name]
	}
	if taken(desired) {
		alias := parentPrefixedName(entry.Path, desired)
		if alias == "" {
			alias = desired
		}
		if taken(alias) {
			base := alias
			for i := 2; ; i++ {
				alias = base + strconv.Itoa(i)
				if !taken(alias) {
					break
				}
			}
		}
		entry.Alias = alias
	}
	// A named import also serves a queued blank import of the path.
	ic.Add = slices.DeleteFunc(ic.Add, func(e importEntry) bool {
		return e.Path == entry.Path && e.Alias == "_"
	})
	// A path imported only as blank or dot also needs a second import.
	entry.Dup = ic.hasPath(entry.Path)
	ic.Add = append(ic.Add, entry)
	name := importEntryLocalName(entry)
	ic.used[name] = entry.Path
	return name
}

// hasPath reports whether impPath is already imported (or queued) in
// the file under any name.
func (ic *importChange) hasPath(impPath string) bool {
	for _, list := range [][]importEntry{ic.Existing, ic.Add} {
		for _, e := range list {
			if e.Path == impPath {
				return true
			}
		}
	}
	return false
}

// localNameOf returns the name under which impPath is already imported
// (or queued) in the file, skipping names in shadowed. Blank and dot
// imports do not count.
func (ic *importChange) localNameOf(impPath string, shadowed map[string]bool) (string, bool) {
	for _, list := range [][]importEntry{ic.Existing, ic.Add} {
		for _, e := range list {
			if e.Path != impPath {
				continue
			}
			if name := importEntryLocalName(e); name != "_" && name != "." && !shadowed[name] {
				return name, true
			}
		}
	}
	return "", false
}

// siteNames returns the names declared or referenced in the top-level
// declaration of file that contains pos. An import used at pos must
// not be known by any of them.
func (cc *compileCtx) siteNames(file *ast.File, pos token.Pos) map[string]bool {
	names := make(map[string]bool)
	for _, decl := range file.Decls {
		if decl.Pos() <= pos && pos < decl.End() {
			reserveNamesInRange(names, cc.ix, file, decl.Pos(), decl.End())
			for id, name := range cc.localNames {
				if decl.Pos() <= id.Pos() && id.Pos() < decl.End() {
					names[name] = true
				}
			}
			break
		}
	}
	return names
}

// packageNameForImport returns the actual package name for impPath if
// the package is in ix; otherwise the guess from the path's basename.
func packageNameForImport(ix *mast.Index, impPath string) string {
	if ix != nil {
		for _, pkg := range ix.Pkgs {
			if pkg.Path == impPath {
				return pkg.Name
			}
		}
	}
	return guessImportLocalName(impPath)
}

// loadExistingImports populates ic.Existing from the file's parsed
// imports (once per file).
func loadExistingImports(ic *importChange, ix *mast.Index, filePath string) {
	if ic.existingLoaded {
		return
	}
	ic.existingLoaded = true
	if ic.used == nil {
		ic.used = make(map[string]string)
	}
	if ic.reserved == nil {
		ic.reserved = make(map[string]bool)
	}
	if ix == nil {
		return
	}
	file := ix.FilesByPath[filePath]
	pkg := findPkgForDir(ix, filepath.Dir(filePath))
	if file != nil {
		pkg = file.Pkg
	}
	if pkg != nil {
		for _, f := range pkg.Files {
			reservePackageScopeNames(ic.reserved, f.Syntax)
		}
	}
	if file != nil {
		addFileImports(ic, ix, file)
	}
}

// loadFileMoveImports loads the imports of each file-move source into
// its target. The target is a new path, so loadExistingImports finds
// nothing there, yet after the move it holds the source's imports and
// an import added to it must not collide with them. It must run before
// any import is added.
func loadFileMoveImports(cc *compileCtx) {
	for _, info := range cc.fmInfos {
		ic := cc.imports.ensureFile(info.move.To)
		loadExistingImports(ic, cc.ix, info.move.To)
		addFileImports(ic, cc.ix, info.srcFile)
	}
}

// addFileImports records the imports of file in ic.Existing and
// reserves the names the file uses.
func addFileImports(ic *importChange, ix *mast.Index, file *mast.File) {
	reserveNamesInRange(ic.reserved, ix, file.Syntax, file.Syntax.Pos(), file.Syntax.End())
	// Existing entries are only consulted, never written back, so an
	// unaliased one records its real name as Alias.
	names := importNames(ix, file.Syntax)
	for _, imp := range file.Syntax.Imports {
		impPath := importPath(imp)
		ie := importEntry{Path: impPath}
		switch {
		case imp.Name != nil:
			ie.Alias = imp.Name.Name
		case names[impPath] != "":
			ie.Alias = names[impPath]
		default:
			ie.Alias = packageNameForImport(ix, impPath)
		}
		ic.Existing = append(ic.Existing, ie)
		ic.used[importEntryLocalName(ie)] = impPath
	}
}

// reserveSpanNames reserves the identifiers in [start, end) of file
// for imports added to filePath. Code moved into filePath brings its
// local names along, and a new import must not be shadowed by them.
func reserveSpanNames(is *importSet, ix *mast.Index, filePath string, file *ast.File, start, end token.Pos) {
	ic := is.ensureFile(filePath)
	loadExistingImports(ic, ix, filePath)
	reserveNamesInRange(ic.reserved, ix, file, start, end)
}

// reservePackageScopeNames adds the names of top-level declarations in
// file to reserved. An import may not share a name with them.
func reservePackageScopeNames(reserved map[string]bool, file *ast.File) {
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				reserved[d.Name.Name] = true
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch sp := spec.(type) {
				case *ast.TypeSpec:
					reserved[sp.Name.Name] = true
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						reserved[n.Name] = true
					}
				}
			}
		}
	}
}

// reserveNamesInRange adds to reserved the names of identifiers in
// [start, end) of file that denote types, functions, variables or
// constants, excluding selectors. This over-approximates the names in
// scope at any use site in the range: a local declared anywhere in it
// is reserved, which at worst gives an import an unnecessary alias.
func reserveNamesInRange(reserved map[string]bool, ix *mast.Index, file *ast.File, start, end token.Pos) {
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
			if selectors[n] || n.Pos() < start || n.End() > end {
				return true
			}
			grp := ix.Group(n)
			if grp == nil {
				if types.Universe.Lookup(n.Name) != nil {
					reserved[n.Name] = true
				}
				return true
			}
			switch grp.Kind {
			case mast.ObjectPackageName, mast.ObjectLabel, mast.ObjectField, mast.ObjectMethod:
				return true
			}
			reserved[n.Name] = true
		}
		return true
	})
}

// importNames maps the import paths that file references through a
// package-name qualifier to that qualifier. Unlike a guess from the
// path, it gives the real name of a package such as
// example.com/m/lru-cache declared as package lru.
func importNames(ix *mast.Index, file *ast.File) map[string]string {
	names := make(map[string]string)
	// A path may be imported under several names. Explicit aliases
	// are known from each spec. Prefer the implicit name whenever
	// available, regardless of which qualifier appears last.
	explicit := make(map[string]bool)
	for _, imp := range file.Imports {
		if imp.Name != nil {
			explicit[imp.Name.Name] = true
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		x, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		xg, g := ix.Group(x), ix.Group(sel.Sel)
		if xg == nil || xg.Kind != mast.ObjectPackageName || g == nil || g.Pkg == "" {
			return true
		}
		if !explicit[x.Name] || names[g.Pkg] == "" {
			names[g.Pkg] = x.Name
		}
		return true
	})
	return names
}

// importEntryLocalName returns the local name an import entry will be
// known by in the file (its alias if non-empty, else the guessed name).
func importEntryLocalName(e importEntry) string {
	if e.Alias != "" {
		return e.Alias
	}
	return guessImportLocalName(e.Path)
}

func (is *importSet) ensureFile(path string) *importChange {
	ic, ok := is.byFile[path]
	if !ok {
		ic = &importChange{}
		is.byFile[path] = ic
	}
	return ic
}

// findPkgForDir returns the non-test package whose files reside in dir, or nil.
func findPkgForDir(ix *mast.Index, dir string) *mast.Package {
	return buildPkgByDir(ix)[dir]
}

// buildPkgByDir builds a dir → *mast.Package map for all non-test packages.
func buildPkgByDir(ix *mast.Index) map[string]*mast.Package {
	m := make(map[string]*mast.Package, len(ix.Pkgs))
	for _, pkg := range ix.Pkgs {
		if len(pkg.Files) == 0 || strings.HasSuffix(pkg.Name, "_test") {
			continue
		}
		m[filepath.Dir(pkg.Files[0].Path)] = pkg
	}
	return m
}

// importPath returns the unquoted import path from an ImportSpec.
func importPath(imp *ast.ImportSpec) string {
	// Path.Value comes from a parsed AST, so it is always a valid
	// quoted string literal and Unquote cannot fail.
	p, _ := strconv.Unquote(imp.Path.Value)
	return p
}

// importLocalName returns the local name an import is known by.
func importLocalName(imp *ast.ImportSpec, impPath string) string {
	if imp.Name != nil {
		return imp.Name.Name
	}
	return guessImportLocalName(impPath)
}

// guessImportLocalName derives the package name from an import path.
// The result is always a valid identifier, except for an empty path,
// which gives "".
func guessImportLocalName(impPath string) string {
	if impPath == "" {
		return ""
	}
	base := path.Base(impPath)
	if isMajorVersion(base) {
		parent := path.Base(path.Dir(impPath))
		if parent != "." && parent != "/" {
			base = parent
		}
	}
	if trimmed := strings.TrimPrefix(strings.TrimPrefix(base, "go-"), "go_"); trimmed != "" {
		base = trimmed
	}
	name := identChars(base)
	if !validIdent(name) {
		// A name that starts with a digit, is a keyword or is empty.
		name = "pkg" + name
	}
	return name
}

// isMajorVersion reports whether elem is a major version suffix such
// as v2.
func isMajorVersion(elem string) bool {
	if len(elem) < 2 || elem[0] != 'v' {
		return false
	}
	for _, c := range elem[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// parentPrefixedName builds an alias from the parent directory of
// impPath and the package's local name: "math/rand", "rand" ->
// "mathrand". It returns "" when impPath has no parent or the result
// is not a valid identifier.
func parentPrefixedName(impPath, name string) string {
	parent := path.Base(path.Dir(impPath))
	if parent == "." || parent == "/" {
		return ""
	}
	alias := identChars(parent) + name
	if !validIdent(alias) {
		return ""
	}
	return alias
}

// validIdent reports whether name can be used as a package name or an
// import alias.
func validIdent(name string) bool {
	return name != "_" && token.IsIdentifier(name)
}

// identChars returns s without the characters that cannot appear in an
// identifier.
func identChars(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, s)
}

// walkRange walks the AST and calls fn for nodes within the byte range [start, end).
func walkRange(file *ast.File, fset *token.FileSet, start, end int, fn func(ast.Node)) {
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		nStart := fset.Position(n.Pos()).Offset
		nEnd := fset.Position(n.End()).Offset
		if nEnd <= start || nStart >= end {
			return false
		}
		fn(n)
		return true
	})
}

// guessImportPath constructs an import path for a directory.
func guessImportPath(dir string) string {
	return mast.ImportPath(dir)
}
