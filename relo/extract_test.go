package relo

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ed "github.com/loov/gorelo/edit"
	"github.com/loov/gorelo/mast"
)

func groupedRenames(t testing.TB, n int) *compileCtx {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var src strings.Builder
	src.WriteString("package p\nconst (\n")
	for i := range n {
		fmt.Fprintf(&src, "A%d = %d\n", i, i)
	}
	src.WriteString(")\n")
	for name, data := range map[string]string{"go.mod": "module example.com/m\n\ngo 1.21\n", "a.go": src.String()} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := mast.Load(&mast.Config{Dir: dir}, ".")
	if err != nil {
		t.Fatal(err)
	}
	var relos []Relo
	for i := range n {
		relos = append(relos, Relo{Ident: ix.FindDef(fmt.Sprint("A", i), ""), Rename: fmt.Sprint("B", i), MoveTo: filepath.Join(dir, "b.go")})
	}
	cc := &compileCtx{ix: ix, plan: &Plan{}, opts: &Options{}, pkgByDir: buildPkgByDir(ix), imports: &importSet{byFile: make(map[string]*importChange)}}
	cc.resolved, err = cc.resolve(relos)
	if err != nil {
		t.Fatal(err)
	}
	cc.spans, err = computeSpans(cc)
	if err != nil {
		t.Fatal(err)
	}
	return cc
}

func TestGroupRewriteOnce(t *testing.T) {
	t.Parallel()
	cc := groupedRenames(t, 4)
	cc.edits = &ed.Plan{}
	rewriteAllCrossFileQualifiers(cc)
	if got := len(cc.edits.Primitives()); got != 4 {
		t.Fatalf("got %d edits for four names", got)
	}
}

func BenchmarkGroupRewrite(b *testing.B) {
	for _, n := range []int{100, 200} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			cc := groupedRenames(b, n)
			b.ReportAllocs()
			for b.Loop() {
				cc.edits = &ed.Plan{}
				rewriteAllCrossFileQualifiers(cc)
			}
		})
	}
}
