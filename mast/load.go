package mast

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/tools/go/packages"

	"github.com/loov/gorelo/internal/buildtags"
)

// parsedFile holds a parsed Go source file with its metadata.
type parsedFile struct {
	path     string
	syntax   *ast.File
	src      []byte
	buildTag string
}

// load implements the hybrid loading strategy.
func load(cfg *Config, patterns ...string) (*Index, error) {
	// Module dirs reported by packages.Load are absolute; the missed-dir
	// walk must produce comparable paths. An empty Dir is the working
	// directory, which Abs resolves.
	abs, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, err
	}
	c := *cfg
	c.Dir = abs
	cfg = &c

	ix := &Index{
		Fset:           token.NewFileSet(),
		groups:         map[*ast.Ident]*Group{},
		groupsByKey:    map[objectKey]*Group{},
		universeUses:   map[*ast.Ident]bool{},
		embeddedFields: map[*ast.Ident]objectKey{},
		methodSels:     map[*ast.Ident]*MethodSel{},
		passes:         map[string][]*checkedPass{},
	}

	// Step 1: Load packages via go/packages to get dependency type info.
	pkgsCfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedImports |
			packages.NeedDeps | packages.NeedTypes | packages.NeedModule,
		Dir:  cfg.Dir,
		Env:  cfg.Env,
		Fset: ix.Fset,
	}

	initial, err := packages.Load(pkgsCfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("packages.Load: %w", err)
	}

	// Collect all dependency packages for the importer.
	depPkgs := map[string]*types.Package{}
	for _, pkg := range initial {
		collectTypeDeps(pkg, depPkgs)
	}

	// Register all initial packages' types before processing,
	// so cross-package references resolve correctly regardless of order.
	for _, pkg := range initial {
		if pkg.PkgPath != "" && pkg.Types != nil {
			depPkgs[pkg.PkgPath] = pkg.Types
		}
	}

	// Step 2-5: For each target package, discover all files, parse, partition, type-check.
	loadedDirs := map[string]bool{}
	for _, pkg := range initial {
		reported := false
		for _, e := range pkg.Errors {
			// mast parses every file itself and reports syntax and
			// //go:build errors then, suppresses type errors (see the
			// package doc), and loads the files the host build excludes.
			if e.Kind == packages.ParseError || e.Kind == packages.TypeError ||
				strings.Contains(e.Msg, "build constraints exclude all Go files") ||
				strings.Contains(e.Msg, "//go:build") {
				continue
			}
			ix.Errors = append(ix.Errors, e)
			reported = true
		}
		if pkg.PkgPath == "" {
			continue
		}

		d := packageDir(pkg)
		if d == "" && reported {
			continue
		}
		if d != "" {
			loadedDirs[d] = true
		}
		pkgs, errs := loadPackage(ix, pkg, pkgsCfg, depPkgs)
		ix.Pkgs = append(ix.Pkgs, pkgs...)
		ix.Errors = append(ix.Errors, errs...)
	}

	// Discover packages missed by packages.Load due to build constraints.
	// When all .go files in a directory have non-matching build constraints
	// (e.g., //go:build linux files on Windows), packages.Load skips the
	// directory entirely. Walk the filesystem to find these directories and
	// load them manually.
	for _, dir := range discoverMissedDirs(walkRoots(cfg.Dir, patterns, initial), loadedDirs) {
		f, modDir := findModule(dir)
		if f == nil {
			continue
		}
		rel, err := filepath.Rel(modDir, dir)
		if err != nil {
			continue
		}

		name := discoverPkgName(dir)
		if name == "" {
			continue
		}

		synth := &packages.Package{
			PkgPath: path.Join(f.Module.Mod.Path, filepath.ToSlash(rel)),
			Name:    name,
			GoFiles: []string{filepath.Join(dir, "_.go")},
			Module:  &packages.Module{Path: f.Module.Mod.Path, Dir: modDir},
		}
		if f.Go != nil {
			synth.Module.GoVersion = f.Go.Version
		}

		pkgs, errs := loadPackage(ix, synth, pkgsCfg, depPkgs)
		ix.Pkgs = append(ix.Pkgs, pkgs...)
		ix.Errors = append(ix.Errors, errs...)
	}

	// Resolve idents that were untracked due to build-tag partitioning.
	// When conflicting build constraints cause separate type-check passes,
	// cross-partition references (e.g. a const defined in one build tag
	// and used in another) are unresolved. Link them to matching
	// package-level groups by name.
	recheckPasses(ix, depPkgs)
	resolveUntracked(ix)

	ix.FilesByPath = make(map[string]*File, len(ix.Pkgs)*4)
	for _, pkg := range slices.Concat(ix.Pkgs, ix.Foreign) {
		for _, f := range pkg.Files {
			ix.FilesByPath[f.Path] = f
		}
	}

	return ix, nil
}

// loadPackage loads a single target package: discovers all files,
// parses them, partitions by build constraints, and type-checks each set.
// Test files (_test.go) are included. Files declaring the external test
// package (e.g. package foo_test) are returned as a separate Package.
func loadPackage(ix *Index, pkg *packages.Package, cfg *packages.Config, depPkgs map[string]*types.Package) ([]*Package, []error) {
	dir := packageDir(pkg)
	if dir == "" {
		return nil, []error{fmt.Errorf("cannot determine directory for package %q", pkg.PkgPath)}
	}
	// packages.Load leaves the name empty when build constraints exclude
	// every file for the host.
	if pkg.Name == "" {
		pkg.Name = discoverPkgName(dir)
	}
	// Discover all .go files in the directory.
	allPaths, err := discoverGoFiles(dir)
	if err != nil {
		return nil, []error{err}
	}

	// Parse all files.
	var parsed, foreign []parsedFile
	var errs []error

	for _, path := range allPaths {
		src, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		f, parseErr := parser.ParseFile(ix.Fset, path, src, parser.ParseComments)
		if parseErr != nil {
			// Callers use syntax errors to identify files unsafe to edit.
			// A //line directive can redirect the parser to another file.
			if list, ok := parseErr.(scanner.ErrorList); ok && f != nil && f.FileStart.IsValid() {
				tf := ix.Fset.File(f.FileStart)
				for _, e := range list {
					e.Pos = tf.PositionFor(tf.Pos(e.Pos.Offset), false)
				}
			}
			errs = append(errs, parseErr)
			// Without a package clause (an empty file) there is
			// nothing to load.
			if f == nil || f.Name.Name == "" {
				continue
			}
		}
		tag, err := buildTag(ix.Fset, path, f)
		if err != nil {
			errs = append(errs, err)
		}
		pf := parsedFile{
			path:     path,
			syntax:   f,
			src:      src,
			buildTag: tag,
		}
		// Ignored helper files (e.g. a "package main" generator) can sit
		// next to a library; they are not part of this package.
		if name := f.Name.Name; name != pkg.Name && name != pkg.Name+"_test" {
			foreign = append(foreign, pf)
			continue
		}
		parsed = append(parsed, pf)
	}

	// Collect imports from all parsed files and load any missing dependencies.
	// This handles cases where build-constrained files import packages that
	// weren't discovered during the initial packages.Load (e.g., a file with
	// //go:build linux importing "example/linux" won't be seen on Windows).
	//
	// The second packages.Load type-checks its own copies of any package
	// the first load already had, so a type reached through both loads
	// is two distinct types.Type values.
	var missingImports []string
	for _, pf := range slices.Concat(parsed, foreign) {
		for _, imp := range pf.syntax.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if _, ok := depPkgs[path]; !ok && !slices.Contains(missingImports, path) {
				missingImports = append(missingImports, path)
			}
		}
	}
	if len(missingImports) > 0 {
		extraPkgs, loadErr := packages.Load(cfg, missingImports...)
		if loadErr != nil {
			errs = append(errs, fmt.Errorf("loading missing imports: %w", loadErr))
		}
		for _, ep := range extraPkgs {
			if ep.PkgPath != "" && ep.Types != nil {
				depPkgs[ep.PkgPath] = ep.Types
			}
			collectTypeDeps(ep, depPkgs)
		}
	}

	// Create packages and assign files.
	goVersion := ""
	if pkg.Module != nil {
		goVersion = pkg.Module.GoVersion
	}
	mpkg := &Package{
		Name:      pkg.Name,
		Path:      pkg.PkgPath,
		GoVersion: goVersion,
	}
	extTestName := pkg.Name + "_test"
	var extTestPkg *Package

	fileMap := map[*ast.File]*File{}
	var mainFiles, extTestFiles []parsedFile
	for _, pf := range parsed {
		isExtTest := pf.syntax.Name.Name == extTestName
		owner := mpkg
		if isExtTest {
			if extTestPkg == nil {
				extTestPkg = &Package{
					Name:      extTestName,
					Path:      pkg.PkgPath + "_test",
					GoVersion: goVersion,
				}
			}
			owner = extTestPkg
		}

		mf := &File{
			Path:     pf.path,
			Pkg:      owner,
			Syntax:   pf.syntax,
			Src:      pf.src,
			BuildTag: pf.buildTag,
		}
		owner.Files = append(owner.Files, mf)
		fileMap[pf.syntax] = mf

		if isExtTest {
			extTestFiles = append(extTestFiles, pf)
		} else {
			mainFiles = append(mainFiles, pf)
		}
	}

	// Type-check main package files (including same-package _test.go files).
	typeCheckFiles(ix, mainFiles, fileMap, pkg.PkgPath, pkg.Name, depPkgs)

	// Type-check external test package files.
	if len(extTestFiles) > 0 {
		typeCheckFiles(ix, extTestFiles, fileMap, pkg.PkgPath+"_test", extTestName, depPkgs)
	}

	// A file with another package clause is its own program. Check each
	// alone under a path no import can name, so its references to the
	// library resolve and get rewritten without it joining the library.
	for _, pf := range foreign {
		fpkg := &Package{
			Name:      pf.syntax.Name.Name,
			Path:      pkg.PkgPath + "#" + filepath.Base(pf.path),
			GoVersion: goVersion,
		}
		mf := &File{
			Path:     pf.path,
			Pkg:      fpkg,
			Syntax:   pf.syntax,
			Src:      pf.src,
			BuildTag: pf.buildTag,
		}
		fpkg.Files = []*File{mf}
		typeCheckFiles(ix, []parsedFile{pf}, map[*ast.File]*File{pf.syntax: mf}, fpkg.Path, fpkg.Name, depPkgs)
		ix.Foreign = append(ix.Foreign, fpkg)
	}

	pkgs := []*Package{mpkg}
	if extTestPkg != nil {
		pkgs = append(pkgs, extTestPkg)
	}
	return pkgs, errs
}

// typeCheckFiles partitions files by build constraints and type-checks
// each partition under the given package path and name.
func typeCheckFiles(ix *Index, files []parsedFile, fileMap map[*ast.File]*File, pkgPath, pkgName string, depPkgs map[string]*types.Package) {
	for _, set := range partitionFiles(files) {
		astFiles := make([]*ast.File, len(set.files))
		for i, pf := range set.files {
			astFiles[i] = pf.syntax
		}
		tpkg, info := checkPass(ix, astFiles, fileMap, pkgPath, pkgName, func(path string) *types.Package {
			return depPkgs[path]
		})
		ix.passes[pkgPath] = append(ix.passes[pkgPath], &checkedPass{
			cfgs: set.cfgs, files: astFiles, fileMap: fileMap,
			pkgPath: pkgPath, pkgName: pkgName, pkg: tpkg,
			unresolved: hasUnresolvedSelectors(astFiles, info),
		})
	}
}

// checkPass type-checks one set of files and links its identifiers.
func checkPass(ix *Index, astFiles []*ast.File, fileMap map[*ast.File]*File, pkgPath, pkgName string, imp func(path string) *types.Package) (*types.Package, *types.Info) {
	info := &types.Info{
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Implicits:  map[ast.Node]types.Object{},
	}

	tpkg := types.NewPackage(pkgPath, pkgName)
	tcfg := &types.Config{
		GoVersion: goVersion(astFiles, fileMap),
		Importer: importerFunc(func(path string) (*types.Package, error) {
			if tp := imp(path); tp != nil {
				return tp, nil
			}
			return nil, fmt.Errorf("package %q not found in dependencies", path)
		}),
		Error: func(error) {}, // swallow errors
	}

	_ = types.NewChecker(tcfg, ix.Fset, tpkg, info).Files(astFiles)

	resolveInfo(ix, info, astFiles, fileMap)
	return tpkg, info
}

// goVersion returns the language version for type-checking files, from
// their package's go.mod, or "" when it is unknown.
func goVersion(astFiles []*ast.File, fileMap map[*ast.File]*File) string {
	if len(astFiles) == 0 {
		return ""
	}
	if v := fileMap[astFiles[0]].Pkg.GoVersion; v != "" {
		return "go" + v
	}
	return ""
}

// checkedPass is one type-check of a set of a package's files.
type checkedPass struct {
	cfgs       []*buildConfig // the configurations selecting these files; nil for all
	files      []*ast.File
	fileMap    map[*ast.File]*File
	pkgPath    string
	pkgName    string
	pkg        *types.Package
	unresolved bool // left a selector or composite literal key unresolved

	byPlatform map[string][]*buildConfig // cfgs by "goos/goarch", built on demand
}

// covers reports whether the pass covers a configuration matching c.
func (p *checkedPass) covers(c *buildConfig) bool {
	if p.cfgs == nil {
		return true
	}
	if p.byPlatform == nil {
		p.byPlatform = map[string][]*buildConfig{}
		for _, cfg := range p.cfgs {
			k := cfg.goos + "/" + cfg.goarch
			p.byPlatform[k] = append(p.byPlatform[k], cfg)
		}
	}
	for _, cfg := range p.byPlatform[c.goos+"/"+c.goarch] {
		if cfg.matches(c) {
			return true
		}
	}
	return false
}

// passFor returns the pass covering c, or the first pass.
func passFor(passes []*checkedPass, c *buildConfig) *checkedPass {
	if c != nil {
		for _, p := range passes {
			if p.covers(c) {
				return p
			}
		}
	}
	return passes[0]
}

// hasUnresolvedSelectors reports whether a pass left a selector, a
// composite literal key, or a bare name in a file with a dot import
// unresolved.
func hasUnresolvedSelectors(files []*ast.File, info *types.Info) bool {
	found := false
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			if found {
				return false
			}
			switch n := n.(type) {
			case *ast.SelectorExpr:
				_, used := info.Uses[n.Sel]
				_, selected := info.Selections[n]
				found = !used && !selected
			case *ast.KeyValueExpr:
				if id, ok := n.Key.(*ast.Ident); ok {
					_, used := info.Uses[id]
					found = !used
				}
			}
			return !found
		})
		// A bare name may come from a dot import.
		if !found && slices.ContainsFunc(f.Imports, func(s *ast.ImportSpec) bool { return s.Name != nil && s.Name.Name == "." }) {
			found = slices.ContainsFunc(f.Unresolved, func(id *ast.Ident) bool {
				_, used := info.Uses[id]
				return !used
			})
		}
	}
	return found
}

// recheckPasses repeats passes that left selectors unresolved, importing
// mast's own checked module packages instead of the host-platform ones.
// The importer serves module packages as packages.Load type-checked them,
// for the host platform only, so a field or method declared only in an
// imported package's windows files cannot be resolved against it.
//
// Packages are rechecked after the module packages they import, and a
// rechecked package replaces its passes with the new ones. A pass that
// imports a rechecked package is rechecked too, so a type reached
// through a further module package (mid.H embedding w.T) gets the
// method set of w's own pass rather than the host-platform one.
func recheckPasses(ix *Index, depPkgs map[string]*types.Package) {
	rebuilt := map[string]bool{}
	for _, path := range passOrder(ix.passes) {
		var out []*checkedPass
		for _, p := range ix.passes[path] {
			imported := moduleImports(ix.passes, p)
			if len(imported) == 0 || !p.unresolved && !slices.ContainsFunc(imported, func(s string) bool { return rebuilt[s] }) {
				out = append(out, p)
				continue
			}
			out = append(out, recheck(ix, p, imported, depPkgs)...)
			rebuilt[path] = true
		}
		ix.passes[path] = out
	}
	ix.passes = nil
}

// passOrder returns the paths of passes with each package after the
// module packages it imports. Import cycles through test files are
// broken arbitrarily.
func passOrder(passes map[string][]*checkedPass) []string {
	var order []string
	seen := map[string]bool{}
	var visit func(path string)
	visit = func(path string) {
		if seen[path] {
			return
		}
		seen[path] = true
		for _, p := range passes[path] {
			for _, imp := range moduleImports(passes, p) {
				visit(imp)
			}
		}
		order = append(order, path)
	}
	for _, path := range slices.Sorted(maps.Keys(passes)) {
		visit(path)
	}
	return order
}

// recheck repeats p importing the imported packages' own passes. Each
// configuration p covers uses the passes covering it; a pass of all
// files takes the configurations of the imports' passes, so each file
// sees its own platform's declarations. p runs once per distinct choice,
// and recheck returns the resulting passes.
func recheck(ix *Index, p *checkedPass, imported []string, depPkgs map[string]*types.Package) []*checkedPass {
	cfgs := p.cfgs
	if cfgs == nil {
		for _, path := range imported {
			for _, q := range ix.passes[path] {
				cfgs = append(cfgs, q.cfgs...)
			}
		}
	}
	if len(cfgs) == 0 {
		cfgs = []*buildConfig{nil}
	}

	type variant struct {
		chosen map[string]*types.Package
		cfgs   []*buildConfig
	}
	var variants []*variant
	byKey := map[string]*variant{}
	for _, c := range cfgs {
		chosen := map[string]*types.Package{}
		var key strings.Builder
		for _, path := range imported {
			q := passFor(ix.passes[path], c)
			chosen[path] = q.pkg
			fmt.Fprintf(&key, "%p,", q)
		}
		v := byKey[key.String()]
		if v == nil {
			v = &variant{chosen: chosen}
			byKey[key.String()] = v
			variants = append(variants, v)
		}
		if c != nil {
			v.cfgs = append(v.cfgs, c)
		}
	}

	out := make([]*checkedPass, 0, len(variants))
	for _, v := range variants {
		tpkg, _ := checkPass(ix, p.files, p.fileMap, p.pkgPath, p.pkgName, func(path string) *types.Package {
			if pkg, ok := v.chosen[path]; ok {
				return pkg
			}
			return depPkgs[path]
		})
		cfgs := v.cfgs
		if len(variants) == 1 {
			cfgs = p.cfgs
		}
		out = append(out, &checkedPass{
			cfgs: cfgs, files: p.files, fileMap: p.fileMap,
			pkgPath: p.pkgPath, pkgName: p.pkgName, pkg: tpkg,
		})
	}
	return out
}

// moduleImports returns the paths p's files import that mast loaded
// itself, other than p's own package.
func moduleImports(passes map[string][]*checkedPass, p *checkedPass) []string {
	var imported []string
	for _, f := range p.files {
		for _, spec := range f.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			if len(passes[path]) > 0 && path != p.pkgPath && !slices.Contains(imported, path) {
				imported = append(imported, path)
			}
		}
	}
	return imported
}

// importerFunc adapts a function to the types.Importer interface.
type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) {
	return f(path)
}

// packageDir returns the directory for a package.
func packageDir(pkg *packages.Package) string {
	for _, files := range [][]string{pkg.GoFiles, pkg.OtherFiles, pkg.CompiledGoFiles} {
		if len(files) > 0 {
			return filepath.Dir(files[0])
		}
	}
	if pkg.Module != nil && pkg.Module.Dir != "" {
		rel := strings.TrimPrefix(pkg.PkgPath, pkg.Module.Path)
		return filepath.Join(pkg.Module.Dir, filepath.FromSlash(rel))
	}
	return ""
}

// discoverGoFiles returns all .go files in dir, including test files.
func discoverGoFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if isGoFileName(name) {
			files = append(files, filepath.Join(dir, name))
		}
	}
	return files, nil
}

// isGoFileName reports whether the go tool would consider a file with
// this name: it ignores files starting with "_" or ".".
func isGoFileName(name string) bool {
	return strings.HasSuffix(name, ".go") &&
		!strings.HasPrefix(name, "_") && !strings.HasPrefix(name, ".")
}

// BuildTag returns the build constraint of a file, or "". It
// combines the filename constraint (*_linux.go, *_windows_amd64.go) with
// the header's //go:build line, or its legacy // +build lines when there
// is no //go:build line. Importing "C" also requires cgo. A malformed
// //go:build line is left out.
func BuildTag(path string, src []byte) string {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, path, src, parser.ImportsOnly|parser.ParseComments)
	tag, _ := buildTag(fset, path, f)
	return tag
}

// buildTag is BuildTag for a parsed file. The error reports a header
// that go/build rejects; the tag then leaves the header out.
func buildTag(fset *token.FileSet, path string, f *ast.File) (string, error) {
	// Files often repeat their name's constraint in the header; keep
	// each conjunct once.
	var terms []constraint.Expr
	var and func(e constraint.Expr)
	and = func(e constraint.Expr) {
		if a, ok := e.(*constraint.AndExpr); ok {
			and(a.X)
			and(a.Y)
			return
		}
		terms = append(terms, e)
	}
	header, err := headerConstraint(fset, f)
	for _, e := range []constraint.Expr{filenameConstraint(filepath.Base(path)), header} {
		if e != nil {
			and(e)
		}
	}
	if f != nil {
		for _, imp := range f.Imports {
			if path, err := strconv.Unquote(imp.Path.Value); err == nil && path == "C" {
				and(&constraint.TagExpr{Tag: "cgo"})
				break
			}
		}
	}
	if len(terms) == 0 {
		return "", err
	}
	// Keep GOOS first as in filenames, regardless of the header's order.
	slices.SortFunc(terms, func(a, b constraint.Expr) int {
		x, y := a.String(), b.String()
		if buildtags.KnownOS[x] != buildtags.KnownOS[y] {
			if buildtags.KnownOS[x] {
				return -1
			}
			return 1
		}
		return strings.Compare(x, y)
	})
	expr := terms[0]
	for i, term := range terms[1:] {
		if term.String() != terms[i].String() {
			expr = &constraint.AndExpr{X: expr, Y: term}
		}
	}
	return expr.String(), err
}

// headerConstraint returns the constraint in a file's header, or nil,
// following go/build: the header is every comment before the package
// clause, a //go:build line wins over // +build lines, and a // +build
// line counts only when a blank line follows it before the first /* */
// comment. A malformed or repeated //go:build line is an error, as in
// go/build.
func headerConstraint(fset *token.FileSet, f *ast.File) (constraint.Expr, error) {
	if f == nil {
		return nil, nil
	}
	line := func(pos token.Pos) int { return fset.Position(pos).Line }
	var header []*ast.Comment
	for _, cg := range f.Comments {
		if cg.Pos() >= f.Package {
			break
		}
		header = append(header, cg.List...)
	}

	// Before the first /* */ comment every line is a // comment or
	// blank; find the last blank one.
	limit := line(f.Package)
	slashed := map[int]bool{}
	for _, c := range header {
		if strings.HasPrefix(c.Text, "/*") {
			limit = line(c.Pos())
			break
		}
		slashed[line(c.Pos())] = true
	}
	lastBlank := 0
	for l := limit - 1; l > 0; l-- {
		if !slashed[l] {
			lastBlank = l
			break
		}
	}

	var goBuild, plusBuild constraint.Expr
	for _, c := range header {
		switch {
		case constraint.IsGoBuild(c.Text):
			if goBuild != nil {
				return nil, fmt.Errorf("%s: multiple //go:build comments", fset.Position(c.Pos()))
			}
			e, err := constraint.Parse(c.Text)
			if err != nil {
				return nil, fmt.Errorf("%s: parsing //go:build line: %w", fset.Position(c.Pos()), err)
			}
			goBuild = e
		case constraint.IsPlusBuild(c.Text) && line(c.Pos()) < lastBlank:
			if e, err := constraint.Parse(c.Text); err == nil {
				if plusBuild == nil {
					plusBuild = e
				} else {
					plusBuild = &constraint.AndExpr{X: plusBuild, Y: e}
				}
			}
		}
	}
	if goBuild != nil {
		return goBuild, nil
	}
	return plusBuild, nil
}

// filenameConstraint returns the constraint a file name implies, read
// as go/build's goodOSArchFile reads it, or nil.
func filenameConstraint(name string) constraint.Expr {
	name, _, _ = strings.Cut(name, ".")
	i := strings.Index(name, "_")
	if i < 0 {
		return nil
	}
	l := strings.Split(name[i:], "_")
	if n := len(l); n > 0 && l[n-1] == "test" {
		l = l[:n-1]
	}
	n := len(l)
	if n >= 2 && buildtags.KnownOS[l[n-2]] && buildtags.KnownArch[l[n-1]] {
		return &constraint.AndExpr{X: &constraint.TagExpr{Tag: l[n-2]}, Y: &constraint.TagExpr{Tag: l[n-1]}}
	}
	if n >= 1 && (buildtags.KnownOS[l[n-1]] || buildtags.KnownArch[l[n-1]]) {
		return &constraint.TagExpr{Tag: l[n-1]}
	}
	return nil
}

// partitionFiles groups files into sets that can be type-checked together.
//
// When tag groups declare the same name, the files cannot all be checked
// at once. Each set is then the files one concrete build configuration
// selects, as the go tool would build them, so every file is checked
// with each file it compiles with.
func partitionFiles(files []parsedFile) []fileSet {
	var unconstrained []parsedFile
	tagGroups := map[string][]parsedFile{}
	var tagOrder []string

	for _, f := range files {
		if f.buildTag == "" {
			unconstrained = append(unconstrained, f)
		} else {
			if _, exists := tagGroups[f.buildTag]; !exists {
				tagOrder = append(tagOrder, f.buildTag)
			}
			tagGroups[f.buildTag] = append(tagGroups[f.buildTag], f)
		}
	}

	if len(tagGroups) == 0 {
		if len(unconstrained) > 0 {
			return []fileSet{{files: unconstrained}}
		}
		return nil
	}

	if !hasConflictingDefinitions(tagGroups, tagOrder) {
		all := make([]parsedFile, 0, len(files))
		all = append(all, unconstrained...)
		for _, tag := range tagOrder {
			all = append(all, tagGroups[tag]...)
		}
		return []fileSet{{files: all}}
	}

	exprs := make([]constraint.Expr, len(tagOrder))
	for i, tag := range tagOrder {
		e, err := constraint.Parse("//go:build " + tag)
		if err != nil {
			e = &constraint.TagExpr{Tag: tag}
		}
		exprs[i] = e
	}
	_, custom := buildtags.Variables(exprs)

	withTags := func(tags []int) fileSet {
		set := slices.Clone(unconstrained)
		for _, i := range tags {
			set = append(set, tagGroups[tagOrder[i]]...)
		}
		return fileSet{files: set}
	}

	if len(custom) > buildtags.MaxCustomTags {
		// Too many combinations to enumerate: check each tag group with
		// the unconstrained files only. resolveUntracked links what this
		// leaves unresolved by name.
		sets := make([]fileSet, len(tagOrder))
		for i := range tagOrder {
			sets[i] = withTags([]int{i})
		}
		return sets
	}

	// Toolchain tags (cgo, go1.N, ...) don't count against MaxCustomTags,
	// but both values are still worth checking when only a few appear:
	// a cgo file and its !cgo fallback are separate builds.
	vars := custom
	if tc := toolchainTags(exprs); len(tc) <= maxToolchainTags {
		vars = append(slices.Clone(custom), tc...)
	}

	// Group the configurations by the tag groups they select.
	type selection struct {
		tags []int
		cfgs []*buildConfig
	}
	var selections []*selection
	byKey := map[string]*selection{}
	selected := make([]bool, len(tagOrder))
	for _, goos := range slices.Sorted(maps.Keys(buildtags.KnownOS)) {
		for _, goarch := range slices.Sorted(maps.Keys(buildtags.KnownArch)) {
			for mask := range 1 << len(vars) {
				cfg := &buildConfig{goos: goos, goarch: goarch, tags: make(map[string]bool, len(vars))}
				for i, tag := range vars {
					cfg.tags[tag] = mask&(1<<i) != 0
				}
				key := buildtags.Selection(exprs, cfg.has)
				s := byKey[key]
				if s == nil {
					s = &selection{}
					for i := range len(key) {
						if key[i] != 0 {
							s.tags = append(s.tags, i)
							selected[i] = true
						}
					}
					byKey[key] = s
					selections = append(selections, s)
				}
				s.cfgs = append(s.cfgs, cfg)
			}
		}
	}

	// A selection inside another one adds nothing: the larger set checks
	// the same files with more of their neighbours, so it takes over the
	// smaller one's configurations. The largest container is never
	// inside another selection itself.
	var kept []*selection
	for _, s := range selections {
		var container *selection
		for _, o := range selections {
			if len(o.tags) > len(s.tags) && isSubset(s.tags, o.tags) && (container == nil || len(o.tags) > len(container.tags)) {
				container = o
			}
		}
		if container != nil {
			container.cfgs = append(container.cfgs, s.cfgs...)
		} else {
			kept = append(kept, s)
		}
	}
	var sets []fileSet
	for _, s := range kept {
		set := withTags(s.tags)
		set.cfgs = s.cfgs
		sets = append(sets, set)
	}
	// A constraint no configuration satisfies is still checked, for no
	// configuration.
	for i, ok := range selected {
		if !ok {
			set := withTags([]int{i})
			set.cfgs = []*buildConfig{}
			sets = append(sets, set)
		}
	}
	return sets
}

// maxToolchainTags bounds how many toolchain tags are enumerated on top
// of the custom ones; past it they are all false.
const maxToolchainTags = 2

// toolchainTags returns the tags in exprs that the go command sets itself.
func toolchainTags(exprs []constraint.Expr) []string {
	tags := map[string]bool{}
	for _, e := range exprs {
		e.Eval(func(tag string) bool {
			if buildtags.Toolchain(tag) {
				tags[tag] = true
			}
			return false
		})
	}
	return slices.Sorted(maps.Keys(tags))
}

// fileSet is a set of files type-checked together, and the build
// configurations it stands for: those selecting exactly these files or a
// subset of them. Nil cfgs means all configurations, and an empty
// non-nil slice none.
type fileSet struct {
	files []parsedFile
	cfgs  []*buildConfig
}

// buildConfig is one concrete build: a GOOS, a GOARCH and a value for
// each other tag a package's constraints mention.
type buildConfig struct {
	goos, goarch string
	tags         map[string]bool
}

// has reports whether tag is satisfied, following go/build's matchTag.
func (c *buildConfig) has(tag string) bool {
	return tag == c.goarch || buildtags.MatchOS(c.goos, tag) || c.tags[tag]
}

// matches reports whether c and o can be the same build: the same
// platform, and the same value for every tag both define.
func (c *buildConfig) matches(o *buildConfig) bool {
	if c.goos != o.goos || c.goarch != o.goarch {
		return false
	}
	for tag, v := range c.tags {
		if w, ok := o.tags[tag]; ok && v != w {
			return false
		}
	}
	return true
}

// isSubset reports whether every element of a is in b; b is sorted.
func isSubset(a, b []int) bool {
	for _, x := range a {
		if _, ok := slices.BinarySearch(b, x); !ok {
			return false
		}
	}
	return true
}

// hasConflictingDefinitions checks if different tag groups define the same
// top-level names, other than init and _, which may repeat.
func hasConflictingDefinitions(tagGroups map[string][]parsedFile, tagOrder []string) bool {
	type nameSet = map[string]bool
	groupNames := map[string]nameSet{}

	for _, tag := range tagOrder {
		names := nameSet{}
		for _, f := range tagGroups[tag] {
			for _, decl := range f.syntax.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					// init may be declared any number of times.
					if d.Recv == nil && d.Name.Name != "init" {
						names[d.Name.Name] = true
					}
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.TypeSpec:
							names[s.Name.Name] = true
						case *ast.ValueSpec:
							for _, n := range s.Names {
								names[n.Name] = true
							}
						}
					}
				}
			}
		}
		groupNames[tag] = names
	}

	for _, names := range groupNames {
		delete(names, "_")
	}
	for i := range tagOrder {
		for j := i + 1; j < len(tagOrder); j++ {
			a, b := groupNames[tagOrder[i]], groupNames[tagOrder[j]]
			for name := range a {
				if b[name] {
					return true
				}
			}
		}
	}
	return false
}

// walkRoot is a directory a pattern names, and whether the pattern
// covers the directories below it too.
type walkRoot struct {
	dir       string
	recursive bool
}

// walkRoots returns the directories the filesystem patterns name, so the
// missed-dir walk stays within them. "dir/..." covers dir and what lies
// below; a plain directory pattern covers only that directory. A wildcard
// elsewhere ("./a...", "./x/.../y") covers the whole directory before it,
// which may load more than go list would. Import path patterns are not
// walked.
//
// In a workspace "./..." also matches the member modules below the
// directory, which the walk would skip as nested modules, so each member
// module of an initial package below a recursive root is a root too.
func walkRoots(dir string, patterns []string, initial []*packages.Package) []walkRoot {
	var roots []walkRoot
	add := func(r walkRoot) {
		if !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
	}
	for _, p := range patterns {
		if !build.IsLocalImport(p) && !filepath.IsAbs(p) {
			continue
		}
		r := walkRoot{dir: p}
		if i := strings.Index(p, "..."); i >= 0 {
			r = walkRoot{dir: p[:strings.LastIndex(p[:i], "/")+1], recursive: true}
		}
		if !filepath.IsAbs(r.dir) {
			r.dir = filepath.Join(dir, filepath.FromSlash(r.dir))
		}
		add(r)
	}
	for _, pkg := range initial {
		m := pkg.Module
		if m == nil || m.Dir == "" {
			continue
		}
		for _, r := range roots {
			if r.recursive && isWithin(m.Dir, r.dir) {
				add(walkRoot{dir: m.Dir, recursive: true})
				break
			}
		}
	}
	return roots
}

// discoverMissedDirs returns the directories under roots that contain
// .go files and are not in loadedDirs. Recursive walks skip directories
// starting with "." or "_", "vendor" and "testdata" directories, and
// directories holding a nested module's go.mod, matching the behavior of
// Go's "./..." pattern.
func discoverMissedDirs(roots []walkRoot, loadedDirs map[string]bool) []string {
	var missed []string
	seen := maps.Clone(loadedDirs)
	check := func(path string) {
		if seen[path] {
			return
		}
		seen[path] = true
		entries, err := os.ReadDir(path)
		if err != nil {
			return
		}
		for _, e := range entries {
			if !e.IsDir() && isGoFileName(e.Name()) {
				missed = append(missed, path)
				return
			}
		}
	}
	for _, root := range roots {
		if !root.recursive {
			check(root.dir)
			continue
		}
		// The walk is best-effort: it only recovers directories that
		// packages.Load already skipped, and a directory we cannot read
		// cannot be loaded as a package either. The callback skips errored
		// entries instead of aborting, so WalkDir never returns an error.
		_ = filepath.WalkDir(root.dir, func(path string, d os.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			if path != root.dir {
				name := d.Name()
				if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
					name == "vendor" || name == "testdata" {
					return filepath.SkipDir
				}
				// A nested module is not part of this one.
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			check(path)
			return nil
		})
	}
	return missed
}

// discoverPkgName returns the package name of the .go files in dir, or
// "". A directory may contain only tagged tests, so a production file
// wins when present, then the test package's base name.
func discoverPkgName(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var testPkg string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !isGoFileName(name) {
			continue
		}
		path := filepath.Join(dir, name)
		src, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, src, parser.PackageClauseOnly|parser.ParseComments)
		if err != nil || f.Name == nil {
			continue
		}
		// Files built only with the ignore tag are often generators
		// with their own package clause.
		if e, _ := headerConstraint(fset, f); requiresTag(e, "ignore") {
			continue
		}
		if strings.HasSuffix(name, "_test.go") {
			testPkg = strings.TrimSuffix(f.Name.Name, "_test")
			continue
		}
		return f.Name.Name
	}
	return testPkg
}

// requiresTag reports whether e can only be true when tag is set. It
// looks through && and || but not through negation.
func requiresTag(e constraint.Expr, tag string) bool {
	switch e := e.(type) {
	case *constraint.TagExpr:
		return e.Tag == tag
	case *constraint.AndExpr:
		return requiresTag(e.X, tag) || requiresTag(e.Y, tag)
	case *constraint.OrExpr:
		return requiresTag(e.X, tag) && requiresTag(e.Y, tag)
	}
	return false
}

// ReadModulePath returns the module path declared by the go.mod file in
// dir, or "" if there is no go.mod or it declares no module.
func ReadModulePath(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return ""
	}
	return modfile.ModulePath(data)
}

// ImportPath returns the import path of the package in dir, derived
// from the nearest go.mod at or above dir, or "" when there is none.
func ImportPath(dir string) string {
	f, modDir := findModule(dir)
	if f == nil {
		return ""
	}
	rel, err := filepath.Rel(modDir, dir)
	if err != nil {
		return ""
	}
	return path.Join(f.Module.Mod.Path, filepath.ToSlash(rel))
}

// isWithin reports whether path is dir or lies below it.
func isWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// findModule returns the parsed go.mod declaring a module in dir or the
// nearest parent, and the directory holding it. The search stops at a
// directory holding go.work, since a workspace does not reach into the
// modules around it.
func findModule(dir string) (*modfile.File, string) {
	for d := dir; ; {
		if data, err := os.ReadFile(filepath.Join(d, "go.mod")); err == nil {
			f, err := modfile.ParseLax(filepath.Join(d, "go.mod"), data, nil)
			if err == nil && f.Module != nil && f.Module.Mod.Path != "" {
				return f, d
			}
		}
		if _, err := os.Stat(filepath.Join(d, "go.work")); err == nil {
			return nil, ""
		}
		parent := filepath.Dir(d)
		if parent == d {
			return nil, ""
		}
		d = parent
	}
}

// collectTypeDeps recursively collects typed dependency packages from
// a packages.Package into dst.
func collectTypeDeps(pkg *packages.Package, dst map[string]*types.Package) {
	for _, imp := range pkg.Imports {
		if _, ok := dst[imp.PkgPath]; ok {
			continue
		}
		if imp.Types != nil {
			dst[imp.PkgPath] = imp.Types
		}
		collectTypeDeps(imp, dst)
	}
}
