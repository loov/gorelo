package relo

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestNoRawIdentityReadsInRewriters enforces that rewrite-phase files
// (detach.go and assemble.go) do not recompute "post-operation identity"
// directly. They must use rr.TargetDir and cc.cachedImportPath(rr.TargetDir) so that
// concurrent renames and moves from other relos in the same run are
// reflected consistently. Historical bugs bc45f06 and 7d8c120 both came
// from ad-hoc reads of source-side state in rewrite contexts.
func TestNoRawIdentityReadsInRewriters(t *testing.T) {
	t.Parallel()

	files := []string{"detach.go", "assemble.go"}

	type rule struct {
		name   string
		banned *regexp.Regexp
		hint   string // the preferred replacement
	}
	rules := []rule{
		{
			name:   "filepath.Dir(rr.TargetFile)",
			banned: regexp.MustCompile(`filepath\.Dir\(rr\.TargetFile\)`),
			hint:   "use rr.TargetDir, or cc.cachedImportPath(rr.TargetDir) for its import path",
		},
		{
			name:   "rr.Group.Pkg direct read",
			banned: regexp.MustCompile(`\brr\.Group\.Pkg\b`),
			hint:   "rr.Group.Pkg is always the PRE-move path; use cc.cachedImportPath(rr.TargetDir) or rr.TargetDir instead",
		},
	}

	for _, name := range files {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			for _, r := range rules {
				if !r.banned.MatchString(line) {
					continue
				}
				t.Errorf("%s:%d: banned pattern %q — %s\n\t%s",
					name, i+1, r.name, r.hint, strings.TrimSpace(line))
			}
		}
	}
}

// Fields travel with their owner, even when the field rule only renames.
// Comparing the source package or the rule's target would miss that move.
func TestMemberVisibilityUsesFinalOwner(t *testing.T) {
	t.Parallel()
	f, err := parser.ParseFile(token.NewFileSet(), "conflict.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "checkUnexportingRenames" {
			for n := range ast.Preorder(fd.Body) {
				if sel, ok := n.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Pkg" || sel.Sel.Name == "TargetDir") {
					t.Errorf("use enclosingPackage in visibility checks instead of %s", sel.Sel.Name)
				}
			}
			return
		}
	}
	t.Fatal("update visibility lint for renamed validator")
}
