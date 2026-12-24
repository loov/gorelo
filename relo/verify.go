package relo

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"
	"golang.org/x/tools/go/packages"

	"github.com/loov/gorelo/internal/buildtags"
	"github.com/loov/gorelo/mast"
)

// Verify type-checks the packages the plan edits, and the packages in
// ix.Pkgs that import them, with the plan's contents in place.
// Importers that ix did not load are not checked. It returns an
// error listing every type error that the unedited tree does not have,
// so a module with errors of its own can still be refactored. Errors
// from loading the packages, which carry no position, are listed
// apart. Verify checks the host and distinct file selections under
// supported Go platforms, architecture features and custom tags.
// It checks cgo only when enabled on the host and only for that
// platform. It does not enable special toolchain modes such as
// -race, -asan or -msan. Files requiring those modes can go unchecked.
func Verify(ix *mast.Index, plan *Plan) error {
	if len(plan.Edits) == 0 {
		return nil
	}

	overlay := make(map[string][]byte)
	dirs := make(map[string]bool)
	deleted := make(map[string]bool)
	for _, fe := range plan.Edits {
		dirs[filepath.Dir(fe.Path)] = true
		if fe.IsDelete {
			deleted[fe.Path] = true
			// An overlay cannot remove a file; one excluded by its
			// build constraint is ignored like a missing one.
			overlay[fe.Path] = []byte("//go:build ignore\n\npackage ignore\n")
			continue
		}
		overlay[fe.Path] = []byte(fe.Content)
	}

	// Every loaded package that imports an edited one, directly or
	// through others, sees its new API: an alias or an embedded type
	// can carry it to packages that never import the edited one.
	importers := make(map[string][]string)
	for _, pkg := range ix.Pkgs {
		for _, f := range pkg.Files {
			for _, imp := range f.Syntax.Imports {
				p := importPath(imp)
				importers[p] = append(importers[p], filepath.Dir(f.Path))
			}
		}
	}
	var queue []string
	for dir := range dirs {
		queue = append(queue, dir)
	}
	seenPaths := make(map[string]bool)
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		p := guessImportPath(dir)
		if p == "" || seenPaths[p] {
			continue
		}
		seenPaths[p] = true
		for _, d := range importers[p] {
			if !dirs[d] {
				dirs[d] = true
				queue = append(queue, d)
			}
		}
	}

	var patterns, existing []string
	for dir := range dirs {
		// Moving the last declaration can empty an entire package.
		// Its existing errors still belong in the baseline.
		names, before, err := goFileNames(dir, overlay)
		if err != nil {
			return err
		}
		if hasGoFiles(dir, names, deleted) {
			patterns = append(patterns, dir)
		}
		if before {
			existing = append(existing, dir)
		}
	}
	if len(patterns) == 0 {
		return nil
	}
	sort.Strings(patterns)
	sort.Strings(existing)
	moduleDir := findModuleDir(patterns[0])

	configs, err := buildConfigs(patterns, overlay)
	if err != nil {
		return err
	}
	reports := make([][]string, len(configs))
	loadReports := make([][]string, len(configs))
	var g errgroup.Group
	// Each load type-checks every checked package; a few at a time
	// keeps memory bounded on large trees.
	g.SetLimit(4)
	for i, c := range configs {
		g.Go(func() error {
			after, err := typeErrors(moduleDir, c, overlay, patterns)
			if err != nil || len(after) == 0 {
				return err
			}
			before, err := typeErrors(moduleDir, c, nil, existing)
			if err != nil {
				return err
			}
			reports[i], loadReports[i] = splitErrors(moduleDir, c, newErrors(ix, before, after, plan))
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	var errs []error
	if report := slices.Concat(reports...); len(report) > 0 {
		errs = append(errs, fmt.Errorf("plan introduces type errors:\n\t%s", strings.Join(report, "\n\t")))
	}
	if report := slices.Concat(loadReports...); len(report) > 0 {
		errs = append(errs, fmt.Errorf("verifying plan: loading packages failed:\n\t%s", strings.Join(report, "\n\t")))
	}
	return errors.Join(errs...)
}

// splitErrors formats errs for a report. Errors without a position
// come from loading the packages, such as a missing build cache entry,
// rather than from the edited code, and are returned separately.
func splitErrors(moduleDir string, c buildConfig, errs []packages.Error) (typeErrs, loadErrs []string) {
	for _, e := range errs {
		if e.Pos == "" {
			loadErrs = append(loadErrs, e.Msg+c.label())
			continue
		}
		pos := e.Pos
		if rel, err := filepath.Rel(moduleDir, pos); err == nil && !strings.HasPrefix(rel, "..") {
			pos = rel
		}
		typeErrs = append(typeErrs, pos+": "+e.Msg+c.label())
	}
	return typeErrs, loadErrs
}

// declOrigin identifies a top-level declaration across moves, renames
// and line number changes. Multiple init functions share a name.
type declOrigin struct {
	source      string
	first, last token.Position
	name        string
	order       int
}

// recordOrigins records both retained and incoming declarations so
// an old diagnostic cannot hide the same error in another function.
func recordOrigins(cc *compileCtx) {
	byPath := make(map[string]*FileEdit)
	for i := range cc.plan.Edits {
		edit := &cc.plan.Edits[i]
		byPath[edit.Path] = edit
	}
	for path := range byPath {
		file := cc.ix.FilesByPath[path]
		if file == nil {
			continue
		}
		for _, decl := range file.Syntax.Decls {
			for _, id := range topLevelDefIdents(decl) {
				rr := cc.byDef[definition{cc.ix.Group(id), file}]
				target, name, order := path, memberName(cc, id), 0
				recv := ""
				if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv != nil && len(fd.Recv.List) > 0 {
					if typ := embeddedTypeIdent(fd.Recv.List[0].Type); typ != nil {
						recv = memberName(cc, typ)
					}
				}
				if rr != nil {
					if isRemoval(rr) {
						continue
					}
					target, name = rr.TargetFile, rr.TargetName
					if rr.Relo.Detach {
						recv = ""
					} else if rr.Relo.MethodOf != "" {
						recv = rr.Relo.MethodOf
					}
					if rr.FromFileMove != nil {
						order = 1
					} else if rr.isCrossFileMove() {
						order = 2
					}
				}
				edit := byPath[target]
				if edit == nil || edit.IsDelete {
					continue
				}
				if recv != "" {
					name = recv + "." + name
				}
				first, last := declRange(cc.ix.Fset, decl, id)
				edit.origins = append(edit.origins, declOrigin{path, first, last, name, order})
			}
		}
	}
	// Match assembly order: retained code, whole files, then
	// extractions ordered by source path and offset.
	for _, edit := range byPath {
		slices.SortFunc(edit.origins, func(a, b declOrigin) int {
			return cmp.Or(cmp.Compare(a.order, b.order), strings.Compare(a.source, b.source), cmp.Compare(a.first.Offset, b.first.Offset))
		})
	}
}

// A grouped declaration may move one spec at a time.
func declRange(fset *token.FileSet, decl ast.Decl, id *ast.Ident) (token.Position, token.Position) {
	var node ast.Node = decl
	if gd, ok := decl.(*ast.GenDecl); ok {
		if spec := findSpecForIdent(gd, id); spec != nil {
			node = spec
		}
	}
	return fset.PositionFor(node.Pos(), false), fset.PositionFor(node.End(), false)
}

type diagnosticRange struct {
	first, last token.Position
	origin      *declOrigin
}

func diagnosticRanges(plan *Plan) (old, next map[string][]diagnosticRange) {
	old, next = make(map[string][]diagnosticRange), make(map[string][]diagnosticRange)
	for _, edit := range plan.Edits {
		if len(edit.origins) == 0 {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, edit.Path, edit.Content, parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		byName := make(map[string][]*declOrigin)
		for i := range edit.origins {
			m := &edit.origins[i]
			byName[m.name] = append(byName[m.name], m)
			old[m.source] = append(old[m.source], diagnosticRange{m.first, m.last, m})
		}
		for _, decl := range file.Decls {
			prefix := ""
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv != nil {
				prefix = mast.ReceiverTypeName(fd.Recv) + "."
			}
			for _, id := range topLevelDefIdents(decl) {
				name := prefix + id.Name
				if origins := byName[name]; len(origins) > 0 {
					first, last := declRange(fset, decl, id)
					next[edit.Path] = append(next[edit.Path], diagnosticRange{first, last, origins[0]})
					byName[name] = origins[1:]
				}
			}
		}
	}
	return old, next
}

// newErrors matches diagnostics within a declaration even when the
// declaration changes name, file or position.
func newErrors(ix *mast.Index, before, after []packages.Error, plan *Plan) []packages.Error {
	if len(before) == 0 {
		return after
	}
	// Hand-built plans lack Compile's declaration metadata. Infer
	// retained names from the index without modifying the caller's plan.
	if !slices.ContainsFunc(plan.Edits, func(e FileEdit) bool { return e.origins != nil }) {
		plan = &Plan{Edits: slices.Clone(plan.Edits)}
		recordOrigins(&compileCtx{ix: ix, plan: plan})
	}
	type key struct {
		file, msg string
		origin    *declOrigin
	}
	old, next := diagnosticRanges(plan)
	errorKey := func(e packages.Error, moves map[string][]diagnosticRange) key {
		file, line, col := errLocation(e.Pos)
		for _, m := range moves[file] {
			if line < m.first.Line || line > m.last.Line {
				continue
			}
			if col == 0 || (line != m.first.Line || col >= m.first.Column) && (line != m.last.Line || col < m.last.Column) {
				return key{msg: e.Msg, origin: m.origin}
			}
		}
		// Unedited files keep their original positions.
		if len(moves[file]) == 0 {
			file = e.Pos
		}
		return key{file: file, msg: e.Msg}
	}
	seen := make(map[key]int)
	for _, e := range before {
		seen[errorKey(e, old)]++
	}
	var report []packages.Error
	for _, e := range after {
		k := errorKey(e, next)
		if seen[k] > 0 {
			seen[k]--
			continue
		}
		report = append(report, e)
	}
	return report
}

// errLocation splits file:line[:column], preserving Windows drive letters.
func errLocation(pos string) (string, int, int) {
	var line, col int
	for range 2 {
		i := strings.LastIndexByte(pos, ':')
		if i < 0 {
			break
		}
		n, err := strconv.Atoi(pos[i+1:])
		if err != nil {
			break
		}
		col, line, pos = line, n, pos[:i]
	}
	return pos, line, col
}

// typeErrors loads patterns with the given build configuration and
// overlay and returns their errors, each once.
func typeErrors(dir string, c buildConfig, overlay map[string][]byte, patterns []string) ([]packages.Error, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
			packages.NeedImports | packages.NeedTypes | packages.NeedSyntax,
		Dir:     dir,
		Env:     append(os.Environ(), c.env()...),
		Overlay: overlay,
		Tests:   true,
	}
	if c.goos != "" {
		// Override -tags even when GOFLAGS comes from the user's GOENV file.
		cfg.BuildFlags = []string{"-tags=" + strings.Join(c.tags, ",")}
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("verifying plan: %w", err)
	}
	var errs []packages.Error
	seen := make(map[packages.Error]bool)
	for _, pkg := range pkgs {
		for _, e := range pkg.Errors {
			// Compiler output from building export data repeats the
			// type errors, and a directory with no files for this
			// configuration is not a type error.
			if strings.HasPrefix(e.Msg, "# ") || strings.HasPrefix(e.Msg, "build constraints exclude all Go files") {
				continue
			}
			e.Kind = packages.UnknownError
			if !seen[e] {
				seen[e] = true
				errs = append(errs, e)
			}
		}
	}
	return errs, nil
}

// hasGoFiles reports whether any of the listed files survive the plan.
func hasGoFiles(dir string, names []string, deleted map[string]bool) bool {
	for _, name := range names {
		if !deleted[filepath.Join(dir, name)] {
			return true
		}
	}
	return false
}

// findModuleDir returns the nearest directory at or above dir holding
// a go.mod, or dir itself.
func findModuleDir(dir string) string {
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			return dir
		}
		d = parent
	}
}

// buildConfig is a platform and set of build tags to check under. The
// zero value is the host's own configuration.
type buildConfig struct {
	goos, goarch string
	feature      string // GOARCH feature environment setting
	tags         []string
	cgo          bool
	selection    string // active constraints in the order passed to configsForTags
}

// env returns the environment additions that select c.
func (c buildConfig) env() []string {
	if c.goos == "" {
		return nil
	}
	env := []string{"GOOS=" + c.goos, "GOARCH=" + c.goarch}
	if c.feature != "" {
		env = append(env, c.feature)
	}
	if !c.cgo {
		env = append(env, "CGO_ENABLED=0")
	}
	return env
}

// label describes c in a reported error, or is empty for the host.
func (c buildConfig) label() string {
	if c.goos == "" {
		return ""
	}
	s := " (GOOS=" + c.goos + " GOARCH=" + c.goarch
	if c.feature != "" {
		s += " " + c.feature
	}
	if len(c.tags) > 0 {
		s += " -tags=" + strings.Join(c.tags, ",")
	}
	return s + ")"
}

// Each distinct set of active files can resolve the same reference
// differently. Check one configuration per set, starting with the host.
func buildConfigs(dirs []string, overlay map[string][]byte) ([]buildConfig, error) {
	var exprs []constraint.Expr
	seen := make(map[string]bool)
	for _, dir := range dirs {
		names, _, err := goFileNames(dir, overlay)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
				continue
			}
			path := filepath.Join(dir, name)
			src, ok := overlay[path]
			if !ok {
				var err error
				if src, err = os.ReadFile(path); err != nil {
					return nil, err
				}
			}
			tag := mast.BuildTag(name, src)
			if tag == "" || tag == "ignore" || seen[tag] {
				continue
			}
			seen[tag] = true
			expr, err := constraint.Parse("//go:build " + tag)
			if err != nil {
				return nil, err
			}
			exprs = append(exprs, expr)
		}
	}
	return configsForTags(exprs)
}

func configsForTags(exprs []constraint.Expr) ([]buildConfig, error) {
	platforms, tags := buildtags.Variables(exprs)
	tags = slices.DeleteFunc(tags, func(t string) bool { return t == "ignore" })
	if len(tags) > buildtags.MaxCustomTags {
		return nil, fmt.Errorf("cannot verify all combinations of %d custom build tags (limit %d): %s", len(tags), buildtags.MaxCustomTags, strings.Join(tags, ", "))
	}
	host := build.Default
	targets := []string{host.GOOS + "/" + host.GOARCH}
	if platforms {
		targets = append(targets, "linux/amd64", "darwin/amd64", "windows/amd64")
		targets = append(targets, sortedKeys(validPlatform)...)
	}
	var configs []buildConfig
	if len(tags) > 0 {
		// Check the user's build in addition to the explicit empty tag set.
		configs = append(configs, buildConfig{})
	}
	levels := buildtags.Levels(exprs)
	selections := make(map[string]bool)
	for _, target := range targets {
		goos, arch, _ := strings.Cut(target, "/")
		options := levels[arch]
		if len(options) == 0 {
			options = []buildtags.Level{{}}
		} else if target == targets[0] {
			// Start with the actual host settings before selecting other levels.
			options = append([]buildtags.Level{{}}, options...)
		}
		for _, level := range options {
			for _, cgo := range []bool{true, false} {
				if cgo && (!host.CgoEnabled || target != targets[0]) {
					continue
				}
				ctx := host
				ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = goos, arch, cgo
				matches := make(map[string]bool)
				if level.Tags != nil || arch != host.GOARCH {
					// ToolTags belongs to the host, even after changing GOARCH.
					for _, opts := range levels {
						for tag := range opts[0].Tags {
							matches[tag] = level.Tags[tag]
						}
					}
				}
				has := func(tag string) bool {
					if v, ok := matches[tag]; ok {
						return v
					}
					matches[tag] = toolchainTag(ctx, tag)
					return matches[tag]
				}
				for mask := range 1 << len(tags) {
					c := buildConfig{goos: goos, goarch: arch, feature: level.Env, cgo: cgo}
					for i, tag := range tags {
						matches[tag] = mask&(1<<i) != 0
						if matches[tag] {
							c.tags = append(c.tags, tag)
						}
					}
					key := buildtags.Selection(exprs, has)
					if !selections[key] {
						selections[key] = true
						if len(configs) == 0 {
							c = buildConfig{} // run with the user's host settings
						}
						c.selection = key
						configs = append(configs, c)
					}
				}
			}
		}
	}
	return configs, nil
}

// Use go/build for implicit tags, including OS aliases and Go releases.
func toolchainTag(ctx build.Context, tag string) bool {
	ctx.OpenFile = func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("//go:build " + tag + "\n\npackage p\n")), nil
	}
	ok, _ := ctx.MatchFile("", "tag.go")
	return ok
}

// goFileNames lists the .go files in dir including overlay additions,
// and reports whether any existed on disk before the edits.
func goFileNames(dir string, overlay map[string][]byte) (names []string, before bool, err error) {
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
			before = true
			names = append(names, e.Name())
		}
	}
	for path := range overlay {
		if filepath.Dir(path) == dir && strings.HasSuffix(path, ".go") {
			names = append(names, filepath.Base(path))
		}
	}
	// A move can introduce a package in a new directory.
	if err != nil && !(os.IsNotExist(err) && len(names) != 0 && missingPackageDir(dir)) {
		return nil, false, err
	}
	slices.Sort(names)
	return slices.Compact(names), before, nil
}

// On Windows ReadDir can report a missing path when a component is a
// regular file. Only allow a new package below an existing directory.
func missingPackageDir(dir string) bool {
	for path := dir; ; path = filepath.Dir(path) {
		info, err := os.Stat(path)
		if err == nil {
			return path != dir && info.IsDir()
		}
		if !os.IsNotExist(err) || filepath.Dir(path) == path {
			return false
		}
	}
}

var (
	// validPlatform lists the pairs gc builds (go tool dist list); the
	// rest have no known type sizes and fail to load.
	validPlatform = setOf("aix/ppc64", "android/386", "android/amd64",
		"android/arm", "android/arm64", "darwin/amd64", "darwin/arm64",
		"dragonfly/amd64", "freebsd/386", "freebsd/amd64", "freebsd/arm",
		"freebsd/arm64", "illumos/amd64", "ios/amd64",
		"ios/arm64", "js/wasm", "linux/386", "linux/amd64", "linux/arm",
		"linux/arm64", "linux/loong64", "linux/mips", "linux/mips64",
		"linux/mips64le", "linux/mipsle", "linux/ppc64", "linux/ppc64le",
		"linux/riscv64", "linux/s390x", "netbsd/386", "netbsd/amd64",
		"netbsd/arm", "netbsd/arm64", "openbsd/386", "openbsd/amd64",
		"openbsd/arm", "openbsd/arm64", "openbsd/ppc64", "openbsd/riscv64",
		"plan9/386", "plan9/amd64", "plan9/arm", "solaris/amd64",
		"wasip1/wasm", "windows/386", "windows/amd64", "windows/arm64")
)

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}
