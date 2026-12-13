package relo

import (
	"bytes"
	"fmt"
	"go/build"
	"go/build/constraint"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"
	"golang.org/x/tools/go/packages"

	"github.com/loov/gorelo/mast"
)

// Verify type-checks the packages the plan edits, and the packages
// that import them, with the plan's contents in place. It returns an
// error listing every type error that the unedited tree does not have,
// so a module with errors of its own can still be refactored. Besides
// the host's, it checks enough platform and tag configurations to
// build every file of every checked package.
func Verify(ix *mast.Index, plan *Plan) error {
	if len(plan.Edits) == 0 {
		return nil
	}

	overlay := make(map[string][]byte)
	dirs := make(map[string]bool)
	edited := make(map[string]bool)
	for _, fe := range plan.Edits {
		dirs[filepath.Dir(fe.Path)] = true
		edited[fe.Path] = true
		if fe.IsDelete {
			// An overlay cannot remove a file; one excluded by its
			// build constraint is ignored like a missing one.
			overlay[fe.Path] = []byte("//go:build ignore\n\npackage ignore\n")
			continue
		}
		overlay[fe.Path] = []byte(fe.Content)
	}

	// Every package that imports an edited one, directly or through
	// others, sees its new API: an alias or an embedded type can carry
	// it to packages that never import the edited one.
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
		if !hasGoFiles(dir, overlay) {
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
	var g errgroup.Group
	// Each load type-checks every checked package; a few at a time
	// keeps memory bounded on large trees.
	g.SetLimit(4)
	for i, c := range configs {
		g.Go(func() error {
			after, err := typeErrors(moduleDir, c.env(), overlay, patterns)
			if err != nil || len(after) == 0 {
				return err
			}
			before, err := typeErrors(moduleDir, c.env(), nil, existing)
			if err != nil {
				return err
			}
			for _, e := range newErrors(before, after, edited) {
				pos := e.Pos
				if rel, err := filepath.Rel(moduleDir, pos); err == nil && !strings.HasPrefix(rel, "..") {
					pos = rel
				}
				reports[i] = append(reports[i], pos+": "+e.Msg+c.label())
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	report := slices.Concat(reports...)
	if len(report) == 0 {
		return nil
	}
	return fmt.Errorf("plan introduces type errors:\n\t%s", strings.Join(report, "\n\t"))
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

// typeErrors loads patterns with the given environment additions and
// overlay and returns their errors, each once.
func typeErrors(dir string, env []string, overlay map[string][]byte, patterns []string) ([]packages.Error, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
			packages.NeedImports | packages.NeedTypes | packages.NeedSyntax,
		Dir:     dir,
		Env:     append(os.Environ(), env...),
		Overlay: overlay,
		Tests:   true,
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

// hasGoFiles reports whether dir holds a Go file once overlay, where
// deleted files are build-ignored, is applied.
func hasGoFiles(dir string, overlay map[string][]byte) bool {
	names := make(map[string]bool)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
			names[filepath.Join(dir, e.Name())] = true
		}
	}
	for path, content := range overlay {
		if filepath.Dir(path) == dir {
			names[path] = !strings.HasPrefix(string(content), "//go:build ignore\n")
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
}

// env returns the environment additions that select c.
func (c buildConfig) env() []string {
	if c.goos == "" {
		return nil
	}
	env := []string{"GOOS=" + c.goos, "GOARCH=" + c.goarch, "CGO_ENABLED=0"}
	if len(c.tags) > 0 {
		env = append(env, "GOFLAGS="+strings.TrimSpace(os.Getenv("GOFLAGS")+" -tags="+strings.Join(c.tags, ",")))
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

// matches reports whether c builds the file dir/name, with overlay
// standing in for the files it holds.
func (c buildConfig) matches(dir, name string, overlay map[string][]byte) bool {
	ctx := build.Default
	if c.goos != "" {
		ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = c.goos, c.goarch, false
	}
	ctx.BuildTags = c.tags
	ctx.OpenFile = func(path string) (io.ReadCloser, error) {
		if src, ok := overlay[path]; ok {
			return io.NopCloser(bytes.NewReader(src)), nil
		}
		return os.Open(path)
	}
	ok, err := ctx.MatchFile(dir, name)
	return err == nil && ok
}

// buildConfigs returns the configurations that together build every Go
// file in dirs that a supported platform and tag set can build: the
// host's first, then one for each file the earlier ones leave out. A
// configuration is added only for a file no earlier one builds, so
// files that want the same platform share one load.
func buildConfigs(dirs []string, overlay map[string][]byte) ([]buildConfig, error) {
	configs := []buildConfig{{}}
	for _, dir := range dirs {
		for _, name := range goFileNames(dir, overlay) {
			if slices.ContainsFunc(configs, func(c buildConfig) bool { return c.matches(dir, name, overlay) }) {
				continue
			}
			c, err := fileConfig(dir, name, overlay)
			if err != nil {
				return nil, err
			}
			if c.goos != "" {
				configs = append(configs, c)
			}
		}
	}
	return configs, nil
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
		if filepath.Dir(path) == dir {
			names = append(names, filepath.Base(path))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// fileConfig picks a configuration that builds dir/name, trying the
// platforms and tags the file names before common ones. It reports
// the zero value when no supported platform builds the file, such as one for
// GOARCH=ppc or one marked ignore.
func fileConfig(dir, name string, overlay map[string][]byte) (buildConfig, error) {
	src, ok := overlay[filepath.Join(dir, name)]
	if !ok {
		src, _ = os.ReadFile(filepath.Join(dir, name))
	}

	var oses, arches, tags, mixed []string
	// A tag used with only one polarity can always be set to satisfy
	// that occurrence. Only tags used both ways need a search.
	positive, negative := map[string]bool{}, map[string]bool{}
	var collect func(constraint.Expr, bool)
	collect = func(e constraint.Expr, neg bool) {
		switch e := e.(type) {
		case *constraint.NotExpr:
			collect(e.X, !neg)
		case *constraint.AndExpr:
			collect(e.X, neg)
			collect(e.Y, neg)
		case *constraint.OrExpr:
			collect(e.X, neg)
			collect(e.Y, neg)
		case *constraint.TagExpr:
			tag := e.Tag
			switch {
			case knownGOOS[tag]:
				oses = append(oses, tag)
			case knownGOARCH[tag]:
				arches = append(arches, tag)
			case implicitTags[tag], strings.HasPrefix(tag, "go1."), strings.HasPrefix(tag, "goexperiment."):
			case neg:
				negative[tag] = true
			default:
				positive[tag] = true
			}
		}
	}
	if expr, err := constraint.Parse("//go:build " + mast.BuildTag(name, src)); err == nil {
		collect(expr, false)
	}
	for _, tag := range sortedKeys(positive) {
		if negative[tag] {
			mixed = append(mixed, tag)
		} else {
			tags = append(tags, tag)
		}
	}
	oses = append(oses, runtime.GOOS, "linux", "windows")
	arches = append(arches, runtime.GOARCH, "amd64", "arm64", "386", "wasm", "ppc64", "s390x")

	// Bound the search just as mast does when partitioning files.
	const maxMixed = 6
	for mask := range 1 << min(len(mixed), maxMixed) {
		ts := tags
		for i, tag := range mixed {
			if mask&(1<<i) != 0 {
				ts = append(ts, tag)
			}
		}
		for _, o := range oses {
			for _, a := range arches {
				if !validPlatform[o+"/"+a] {
					continue
				}
				c := buildConfig{goos: o, goarch: a, tags: ts}
				if c.matches(dir, name, overlay) {
					return c, nil
				}
			}
		}
	}
	if len(mixed) > maxMixed {
		return buildConfig{}, fmt.Errorf("cannot verify %q: more than %d build tags occur both positively and negatively", filepath.Join(dir, name), maxMixed)
	}
	return buildConfig{}, nil
}

// Platform lists from go/build's syslist.go.
var (
	knownGOOS = setOf("aix", "android", "darwin", "dragonfly", "freebsd",
		"illumos", "ios", "js", "linux", "netbsd", "openbsd", "plan9",
		"solaris", "wasip1", "windows", "zos")
	knownGOARCH = setOf("386", "amd64", "amd64p32", "arm", "armbe", "arm64",
		"arm64be", "loong64", "mips", "mipsle", "mips64", "mips64le", "mips64p32",
		"mips64p32le", "ppc", "ppc64", "ppc64le", "riscv", "riscv64", "s390",
		"s390x", "sparc", "sparc64", "wasm")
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
	// implicitTags are set by the toolchain or mean "never build", so
	// they are not passed with -tags.
	implicitTags = setOf("unix", "cgo", "gc", "gccgo", "ignore", "race", "msan", "asan")
)

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}
