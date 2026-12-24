package buildtags

import (
	"go/build"
	"go/build/constraint"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestPlatformSelectionMatchesGoBuild(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{"android", "ios", "illumos", "windows"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			ctx := build.Default
			ctx.GOOS = goos
			var exprs []constraint.Expr
			var want []byte
			for _, tag := range []string{"linux", "darwin", "solaris", "unix", goos} {
				line := "//go:build " + tag
				ctx.OpenFile = func(string) (io.ReadCloser, error) {
					return io.NopCloser(strings.NewReader(line + "\n\npackage p\n")), nil
				}
				ok, err := ctx.MatchFile("", "p.go")
				if err != nil {
					t.Fatal(err)
				}
				exprs = append(exprs, &constraint.TagExpr{Tag: tag})
				want = append(want, 0)
				if ok {
					want[len(want)-1] = 1
				}
			}
			got := Selection(exprs, func(tag string) bool { return MatchOS(goos, tag) })
			if got != string(want) {
				t.Fatalf("selected %v, go/build selected %v", []byte(got), want)
			}
		})
	}
}

func TestVariables(t *testing.T) {
	t.Parallel()
	tests := []struct {
		lines    []string
		platform bool
		other    []string
	}{
		{[]string{"linux"}, true, nil},
		{[]string{"amd64.v2 || arm.7 || arm64.v8.0 || ppc64le.power9 || riscv64.rva22u64 || mipsle.softfloat || wasm.satconv || 386.sse2 || arm.invalid"}, true, []string{"arm.invalid"}},
		{[]string{"unix"}, true, nil},
		{[]string{"arm64 && !purego"}, true, []string{"purego"}},
		{[]string{"cgo || gc || gccgo", "race || msan || asan"}, false, nil},
		{[]string{"go1.21 && goexperiment.rangefunc", "integration"}, false, []string{"integration"}},
		{[]string{"go1.preview || go1.21foo || go1.23"}, false, []string{"go1.21foo", "go1.preview"}},
		{[]string{"b || a", "a && !windows"}, true, []string{"a", "b"}},
	}
	for _, tt := range tests {
		var exprs []constraint.Expr
		for _, line := range tt.lines {
			e, err := constraint.Parse("//go:build " + line)
			if err != nil {
				t.Fatal(err)
			}
			exprs = append(exprs, e)
		}
		platform, other := Variables(exprs)
		if platform != tt.platform || !slices.Equal(other, tt.other) {
			t.Errorf("Variables(%q) = %v, %q; want %v, %q", tt.lines, platform, other, tt.platform, tt.other)
		}
	}
}

func TestBoringAlias(t *testing.T) {
	t.Parallel()
	expr, err := constraint.Parse("//go:build boringcrypto")
	if err != nil {
		t.Fatal(err)
	}
	if _, custom := Variables([]constraint.Expr{expr}); len(custom) != 0 {
		t.Fatal("classified boringcrypto as a custom tag")
	}
}

func TestOverlap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"linux && amd64", "darwin", false},
		{"linux || darwin", "windows", false},
		{"linux || darwin", "!linux || darwin", true},
		{"go1.22", "!go1.21", false},
		{"amd64.v3", "!amd64.v2", false},
		{"android", "linux", true},
		{"boringcrypto", "!goexperiment.boringcrypto", false},
	} {
		if Overlap(tc.a, tc.b) != tc.want || Overlap(tc.b, tc.a) != tc.want {
			t.Errorf("overlap(%q,%q) want %v", tc.a, tc.b, tc.want)
		}
	}
}
