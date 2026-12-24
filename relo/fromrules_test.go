package relo_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/relo"
	"github.com/loov/gorelo/rules"
)

// loadFromRulesIndex writes files into a temporary module and loads it.
func loadFromRulesIndex(t *testing.T, files map[string]string) (*mast.Index, string) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := mast.Load(&mast.Config{Dir: tmp}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	return ix, tmp
}

func TestFromRules_AbsoluteDest(t *testing.T) {
	t.Parallel()

	ix, tmp := loadFromRulesIndex(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.21\n",
		"a.go":   "package m\n\nfunc F() {}\n",
	})

	dest := filepath.Join(tmp, "b.go")
	rf, err := rules.Parse("test", []byte("F -> "+filepath.ToSlash(dest)+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	relos, _, err := relo.FromRules(ix, rf.Rules, tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(relos) != 1 || relos[0].MoveTo != dest {
		t.Fatalf("relos = %+v, want one with MoveTo %q", relos, dest)
	}
}

// An attach names a function, so a field or local after it is a typo
// rather than something to drop.
func TestFromRules_AttachRejectsField(t *testing.T) {
	t.Parallel()

	ix, tmp := loadFromRulesIndex(t, map[string]string{
		"go.mod":       "module example.com/m\n\ngo 1.21\n",
		"util/util.go": "package util\n\ntype Server struct{}\n\nfunc Serve(s *Server) {\n\tw := 1\n\t_ = w\n}\n",
	})
	rf, err := rules.Parse("test", []byte("./util.Serve.w=Server.Start\n"))
	if err != nil {
		t.Fatal(err)
	}
	relos, _, err := relo.FromRules(ix, rf.Rules, tmp)
	if err == nil || !strings.Contains(err.Error(), "Serve.w") {
		t.Fatalf("FromRules = %+v, %v; want an error naming Serve.w", relos, err)
	}
}

// The suggested forms keep the rule's operation and tell an external
// test package apart from the package under test.
func TestFromRules_AmbiguousSuggestions(t *testing.T) {
	t.Parallel()

	ix, tmp := loadFromRulesIndex(t, map[string]string{
		"go.mod":          "module example.com/m\n\ngo 1.21\n",
		"amb/amb.go":      "package amb\n\ntype v3 struct{ Node struct{ Kind int } }\n",
		"amb.v3/node.go":  "package amb\n\ntype Node struct{ Kind int }\n",
		"sub/sub.go":      "package sub\n\nfunc H() {}\n",
		"sub/sub_test.go": "package sub_test\n\nfunc H() {}\n",
	})
	tests := []struct {
		rule string
		want []string
	}{
		{"./amb.v3.Node.Kind=Tag", []string{`"./amb.v3#Node.Kind=Tag"`, `"./amb.v3.Node#Kind=Tag"`}},
		{"H=G", []string{"./sub.H ", "example.com/m/sub_test.H "}},
	}
	for _, tt := range tests {
		rf, err := rules.Parse("test", []byte(tt.rule+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = relo.FromRules(ix, rf.Rules, tmp)
		if err == nil {
			t.Errorf("%s: no error", tt.rule)
			continue
		}
		for _, want := range tt.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error does not contain %q:\n%v", tt.rule, want, err)
			}
		}
	}
}

func TestFromRulesExactDirectory(t *testing.T) {
	t.Parallel()
	ix, dir := loadFromRulesIndex(t, map[string]string{
		"go.mod":     "module example.com/m\n\ngo 1.27\n",
		"pkg/a.go":   "package p\ntype T int\n",
		"pkg.T/a.go": "package q\nfunc M() {}\n",
	})
	f, err := rules.Parse("test", []byte("./pkg:T.M=-"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := relo.FromRules(ix, f.Rules, dir); err == nil {
		t.Fatal("missing method resolved to function in pkg.T")
	}
}

func TestFromRulesDottedAttach(t *testing.T) {
	t.Parallel()
	ix, dir := loadFromRulesIndex(t, map[string]string{
		"go.mod":          "module example.com/m\n\ngo 1.21\n",
		"pkg.v2.api/t.go": "package p\ntype T int\nfunc fn(t T){}\n",
	})
	for _, rhs := range []string{"T#M", "T.M"} {
		f, err := rules.Parse("test", []byte("./pkg.v2.api.fn="+rhs))
		if err != nil {
			t.Error(err)
			continue
		}
		rs, _, err := relo.FromRules(ix, f.Rules, dir)
		if err != nil || len(rs) != 1 || rs[0].Ident.Name != "fn" || rs[0].MethodOf != "T" || rs[0].Rename != "M" {
			t.Errorf("%s: %+v, %v", rhs, rs, err)
		}
	}
}

func TestFromRules_EmbeddedField(t *testing.T) {
	t.Parallel()
	ix, dir := loadFromRulesIndex(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.21\n",
		"a.go":   "package m\ntype Inner struct{}\ntype Outer struct{Inner}\n",
	})
	for _, rule := range []string{"Outer.Inner -> x.go", "Outer.Inner=New"} {
		f, err := rules.Parse("test", []byte(rule))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = relo.FromRules(ix, f.Rules, dir); err == nil || !strings.Contains(err.Error(), "embedded field") {
			t.Errorf("%s: %v", rule, err)
		}
	}
}

func TestFromRules_RelativeBase(t *testing.T) {
	ix, dir := loadFromRulesIndex(t, map[string]string{
		"go.mod":   "module example.com/m\n\ngo 1.21\n",
		"p/a.go":   "package p\nfunc F(){}\n",
		"q/p/a.go": "package p\nfunc F(){}\n",
	})
	t.Chdir(dir)
	f, err := rules.Parse("test", []byte("./p.F -> p/a.go"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := relo.FromRules(ix, f.Rules, "."); err == nil || !strings.Contains(err.Error(), "already in") {
		t.Errorf("same file: %v", err)
	}
	for _, rule := range []string{"./p.F -> b.go", "./p/a.go:F -> b.go"} {
		f, err := rules.Parse("test", []byte(rule))
		if err != nil {
			t.Fatal(err)
		}
		rs, _, err := relo.FromRules(ix, f.Rules, ".")
		if err != nil {
			t.Errorf("%s: %v", rule, err)
			continue
		}
		if len(rs) != 1 || rs[0].MoveTo != "b.go" || ix.Fset.Position(rs[0].Ident.Pos()).Filename != filepath.Join(dir, "p", "a.go") {
			t.Errorf("%s: %v", rule, rs)
		}
	}
}

func TestFromRulesRootAndInitSuggestions(t *testing.T) {
	t.Parallel()
	ix, dir := loadFromRulesIndex(t, map[string]string{
		"go.mod":   "module m\n\ngo 1.21\n",
		"a.go":     "package p\nfunc F(){}\nfunc init(){}\n",
		"b.go":     "package p\nfunc init(){}\n",
		"sub/c.go": "package sub\nfunc F(){}\n",
	})
	for rule, want := range map[string][]string{"F=G": {"m:F", "./sub.F"}, "init=Setup": {"./a.go:init", "./b.go:init"}} {
		rf, err := rules.Parse("test", []byte(rule))
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = relo.FromRules(ix, rf.Rules, dir)
		for _, suggestion := range want {
			if err == nil || !strings.Contains(err.Error(), suggestion+" ") {
				t.Errorf("%s missing from %v", suggestion, err)
			}
			f, err := rules.Parse("test", []byte(suggestion+"=New"))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := relo.FromRules(ix, f.Rules, dir); err != nil {
				t.Error(err)
			}
		}
	}
}

func TestFromRulesAmbiguousLocalOrPackage(t *testing.T) {
	t.Parallel()
	ix, dir := loadFromRulesIndex(t, map[string]string{
		"go.mod":   "module m\n\ngo 1.21\n",
		"p/a.go":   "package p\nfunc F(){ { x:=1;_=x };{ x:=2;_=x } }\n",
		"p.F/b.go": "package q\nvar x int\n",
	})
	f, err := rules.Parse("test", []byte("./p.F.x=Y"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := relo.FromRules(ix, f.Rules, dir); err == nil || !strings.Contains(err.Error(), "ambiguous package") {
		t.Fatalf("got %v", err)
	}
}

func TestFromRulesSameFileInit(t *testing.T) {
	t.Parallel()
	ix, dir := loadFromRulesIndex(t, map[string]string{"go.mod": "module m\n\ngo 1.21\n", "a.go": "package p\nfunc init(){}\nfunc init(){}\n"})
	f, err := rules.Parse("test", []byte("init=Setup"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := relo.FromRules(ix, f.Rules, dir); err == nil || !strings.Contains(err.Error(), "cannot be distinguished") {
		t.Fatalf("got %v", err)
	}
}

func TestFromRulesDottedNonIdentifier(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"pkg.2", "pkg.v2-beta", "pkg.v2.api-beta"} {
		ix, dir := loadFromRulesIndex(t, map[string]string{"go.mod": "module m\n\ngo 1.21\n", path + "/a.go": "package p\nfunc F(){}\n"})
		f, err := rules.Parse("test", []byte("./"+path+".F=G"))
		if err != nil {
			t.Error(err)
			continue
		}
		r, _, err := relo.FromRules(ix, f.Rules, dir)
		if err != nil || len(r) != 1 || r[0].Rename != "G" {
			t.Errorf("%s: %v %v", path, r, err)
		}
	}
}
