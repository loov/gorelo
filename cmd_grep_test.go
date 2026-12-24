package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
)

func TestCompileContentGlob(t *testing.T) {
	tests := []struct {
		pattern string
		match   []string
		noMatch []string
		err     bool
	}{
		{pattern: "ctx.Done()", match: []string{"<-ctx.Done()"}, noMatch: []string{"ctxxDone()"}},
		{pattern: "for*range", match: []string{"for _, x := range", "for\n\trange"}},
		{pattern: "b??m", match: []string{"boom"}, noMatch: []string{"bom"}},
		{pattern: "a|b", match: []string{"a", "b"}, noMatch: []string{"c"}},
		{pattern: `a \|\| b`, match: []string{"a || b"}, noMatch: []string{"a ", " b"}},
		{pattern: `x\*`, match: []string{"x*"}, noMatch: []string{"xy"}},
		{pattern: `x\?`, match: []string{"x?"}, noMatch: []string{"xy"}},
		{pattern: `a\\|b`, match: []string{`a\`, "b"}, noMatch: []string{"a"}},
		{pattern: `a\b`, match: []string{`a\b`}},
		{pattern: "é?", match: []string{"éx"}, noMatch: []string{"e"}},
		{pattern: "", err: true},
		{pattern: "a|", err: true},
		{pattern: "|a", err: true},
		{pattern: "x || y", err: true},
	}
	for _, tt := range tests {
		re, err := compileContentGlob(tt.pattern)
		if tt.err {
			if err == nil {
				t.Errorf("%q: want error, got %v", tt.pattern, re)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", tt.pattern, err)
			continue
		}
		for _, s := range tt.match {
			if !re.MatchString(s) {
				t.Errorf("%q should match %q", tt.pattern, s)
			}
		}
		for _, s := range tt.noMatch {
			if re.MatchString(s) {
				t.Errorf("%q should not match %q", tt.pattern, s)
			}
		}
	}
}

func BenchmarkGrepLongLine(b *testing.B) {
	for _, n := range []int{10000, 20000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			ix := &mast.Index{Fset: token.NewFileSet()}
			src := []byte("package p\nfunc F(){ _ = \"" + strings.Repeat("x", n) + "\" }\n")
			f, err := parser.ParseFile(ix.Fset, "a.go", src, 0)
			if err != nil {
				b.Fatal(err)
			}
			file := &mast.File{Path: "a.go", Syntax: f, Src: src}
			fd := f.Decls[0].(*ast.FuncDecl)
			re := regexp.MustCompile(".")
			b.ReportAllocs()
			for b.Loop() {
				r, ok := grepDecl(ix, ".", file, fd, re)
				if !ok || len(r.Matches) != 1 {
					b.Fatal("expected one matching line")
				}
			}
		})
	}
}
