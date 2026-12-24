package buildtags

import (
	"go/build/constraint"
	"go/version"
	"iter"
	"maps"
	"slices"
)

const maxSwitches = 8

// MaxAssignments bounds the product of custom and toolchain switches
// for one architecture level and release interval.
const MaxAssignments = 1 << maxSwitches

func canonical(tag string) string {
	if tag == "boringcrypto" {
		return "goexperiment.boringcrypto"
	}
	return tag
}

// Config represents a set of builds. Only tags relevant to the
// constraints are present. Assignments are shared and read-only.
type Config struct {
	GOOS, GOARCH string
	Tags         map[string]bool
}

// Has reports whether tag is enabled.
func (c Config) Has(tag string) bool {
	return tag == c.GOARCH || MatchOS(c.GOOS, tag) || c.Tags[canonical(tag)]
}

// Assignments returns possible non-platform tag assignments. Release
// tags are cumulative, so only one extra assignment per release is needed.
// Nil indicates the enumeration budget was exceeded.
func Assignments(exprs []constraint.Expr) []map[string]bool {
	_, custom := Variables(exprs)
	if len(custom) > MaxCustomTags {
		return nil
	}
	tags := map[string]bool{}
	for _, e := range exprs {
		e.Eval(func(tag string) bool {
			if Toolchain(tag) {
				tags[canonical(tag)] = true
			}
			return false
		})
	}
	var releases []string
	for _, tag := range slices.Sorted(maps.Keys(tags)) {
		if IsRelease(tag) {
			releases = append(releases, tag)
		} else {
			custom = append(custom, tag)
		}
	}
	if len(custom) > maxSwitches {
		return nil
	}
	slices.SortFunc(releases, version.Compare)
	var out []map[string]bool
	for n := range len(releases) + 1 {
		for mask := range 1 << len(custom) {
			values := make(map[string]bool, len(custom)+len(releases))
			for i, tag := range releases {
				values[tag] = i < n
			}
			for i, tag := range custom {
				values[tag] = mask&(1<<i) != 0
			}
			out = append(out, values)
		}
	}
	return out
}

// Compatible reports whether assignments a and b could describe the
// same build. A higher release implies every lower release, including
// releases only mentioned in the other package.
func Compatible(a, b map[string]bool) bool {
	for k, v := range a {
		if w, ok := b[k]; ok && v != w {
			return false
		}
		if !IsRelease(k) {
			continue
		}
		for tag, w := range b {
			if v == w || !IsRelease(tag) {
				continue
			}
			if (version.Compare(k, tag) > 0) == v {
				return false
			}
		}
	}
	return true
}

// Overlap reports whether both constraints could be active together.
// A malformed or excessively complex pair may overlap.
func Overlap(a, b string) bool {
	if a == "" || b == "" || a == b {
		return true
	}
	if KnownOS[a] && KnownOS[b] {
		return MatchOS(a, b) || MatchOS(b, a)
	}
	if KnownArch[a] && KnownArch[b] {
		return false
	}
	var exprs []constraint.Expr
	for _, tag := range []string{a, b} {
		e, err := constraint.Parse("//go:build " + tag)
		if err != nil {
			return true
		}
		exprs = append(exprs, e)
	}
	choices := Assignments(exprs)
	if choices == nil {
		return true
	}
	for cfg := range Configurations(exprs, choices) {
		if exprs[0].Eval(cfg.Has) && exprs[1].Eval(cfg.Has) {
			return true
		}
	}
	return false
}

// Configurations combines Assignments with architecture feature levels
// and all known OS/architecture pairs. Platforms reuse tag maps.
func Configurations(exprs []constraint.Expr, choices []map[string]bool) iter.Seq[Config] {
	return func(yield func(Config) bool) {
		levels := Levels(exprs)
		systems := slices.Sorted(maps.Keys(KnownOS))
		for _, arch := range slices.Sorted(maps.Keys(KnownArch)) {
			options := levels[arch]
			if len(options) == 0 {
				options = []Level{{}}
			}
			for _, level := range options {
				for _, tags := range choices {
					if level.Tags != nil {
						tags = maps.Clone(tags)
						maps.Copy(tags, level.Tags)
					}
					for _, os := range systems {
						if !yield(Config{os, arch, tags}) {
							return
						}
					}
				}
			}
		}
	}
}

// Matches reports whether two configurations can select the same build.
func (c Config) Matches(other Config) bool {
	return c.GOOS == other.GOOS && c.GOARCH == other.GOARCH && Compatible(c.Tags, other.Tags)
}
