package mast

import (
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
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
	// walk must produce comparable paths.
	if cfg.Dir != "" {
		abs, err := filepath.Abs(cfg.Dir)
		if err != nil {
			return nil, err
		}
		c := *cfg
		c.Dir = abs
		cfg = &c
	}

	ix := &Index{
		Fset:         token.NewFileSet(),
		groups:       map[*ast.Ident]*Group{},
		groupsByKey:  map[objectKey]*Group{},
		universeUses: map[*ast.Ident]bool{},
		methodSels:   map[*ast.Ident]*MethodSel{},
		passes:       map[string][]checkedPass{},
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
		if pkg.PkgPath == "" {
			continue
		}

		if d := packageDir(pkg); d != "" {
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
	if cfg.Dir != "" {
		// The walk skips nested modules, so each loaded module that
		// does not hold cfg.Dir (a go.work member) gets a walk of its own.
		roots := []string{cfg.Dir}
		for _, pkg := range initial {
			if m := pkg.Module; m != nil && m.Dir != "" && !slices.Contains(roots, m.Dir) && !isWithin(cfg.Dir, m.Dir) {
				roots = append(roots, m.Dir)
			}
		}
		var missed []string
		for _, root := range roots {
			missed = append(missed, discoverMissedDirs(root, loadedDirs)...)
		}
		for _, dir := range missed {
			modPath, modDir := readModulePath(dir)
			if modDir == "" {
				continue
			}
			rel, err := filepath.Rel(modDir, dir)
			if err != nil {
				continue
			}
			pkgPath := modPath
			if rel != "." {
				pkgPath = modPath + "/" + filepath.ToSlash(rel)
			}

			name := discoverPkgName(dir)
			if name == "" {
				continue
			}

			synth := &packages.Package{
				PkgPath: pkgPath,
				Name:    name,
				GoFiles: []string{filepath.Join(dir, "_.go")},
			}

			pkgs, errs := loadPackage(ix, synth, pkgsCfg, depPkgs)
			ix.Pkgs = append(ix.Pkgs, pkgs...)
			ix.Errors = append(ix.Errors, errs...)
		}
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

		tag := extractBuildTag(path, src)

		f, parseErr := parser.ParseFile(ix.Fset, path, src, parser.ParseComments)
		if parseErr != nil {
			errs = append(errs, parseErr)
			if f == nil {
				continue
			}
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
	var missingImports []string
	for _, pf := range slices.Concat(parsed, foreign) {
		for _, imp := range pf.syntax.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if _, ok := depPkgs[path]; !ok {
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
	sets := partitionFiles(files)

	for _, set := range sets {
		astFiles := make([]*ast.File, len(set))
		for i, pf := range set {
			astFiles[i] = pf.syntax
		}
		// Separate passes each end with their own tag group.
		tag := ""
		if len(sets) > 1 {
			tag = set[len(set)-1].buildTag
		}

		tpkg, info := checkPass(ix, astFiles, fileMap, pkgPath, pkgName, func(path string) *types.Package {
			return depPkgs[path]
		})
		ix.passes[pkgPath] = append(ix.passes[pkgPath], checkedPass{tag: tag, pkg: tpkg})
		if hasUnresolvedSelectors(astFiles, info) {
			ix.rechecks = append(ix.rechecks, recheck{
				files: astFiles, fileMap: fileMap,
				pkgPath: pkgPath, pkgName: pkgName, tag: tag,
			})
		}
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
		Importer: importerFunc(func(path string) (*types.Package, error) {
			if tp := imp(path); tp != nil {
				return tp, nil
			}
			return nil, fmt.Errorf("package %q not found in dependencies", path)
		}),
		Error: func(error) {}, // swallow errors
	}

	_ = types.NewChecker(tcfg, ix.Fset, tpkg, info).Files(astFiles)

	resolveInfo(ix, info, fileMap)
	return tpkg, info
}

// checkedPass is the package one build-tag pass produced.
type checkedPass struct {
	tag string // the pass's tag group, or "" for a single pass of all files
	pkg *types.Package
}

// recheck is a pass that left selectors unresolved.
type recheck struct {
	files            []*ast.File
	fileMap          map[*ast.File]*File
	pkgPath, pkgName string
	tag              string
}

// hasUnresolvedSelectors reports whether a pass left a selector or a
// composite literal key unresolved.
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
	}
	return found
}

// recheckPasses repeats passes that left selectors unresolved, importing
// mast's own checked module packages instead of the host-platform ones.
// The importer serves module packages as packages.Load type-checked them,
// for the host platform only, so a field or method declared only in an
// imported package's windows files cannot be resolved against it.
//
// Only direct imports are replaced: a type reached through a further
// module package still has its host-platform method set.
func recheckPasses(ix *Index, depPkgs map[string]*types.Package) {
	for _, r := range ix.rechecks {
		var imported []string
		for _, f := range r.files {
			for _, spec := range f.Imports {
				path := strings.Trim(spec.Path.Value, `"`)
				if len(ix.passes[path]) > 0 && path != r.pkgPath && !slices.Contains(imported, path) {
					imported = append(imported, path)
				}
			}
		}
		if len(imported) == 0 {
			continue
		}

		// A tagged pass uses the imports' passes for the same tag. A pass
		// of all files runs once per tag of the imports' passes, so each
		// file sees its own platform's declarations.
		variants := []string{r.tag}
		if r.tag == "" {
			for _, path := range imported {
				if passes := ix.passes[path]; len(passes) > 1 {
					for _, p := range passes {
						if !slices.Contains(variants, p.tag) {
							variants = append(variants, p.tag)
						}
					}
				}
			}
			if len(variants) > 1 {
				variants = variants[1:]
			}
		}

		for _, tag := range variants {
			checkPass(ix, r.files, r.fileMap, r.pkgPath, r.pkgName, func(path string) *types.Package {
				if slices.Contains(imported, path) {
					return passForTag(ix.passes[path], tag)
				}
				return depPkgs[path]
			})
		}
	}
	ix.rechecks = nil
	ix.passes = nil
}

// passForTag returns the pass matching tag, or the first pass.
func passForTag(passes []checkedPass, tag string) *types.Package {
	for _, p := range passes {
		if p.tag == tag {
			return p.pkg
		}
	}
	return passes[0].pkg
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

// extractBuildTag returns the build constraint of a file, or "". It
// combines the filename constraint (*_linux.go, *_windows_amd64.go) with
// the header's //go:build line, or its legacy // +build lines when there
// is no //go:build line, since the go tool requires both.
func extractBuildTag(path string, src []byte) string {
	// Files often repeat their name's constraint in the header; keep
	// each conjunct once.
	var expr constraint.Expr
	var seen []string
	var and func(e constraint.Expr)
	and = func(e constraint.Expr) {
		if a, ok := e.(*constraint.AndExpr); ok {
			and(a.X)
			and(a.Y)
			return
		}
		if s := e.String(); !slices.Contains(seen, s) {
			seen = append(seen, s)
			if expr == nil {
				expr = e
			} else {
				expr = &constraint.AndExpr{X: expr, Y: e}
			}
		}
	}
	for _, e := range []constraint.Expr{filenameConstraint(filepath.Base(path)), headerConstraint(src)} {
		if e != nil {
			and(e)
		}
	}
	if expr == nil {
		return ""
	}
	return expr.String()
}

// headerConstraint returns the constraint in a file's header, or nil.
func headerConstraint(src []byte) constraint.Expr {
	// The header is every comment before the package clause, including
	// /* */ blocks such as license headers.
	f, _ := parser.ParseFile(token.NewFileSet(), "", src, parser.PackageClauseOnly|parser.ParseComments)
	if f == nil {
		return nil
	}
	var plusBuild constraint.Expr
	for _, cg := range f.Comments {
		if cg.Pos() >= f.Package {
			break
		}
		for _, c := range cg.List {
			if constraint.IsGoBuild(c.Text) {
				if e, err := constraint.Parse(c.Text); err == nil {
					return e
				}
			}
			if constraint.IsPlusBuild(c.Text) {
				if e, err := constraint.Parse(c.Text); err == nil {
					if plusBuild == nil {
						plusBuild = e
					} else {
						plusBuild = &constraint.AndExpr{X: plusBuild, Y: e}
					}
				}
			}
		}
	}
	return plusBuild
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
	if n >= 2 && knownGOOS[l[n-2]] && knownGOARCH[l[n-1]] {
		return &constraint.AndExpr{X: &constraint.TagExpr{Tag: l[n-2]}, Y: &constraint.TagExpr{Tag: l[n-1]}}
	}
	if n >= 1 && (knownGOOS[l[n-1]] || knownGOARCH[l[n-1]]) {
		return &constraint.TagExpr{Tag: l[n-1]}
	}
	return nil
}

// partitionFiles groups files into sets that can be type-checked together.
func partitionFiles(files []parsedFile) [][]parsedFile {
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
			return [][]parsedFile{unconstrained}
		}
		return nil
	}

	// Check if constrained files conflict (define same top-level names).
	if hasConflictingDefinitions(tagGroups, tagOrder) {
		// One pass per tag group, each including unconstrained files.
		sets := make([][]parsedFile, 0, len(tagOrder))
		for _, tag := range tagOrder {
			set := make([]parsedFile, 0, len(unconstrained)+len(tagGroups[tag]))
			set = append(set, unconstrained...)
			set = append(set, tagGroups[tag]...)
			sets = append(sets, set)
		}
		return sets
	}

	// No conflicts — all files together.
	all := make([]parsedFile, 0, len(files))
	all = append(all, unconstrained...)
	for _, tag := range tagOrder {
		all = append(all, tagGroups[tag]...)
	}
	return [][]parsedFile{all}
}

// hasConflictingDefinitions checks if different tag groups define the same
// top-level names.
func hasConflictingDefinitions(tagGroups map[string][]parsedFile, tagOrder []string) bool {
	type nameSet = map[string]bool
	groupNames := map[string]nameSet{}

	for _, tag := range tagOrder {
		names := nameSet{}
		for _, f := range tagGroups[tag] {
			for _, decl := range f.syntax.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if d.Recv == nil {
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

// knownGOOS and knownGOARCH copy go/build's lists (internal/syslist),
// which include ports that are reserved but not implemented: the go
// tool reads those names in file names as constraints too.
var knownGOOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "nacl": true, "netbsd": true,
	"openbsd": true, "plan9": true, "solaris": true, "wasip1": true,
	"windows": true, "zos": true,
}

var knownGOARCH = map[string]bool{
	"386": true, "amd64": true, "amd64p32": true, "arm": true,
	"armbe": true, "arm64": true, "arm64be": true, "loong64": true,
	"mips": true, "mipsle": true, "mips64": true, "mips64le": true,
	"mips64p32": true, "mips64p32le": true, "ppc": true, "ppc64": true,
	"ppc64le": true, "riscv": true, "riscv64": true, "s390": true,
	"s390x": true, "sparc": true, "sparc64": true, "wasm": true,
}

// discoverMissedDirs walks dir recursively and returns directories containing
// .go files that are not in loadedDirs. It skips directories starting with
// "." or "_", "vendor" and "testdata" directories, and directories holding
// a nested module's go.mod, matching the behavior of Go's "./..." pattern.
func discoverMissedDirs(dir string, loadedDirs map[string]bool) []string {
	var missed []string
	// The walk is best-effort: it only recovers directories that
	// packages.Load already skipped, and a directory we cannot read
	// cannot be loaded as a package either. The callback skips errored
	// entries instead of aborting, so WalkDir never returns an error.
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if path != dir {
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
		if loadedDirs[path] {
			return nil
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil
		}
		for _, e := range entries {
			if !e.IsDir() && isGoFileName(e.Name()) {
				missed = append(missed, path)
				return nil
			}
		}
		return nil
	})
	return missed
}

// discoverPkgName parses the package clause from the first non-test .go file
// in dir to determine the package name.
func discoverPkgName(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !isGoFileName(name) || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(dir, name)
		src, err := os.ReadFile(path)
		// "ignore" files are often generators with their own package clause.
		if err != nil {
			continue
		}
		if e := headerConstraint(src); e != nil && e.String() == "ignore" {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.PackageClauseOnly)
		if err != nil || f.Name == nil {
			continue
		}
		return f.Name.Name
	}
	return ""
}

// ReadModulePath reads the module path from the go.mod file in dir.
// Returns "" if no go.mod exists or the module line cannot be parsed.
func ReadModulePath(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module"))
		}
	}
	return ""
}

// isWithin reports whether path is dir or lies below it.
func isWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// readModulePath reads the module path and directory from the go.mod file
// in dir or any parent directory.
func readModulePath(dir string) (modPath, modDir string) {
	d := dir
	for {
		if mod := ReadModulePath(d); mod != "" {
			return mod, d
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return "", ""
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
