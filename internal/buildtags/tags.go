// Package buildtags shares platform matching and file selection between
// package indexing, relocation checks and verification.
package buildtags

import (
	"go/build/constraint"
	"maps"
	"slices"
	"strings"
)

// MaxCustomTags limits enumeration to 64 combinations per platform.
const MaxCustomTags = 6

// MatchOS includes the additional GOOS tags implied by some ports.
func MatchOS(goos, tag string) bool {
	return goos == tag || (tag == "unix" && IsUnix(goos)) ||
		(goos == "android" && tag == "linux") ||
		(goos == "ios" && tag == "darwin") ||
		(goos == "illumos" && tag == "solaris")
}

// IsUnix reports whether goos satisfies the unix build constraint.
func IsUnix(goos string) bool { return unixOS[goos] }

// Variables separates platform constraints from custom tags whose values
// the caller must supply. Tags the toolchain sets itself (see Toolchain)
// are in neither: no -tags flag controls them. Eval visits both sides
// even when one decides the result.
func Variables(exprs []constraint.Expr) (platform bool, other []string) {
	tags := make(map[string]bool)
	for _, e := range exprs {
		e.Eval(func(tag string) bool {
			switch {
			case KnownOS[tag] || KnownArch[tag] || featureArch[tag] != "" || tag == "unix":
				platform = true
			case !Toolchain(tag):
				tags[tag] = true
			}
			return false
		})
	}
	return platform, slices.Sorted(maps.Keys(tags))
}

// Toolchain reports whether the go command sets tag from the compiler,
// the Go version, GOEXPERIMENT, CGO_ENABLED or a build mode flag.
func Toolchain(tag string) bool {
	switch tag {
	case "cgo", "gc", "gccgo", "race", "msan", "asan":
		return true
	}
	return IsRelease(tag) || strings.HasPrefix(canonical(tag), "goexperiment.")
}

// IsRelease reports whether tag has the form go1.N.
func IsRelease(tag string) bool {
	minor, ok := strings.CutPrefix(tag, "go1.")
	return ok && minor != "" && strings.Trim(minor, "0123456789") == ""
}

// Selection returns a key with one byte per constraint, set to 1 if active.
func Selection(exprs []constraint.Expr, has func(string) bool) string {
	key := make([]byte, len(exprs))
	for i, e := range exprs {
		if e.Eval(has) {
			key[i] = 1
		}
	}
	return string(key)
}

// KnownOS and KnownArch copy the Go toolchain's lists (internal/syslist),
// which include ports that are reserved but not implemented: the go
// tool reads those names in file names as constraints too.
var KnownOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "nacl": true, "netbsd": true,
	"openbsd": true, "plan9": true, "solaris": true, "wasip1": true,
	"windows": true, "zos": true,
}

var unixOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"linux": true, "netbsd": true, "openbsd": true, "solaris": true,
}

var KnownArch = map[string]bool{
	"386": true, "amd64": true, "amd64p32": true, "arm": true,
	"armbe": true, "arm64": true, "arm64be": true, "loong64": true,
	"mips": true, "mipsle": true, "mips64": true, "mips64le": true,
	"mips64p32": true, "mips64p32le": true, "ppc": true, "ppc64": true,
	"ppc64le": true, "riscv": true, "riscv64": true, "s390": true,
	"s390x": true, "sparc": true, "sparc64": true, "wasm": true,
}
