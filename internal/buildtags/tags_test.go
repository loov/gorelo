package buildtags

import (
	"go/build"
	"go/build/constraint"
	"io"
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
