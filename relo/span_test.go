package relo

import (
	"fmt"
	"go/ast"
	"go/parser"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
)

func TestFindEnclosingDecl(t *testing.T) {
	t.Parallel()

	src := `package p

type Foo struct{}

func Bar() {}

var X = 1
`
	file, _ := parseSource(t, src)

	tests := []struct {
		name      string
		identName string
		wantKind  string // "FuncDecl" or "GenDecl"
	}{
		{"type", "Foo", "GenDecl"},
		{"func", "Bar", "FuncDecl"},
		{"var", "X", "GenDecl"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ident := findIdentByName(file, tt.identName)
			if ident == nil {
				t.Fatalf("ident %q not found", tt.identName)
			}
			decl := findEnclosingDecl(file, ident)
			if decl == nil {
				t.Fatalf("no enclosing decl for %q", tt.identName)
			}
			got := declKind(decl)
			if got != tt.wantKind {
				t.Errorf("enclosing decl kind = %s, want %s", got, tt.wantKind)
			}
		})
	}
}

// declKind returns a short name for the concrete declaration type.
func declKind(decl ast.Decl) string {
	switch decl.(type) {
	case *ast.FuncDecl:
		return "FuncDecl"
	case *ast.GenDecl:
		return "GenDecl"
	}
	return fmt.Sprintf("%T", decl)
}

func TestFindEnclosingDecl_NotFound(t *testing.T) {
	t.Parallel()

	file, _ := parseSource(t, "package p\nvar X = 1\n")
	fake := &ast.Ident{Name: "fake"}
	decl := findEnclosingDecl(file, fake)
	if decl != nil {
		t.Errorf("expected nil for unknown ident, got %T", decl)
	}
}

func TestFindSpecForIdent(t *testing.T) {
	t.Parallel()

	src := `package p

const (
	A = 1
	B = 2
	C = 3
)
`
	file, _ := parseSource(t, src)
	gd := file.Decls[0].(*ast.GenDecl)

	identB := findIdentByName(file, "B")
	spec := findSpecForIdent(gd, identB)
	if spec == nil {
		t.Fatal("expected to find spec for B")
	}
	vs, ok := spec.(*ast.ValueSpec)
	if !ok {
		t.Fatalf("expected *ast.ValueSpec, got %T", spec)
	}
	if vs.Names[0].Name != "B" {
		t.Errorf("expected spec for B, got %s", vs.Names[0].Name)
	}

	// Not found case.
	fake := &ast.Ident{Name: "Z"}
	if findSpecForIdent(gd, fake) != nil {
		t.Error("expected nil for ident not in GenDecl")
	}
}

func TestExprListUsesIota(t *testing.T) {
	t.Parallel()

	tests := []struct {
		src  string
		want bool
	}{
		{"iota", true},
		{"iota + 1", true},
		{"1 << iota", true},
		{"42", false},
		{`"hello"`, false},
		{"x + y", false},
	}
	for _, tt := range tests {
		t.Run(tt.src, func(t *testing.T) {
			t.Parallel()

			expr, err := parser.ParseExpr(tt.src)
			if err != nil {
				t.Fatal(err)
			}
			got := exprListUsesIota(&mast.Index{}, []ast.Expr{expr})
			if got != tt.want {
				t.Errorf("exprListUsesIota(%q) = %v, want %v", tt.src, got, tt.want)
			}
		})
	}
}

func TestComputeSpans_MultiNameValueSpecPartialMove(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": "package p\n\nvar X, Y = 1, 2\n",
	})

	ident := findDefIdentInIndex(ix, "X")
	if ident == nil {
		t.Fatal("var X not found")
	}

	grp := ix.Group(ident)
	var defIdent *mast.Ident
	for _, id := range grp.Idents {
		if id.Kind == mast.IdentDef {
			defIdent = id
			break
		}
	}

	pkgDir := filepath.Dir(ix.Pkgs[0].Files[0].Path)
	rr := &resolvedRelo{
		Group:      grp,
		DefIdent:   defIdent,
		File:       defIdent.File,
		TargetFile: filepath.Join(pkgDir, "target.go"),
		TargetName: "X",
	}

	_, err := computeSpans(&compileCtx{ix: ix, resolved: []*resolvedRelo{rr}, plan: &Plan{}})
	if !errContains(err, `"X" and "Y" share one declaration`) {
		t.Errorf("expected multi-name error, got: %v", err)
	}
}

func TestCheckConstBlock_DifferentTargets(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": `package p

const (
	A = iota
	B
	C
)
`,
	})

	pkgDir := filepath.Dir(ix.Pkgs[0].Files[0].Path)

	// Build a resolvedRelo for each const in the iota block, sending A and B
	// to different target files.
	names := []string{"A", "B", "C"}
	targets := []string{
		filepath.Join(pkgDir, "target1.go"),
		filepath.Join(pkgDir, "target2.go"), // different target
		filepath.Join(pkgDir, "target1.go"),
	}

	var resolved []*resolvedRelo
	for i, name := range names {
		ident := findDefIdentInIndex(ix, name)
		if ident == nil {
			t.Fatalf("ident %q not found", name)
		}
		grp := ix.Group(ident)
		var defIdent *mast.Ident
		for _, id := range grp.Idents {
			if id.Kind == mast.IdentDef {
				defIdent = id
				break
			}
		}
		resolved = append(resolved, &resolvedRelo{
			Group:      grp,
			DefIdent:   defIdent,
			File:       defIdent.File,
			TargetFile: targets[i],
			TargetName: name,
		})
	}

	plan := &Plan{}
	_, err := computeSpans(&compileCtx{ix: ix, resolved: resolved, plan: plan})
	if err == nil {
		t.Fatal("expected error for iota block with different targets, got nil")
	}
	if !errContains(err, "depends on iota") {
		t.Errorf("expected iota error, got: %v", err)
	}
}

func TestCheckConstBlock_SameTarget(t *testing.T) {
	t.Parallel()

	ix := loadTestIndex(t, map[string]string{
		"main.go": `package p

const (
	A = iota
	B
	C
)
`,
	})

	pkgDir := filepath.Dir(ix.Pkgs[0].Files[0].Path)
	target := filepath.Join(pkgDir, "target.go")

	var resolved []*resolvedRelo
	for _, name := range []string{"A", "B", "C"} {
		ident := findDefIdentInIndex(ix, name)
		if ident == nil {
			t.Fatalf("ident %q not found", name)
		}
		grp := ix.Group(ident)
		var defIdent *mast.Ident
		for _, id := range grp.Idents {
			if id.Kind == mast.IdentDef {
				defIdent = id
				break
			}
		}
		resolved = append(resolved, &resolvedRelo{
			Group:      grp,
			DefIdent:   defIdent,
			File:       defIdent.File,
			TargetFile: target,
			TargetName: name,
		})
	}

	plan := &Plan{}
	_, err := computeSpans(&compileCtx{ix: ix, resolved: resolved, plan: plan})
	if err != nil {
		t.Fatalf("expected no error when all iota specs go to same target, got: %v", err)
	}
}

func TestSpecByteRange_AdjacentSpecs_NoBoundaryOverlap(t *testing.T) {
	t.Parallel()

	src := "package p\n\nconst (\n\tA = 1\n\tB = 2\n\tC = 3\n)\n"
	ix := loadTestIndex(t, map[string]string{
		"main.go": src,
	})

	file := ix.Pkgs[0].Files[0]
	gd := file.Syntax.Decls[0].(*ast.GenDecl)

	// Compute ranges for all three specs.
	type specRange struct {
		name       string
		start, end int
	}
	var ranges []specRange
	for _, spec := range gd.Specs {
		vs := spec.(*ast.ValueSpec)
		start, end := specByteRange(ix.Fset, spec, file)
		ranges = append(ranges, specRange{
			name:  vs.Names[0].Name,
			start: start,
			end:   end,
		})
	}

	// Verify no overlap: each range's start should be >= the previous range's end.
	for i := 1; i < len(ranges); i++ {
		prev := ranges[i-1]
		curr := ranges[i]
		if curr.start < prev.end {
			t.Errorf("overlap between %s [%d,%d) and %s [%d,%d)",
				prev.name, prev.start, prev.end,
				curr.name, curr.start, curr.end)
		}
	}

	// Each spec's text should contain exactly one trailing newline (not more).
	content := string(fileContent(file))
	for _, r := range ranges {
		text := content[r.start:r.end]
		trimmed := strings.TrimRight(text, "\n")
		nlCount := len(text) - len(trimmed)
		if nlCount != 1 {
			t.Errorf("spec %s text %q has %d trailing newlines, want 1",
				r.name, text, nlCount)
		}
	}
}

func TestSpecByteRange_BlankLineBetweenSpecs(t *testing.T) {
	t.Parallel()

	src := "package p\n\nconst (\n\tA = 1\n\n\tB = 2\n)\n"
	ix := loadTestIndex(t, map[string]string{
		"main.go": src,
	})

	file := ix.Pkgs[0].Files[0]
	gd := file.Syntax.Decls[0].(*ast.GenDecl)
	content := string(fileContent(file))

	specA := gd.Specs[0]
	specB := gd.Specs[1]

	startA, endA := specByteRange(ix.Fset, specA, file)
	startB, endB := specByteRange(ix.Fset, specB, file)

	// A should claim only one trailing newline, not the blank line.
	textA := content[startA:endA]
	if strings.HasSuffix(textA, "\n\n") {
		t.Errorf("spec A should not claim multiple trailing newlines, got %q", textA)
	}

	// B should not overlap with A.
	if startB < endA {
		t.Errorf("spec B [%d,%d) overlaps with spec A [%d,%d)", startB, endB, startA, endA)
	}
}

func TestPrependKeyword(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		text    string
		keyword string
		want    string
	}{
		{
			name:    "simple",
			text:    "Foo = 1",
			keyword: "const",
			want:    "const Foo = 1",
		},
		{
			name:    "with doc comment",
			text:    "// Doc\nFoo = 1",
			keyword: "var",
			want:    "// Doc\nvar Foo = 1",
		},
		{
			name:    "blank line then code",
			text:    "\n// Doc\nFoo int",
			keyword: "type",
			want:    "\n// Doc\ntype Foo int",
		},
		{
			name:    "block doc comment",
			text:    "/* Doc */\nFoo = 1",
			keyword: "const",
			want:    "/* Doc */\nconst Foo = 1",
		},
		{
			name:    "multi-line block doc comment",
			text:    "/*\n\tFoo = 1\n*/\nFoo = 1",
			keyword: "const",
			want:    "/*\n\tFoo = 1\n*/\nconst Foo = 1",
		},
		{
			name:    "block comment before code",
			text:    "\t/* a */ Foo = 1",
			keyword: "var",
			want:    "/* a */ var Foo = 1",
		},
		{
			name:    "all comments",
			text:    "// only comment",
			keyword: "const",
			want:    "const // only comment",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := prependKeyword(tt.text, tt.keyword)
			if got != tt.want {
				t.Errorf("prependKeyword(%q, %q) = %q, want %q", tt.text, tt.keyword, got, tt.want)
			}
		})
	}
}

func TestByteRange_CRLF(t *testing.T) {
	t.Parallel()

	src := "package p\r\n\r\nfunc A() {} // a\r\n\r\nfunc B() {}\r\n\r\nconst (\r\n\tC = 1 /* c\r\ncontinued */\r\n\tD = 2\r\n)\r\n"
	syntax, fset := parseSource(t, src)
	file := &mast.File{Src: []byte(src), Syntax: syntax}

	fn := syntax.Decls[0].(*ast.FuncDecl)
	start, end := declByteRange(fset, fn, fn.Doc, file)
	if got, want := src[start:end], "func A() {} // a\r\n\r\n"; got != want {
		t.Errorf("declByteRange = %q, want %q", got, want)
	}

	gd := syntax.Decls[2].(*ast.GenDecl)
	start, end = specByteRange(fset, gd.Specs[0], file)
	if got, want := src[start:end], "\tC = 1 /* c\r\ncontinued */\r\n"; got != want {
		t.Errorf("specByteRange = %q, want %q", got, want)
	}
}

func TestDeclTrailingBlockComments(t *testing.T) {
	t.Parallel()
	want := "func F() {} /* first */ /* second\r\nline */\r\n"
	src := "package p\r\n" + want + "// G doc\r\nfunc G(){}\r\n"
	syntax, fset := parseSource(t, src)
	start, end := declByteRange(fset, syntax.Decls[0], nil, &mast.File{Src: []byte(src), Syntax: syntax})
	if got := src[start:end]; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
