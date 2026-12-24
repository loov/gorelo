package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
)

func BenchmarkListDependencies(b *testing.B) {
	for _, n := range []int{1000, 2000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			dir := b.TempDir()
			var src strings.Builder
			src.WriteString("package m\nconst Base=1\n")
			for i := range n {
				fmt.Fprintf(&src, "const X%d=Base\n", i)
			}
			for path, data := range map[string]string{"go.mod": "module example.com/m\n\ngo 1.24\n", "a.go": src.String()} {
				if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
					b.Fatal(err)
				}
			}
			ix, err := mast.Load(&mast.Config{Dir: dir}, ".")
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				files := collectDecls(ix, dir, nil)
				enrichDecls(ix, files, lsDetail{deps: true})
				if len(files[0].Decls[n].Deps) != 1 {
					b.Fatal("missing dependency")
				}
			}
		})
	}
}
