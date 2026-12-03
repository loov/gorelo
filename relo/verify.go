package relo

import (
	"fmt"
	"go/build/constraint"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/loov/gorelo/mast"
)

// Verify type-checks the packages the plan edits, and the packages
// that import them, with the plan's contents in place. It returns an
// error listing every type error that the unedited tree does not have,
// so a module with errors of its own can still be refactored. Each
// build configuration a touched file asks for is checked along with
// the host's.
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

	var report []string
	for _, env := range buildConfigs(ix, plan) {
		after, err := typeErrors(moduleDir, env, overlay, patterns)
		if err != nil {
			return err
		}
		if len(after) == 0 {
			continue
		}
		before, err := typeErrors(moduleDir, env, nil, existing)
		if err != nil {
			return err
		}
		var label string
		if len(env) > 0 {
			label = " (" + strings.Join(env[:2], " ") + ")"
		}
		for _, e := range newErrors(before, after, edited) {
			pos := e.Pos
			if rel, err := filepath.Rel(moduleDir, pos); err == nil && !strings.HasPrefix(rel, "..") {
				pos = rel
			}
			report = append(report, pos+": "+e.Msg+label)
		}
	}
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

// buildConfigs returns the environment additions to check the plan
// under: none for the host, plus a GOOS/GOARCH pair for each touched
// file that names a platform in its file name or build constraint and
// that the host does not build.
func buildConfigs(ix *mast.Index, plan *Plan) [][]string {
	configs := [][]string{nil}
	seen := map[string]bool{runtime.GOOS + "/" + runtime.GOARCH: true}
	for _, fe := range plan.Edits {
		src := fe.Content
		if fe.IsDelete {
			if f := ix.FilesByPath[fe.Path]; f != nil {
				src = string(f.Src)
			}
		}
		goos, goarch, ok := fileConfig(filepath.Base(fe.Path), src)
		if !ok || seen[goos+"/"+goarch] {
			continue
		}
		seen[goos+"/"+goarch] = true
		configs = append(configs, []string{"GOOS=" + goos, "GOARCH=" + goarch, "CGO_ENABLED=0"})
	}
	return configs
}

// fileConfig picks a GOOS/GOARCH pair that builds the file named name
// with content src, preferring the host's values. It reports false
// when the file names no platform or no candidate pair satisfies it.
func fileConfig(name, src string) (goos, goarch string, ok bool) {
	var expr constraint.Expr
	for _, line := range strings.Split(src, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			break
		}
		if constraint.IsGoBuild(line) {
			expr, _ = constraint.Parse(line)
		}
	}

	var oses, arches []string
	addTag := func(tag string) {
		switch {
		case knownGOOS[tag]:
			oses = append(oses, tag)
		case knownGOARCH[tag]:
			arches = append(arches, tag)
		}
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimSuffix(name, ".go"), "_test"), "_")
	if n := len(parts); n > 1 {
		addTag(parts[n-1])
		if n > 2 && knownGOARCH[parts[n-1]] {
			addTag(parts[n-2])
		}
	}
	if expr != nil {
		expr.Eval(func(tag string) bool { addTag(tag); return false })
	}
	if len(oses) == 0 && len(arches) == 0 {
		return "", "", false
	}
	oses = append(oses, runtime.GOOS)
	arches = append(arches, runtime.GOARCH, "amd64", "arm64", "wasm", "ppc64", "s390x")

	matches := func(goos, goarch string) bool {
		if only := onlyGOARCH[goos]; (only != "" && only != goarch) || (only == "" && goarch == "wasm") {
			return false
		}
		// File name suffixes must match exactly.
		if n := len(parts); n > 1 {
			last := parts[n-1]
			if knownGOARCH[last] {
				if last != goarch || (n > 2 && knownGOOS[parts[n-2]] && parts[n-2] != goos) {
					return false
				}
			} else if knownGOOS[last] && last != goos {
				return false
			}
		}
		if expr == nil {
			return true
		}
		return expr.Eval(func(tag string) bool {
			return tag == goos || tag == goarch || (tag == "unix" && unixGOOS[goos])
		})
	}
	for _, o := range oses {
		for _, a := range arches {
			if matches(o, a) {
				return o, a, true
			}
		}
	}
	return "", "", false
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
	// onlyGOARCH names the one architecture a GOOS is checked with.
	onlyGOARCH = map[string]string{"aix": "ppc64", "js": "wasm", "wasip1": "wasm", "zos": "s390x",
		"dragonfly": "amd64", "illumos": "amd64", "solaris": "amd64", "plan9": "amd64", "ios": "arm64"}
	unixGOOS = setOf("aix", "android", "darwin", "dragonfly", "freebsd",
		"illumos", "ios", "linux", "netbsd", "openbsd", "solaris")
)

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}
