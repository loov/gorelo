package relo

import (
	"errors"
	"fmt"
	"go/build"
	"go/build/constraint"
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
// apart. Besides the host's, it checks enough platform and tag
// configurations to build every file of every checked package.
func Verify(ix *mast.Index, plan *Plan) error {
	if len(plan.Edits) == 0 {
		return nil
	}

	overlay := make(map[string][]byte)
	dirs := make(map[string]bool)
	edited := make(map[string]bool)
	deleted := make(map[string]bool)
	for _, fe := range plan.Edits {
		dirs[filepath.Dir(fe.Path)] = true
		edited[fe.Path] = true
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
		if !hasGoFiles(dir, overlay, deleted) {
			continue
		}
		patterns = append(patterns, dir)
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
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
			reports[i], loadReports[i] = splitErrors(moduleDir, c, newErrors(before, after, edited))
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

// newErrors returns the errors in after that before does not have.
// Lines shift with the edits, so errors match by file and message.
// Moved code takes its errors to another file, so an error left over
// in an edited file may also match one with the same message in any
// other edited file.
func newErrors(before, after []packages.Error, edited map[string]bool) []packages.Error {
	type key struct{ file, msg string }
	seen := make(map[key]int)
	for _, e := range before {
		seen[key{errFile(e.Pos), e.Msg}]++
	}
	var rest []packages.Error
	for _, e := range after {
		k := key{errFile(e.Pos), e.Msg}
		if seen[k] > 0 {
			seen[k]--
			continue
		}
		rest = append(rest, e)
	}
	moved := make(map[string]int)
	for k, n := range seen {
		if edited[k.file] {
			moved[k.msg] += n
		}
	}
	var report []packages.Error
	for _, e := range rest {
		if edited[errFile(e.Pos)] && moved[e.Msg] > 0 {
			moved[e.Msg]--
			continue
		}
		report = append(report, e)
	}
	return report
}

// errFile strips the line and column from an error position.
func errFile(pos string) string {
	for range 2 {
		i := strings.LastIndexByte(pos, ':')
		if i < 0 {
			break
		}
		if _, err := strconv.Atoi(pos[i+1:]); err != nil {
			break
		}
		pos = pos[:i]
	}
	return pos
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

// hasGoFiles reports whether dir holds a Go file once overlay is
// applied and the deleted files are gone.
func hasGoFiles(dir string, overlay map[string][]byte, deleted map[string]bool) bool {
	names := make(map[string]bool)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
			names[filepath.Join(dir, e.Name())] = true
		}
	}
	for path := range overlay {
		if filepath.Dir(path) == dir && strings.HasSuffix(path, ".go") {
			names[path] = !deleted[path]
		}
	}
	for _, ok := range names {
		if ok {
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
		for _, name := range goFileNames(dir, overlay) {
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
	selections := make(map[string]bool)
	for _, target := range targets {
		goos, arch, _ := strings.Cut(target, "/")
		for _, cgo := range []bool{true, false} {
			if cgo && (!host.CgoEnabled || target != targets[0]) {
				continue
			}
			ctx := host
			ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = goos, arch, cgo
			matches := make(map[string]bool)
			has := func(tag string) bool {
				if v, ok := matches[tag]; ok {
					return v
				}
				matches[tag] = toolchainTag(ctx, tag)
				return matches[tag]
			}
			for mask := range 1 << len(tags) {
				c := buildConfig{goos: goos, goarch: arch, cgo: cgo}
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

// goFileNames lists the .go files in dir once overlay is applied.
func goFileNames(dir string, overlay map[string][]byte) []string {
	var names []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
			names = append(names, e.Name())
		}
	}
	for path := range overlay {
		if filepath.Dir(path) == dir && strings.HasSuffix(path, ".go") {
			names = append(names, filepath.Base(path))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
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
