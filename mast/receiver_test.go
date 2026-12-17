package mast

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestReceiverTypeName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		src  string
		want string
	}{
		{"func (t T) M() {}", "T"},
		{"func (t *T) M() {}", "T"},
		{"func (t (*T)) M() {}", "T"},
		{"func (t T[K]) M() {}", "T"},
		{"func (t *T[K, V]) M() {}", "T"},
		{"func F() {}", ""},
	}
	for _, tt := range tests {
		f, err := parser.ParseFile(token.NewFileSet(), "p.go", "package p\n"+tt.src, 0)
		if err != nil {
			t.Fatal(err)
		}
		fd := f.Decls[0].(*ast.FuncDecl)
		if got := ReceiverTypeName(fd.Recv); got != tt.want {
			t.Errorf("%s: ReceiverTypeName = %q, want %q", tt.src, got, tt.want)
		}
	}
}
