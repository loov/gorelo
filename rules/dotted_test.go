package rules

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestParseItemDotted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		tok  string
		want Item
	}{
		{"Server.opts", Item{Name: "Server", Field: "opts"}},
		{"Server.opts=Opts", Item{Name: "Server", Field: "opts", FieldRename: "Opts"}},
		{"Options.Limits.min=Min", Item{Name: "Options", Field: "Limits.min", FieldRename: "Min"}},
		{"Server.Start=!", Item{Name: "Server", Field: "Start", Detach: true}},
		{"Server.Start=!start", Item{Name: "Server", Field: "Start", Detach: true, FieldRename: "start"}},
		{"start=Server.Start", Item{Name: "start", MethodOf: "Server", Rename: "Start"}},
		{"server.go:Server.opts", Item{Source: "server.go", SourceExact: true, Name: "Server", Field: "opts"}},
		{"./util.Server", Item{Source: "./util", Name: "Server"}},
		{"./util.Server.opts=Opts", Item{Source: "./util", Name: "Server", Field: "opts", FieldRename: "Opts"}},
		{"./util.Server.Limits.min", Item{Source: "./util", Name: "Server", Field: "Limits.min"}},
		{"./util.*", Item{Source: "./util", Name: "*"}},
		{"./util.DB.Get*", Item{Source: "./util", Name: "DB", Field: "Get*"}},
		// Without "#", the first dot after the last "/" ends the package
		// path; relo.ResolveItem tries the later dots too.
		{"gopkg.in/yaml.v3.Node", Item{Source: "gopkg.in/yaml", Name: "v3", Field: "Node"}},
		// With "#", the name is a single identifier, so the last dot ends it.
		{"gopkg.in/yaml.v3.Node#Kind", Item{Source: "gopkg.in/yaml.v3", Name: "Node", Field: "Kind", SourceExact: true}},
		{"Server#opts", Item{Name: "Server", Field: "opts"}},
		{"server.go", Item{Source: "server.go", IsFileMove: true}},
		{"Helper=-", Item{Name: "Helper", Remove: true}},
		{"Server.Start=-", Item{Name: "Server", Field: "Start", Remove: true}},
		{"./util.Helper=-", Item{Source: "./util", Name: "Helper", Remove: true}},
		// A ":" after "=" is part of the rename, not a source.
		{"Foo=a:b", Item{Name: "Foo", Rename: "a:b"}},
		{"a.go:Foo=Bar", Item{Source: "a.go", SourceExact: true, Name: "Foo", Rename: "Bar"}},
	}
	for _, tt := range tests {
		got, err := ParseItem(tt.tok)
		if err != nil {
			t.Errorf("ParseItem(%q): %v", tt.tok, err)
			continue
		}
		if diff := cmp.Diff(tt.want, got); diff != "" {
			t.Errorf("ParseItem(%q) mismatch (-want +got):\n%s", tt.tok, diff)
		}
	}
}

func TestParseDottedRules(t *testing.T) {
	t.Parallel()

	for _, input := range []string{
		"Server.opts=a.b",
		"./pkg.v3.F=.M",
		"./pkg.v3.F=T.",
		"Server.opts.=X",
		"Server..opts",
	} {
		if _, err := Parse("t", []byte(input)); err == nil {
			t.Errorf("Parse(%q): expected error", input)
		}
	}
}
