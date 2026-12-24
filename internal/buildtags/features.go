package buildtags

import (
	"go/build/constraint"
	"strings"
)

// Level describes one GOARCH feature setting. Tags includes false entries
// so packages built for incompatible feature levels cannot share a pass.
type Level struct {
	Env  string
	Tags map[string]bool
}

// Levels returns the possible settings for each architecture mentioned
// through a feature tag. Other architectures need only the zero value.
func Levels(exprs []constraint.Expr) map[string][]Level {
	levels := map[string][]Level{}
	for _, expr := range exprs {
		expr.Eval(func(tag string) bool {
			if arch := featureArch[tag]; arch != "" {
				levels[arch] = archLevels[arch]
			}
			return false
		})
	}
	return levels
}

// Match internal/buildcfg.gogoarchTags, including cumulative levels.
var archLevels = map[string][]Level{}
var featureArch = map[string]string{}

func init() {
	add := func(arch, env string, cumulative bool, values ...string) {
		for i, value := range values {
			level := Level{Env: env + "=" + value, Tags: map[string]bool{}}
			for j, v := range values {
				tag := arch + "." + v
				featureArch[tag] = arch
				enabled := j == i || cumulative && j < i
				if arch == "arm64" && strings.HasPrefix(value, "v9.") && strings.HasPrefix(v, "v8.") {
					// v9.0 includes v8.5, v9.1 includes v8.6, and so on.
					enabled = v[3] <= value[3]+5
				}
				level.Tags[tag] = enabled
			}
			archLevels[arch] = append(archLevels[arch], level)
		}
	}
	add("386", "GO386", false, "sse2", "softfloat")
	add("amd64", "GOAMD64", true, "v1", "v2", "v3", "v4")
	add("arm", "GOARM", true, "5", "6", "7")
	add("arm64", "GOARM64", true, "v8.0", "v8.1", "v8.2", "v8.3", "v8.4", "v8.5", "v8.6", "v8.7", "v8.8", "v8.9", "v9.0", "v9.1", "v9.2", "v9.3", "v9.4", "v9.5")
	for _, suffix := range []string{"", "le"} {
		add("mips"+suffix, "GOMIPS", false, "hardfloat", "softfloat")
		add("mips64"+suffix, "GOMIPS64", false, "hardfloat", "softfloat")
		add("ppc64"+suffix, "GOPPC64", true, "power8", "power9", "power10")
	}
	add("riscv64", "GORISCV64", true, "rva20u64", "rva22u64", "rva23u64")
	// Both WebAssembly features are always enabled.
	archLevels["wasm"] = []Level{{Tags: map[string]bool{"wasm.satconv": true, "wasm.signext": true}}}
	featureArch["wasm.satconv"] = "wasm"
	featureArch["wasm.signext"] = "wasm"
}
