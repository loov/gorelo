package rules

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestParseRegressions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  *File
	}{
		{
			name:  "leading BOM",
			input: "\xEF\xBB\xBF@stubs=true",
			want:  &File{Directives: []Directive{{Key: "stubs", Value: "true"}}},
		},
		{
			name:  "directive inline comments",
			input: "@fmt goimports          # run formatter\n@stubs=true # c\n@verbose\t# flag",
			want: &File{Directives: []Directive{
				{Key: "fmt", Value: "goimports"},
				{Key: "stubs", Value: "true"},
				{Key: "verbose", Value: ""},
			}},
		},
		{
			name:  "directive hash inside value",
			input: "@fmt gofmt -r a#b",
			want:  &File{Directives: []Directive{{Key: "fmt", Value: "gofmt -r a#b"}}},
		},
		{
			name:  "comment line inside multiline block",
			input: "server.go <-\n\tServer\n# note\n\tConfig",
			want: &File{Rules: []Rule{{
				Dest:  "server.go",
				Items: []Item{{Name: "Server"}, {Name: "Config"}},
			}}},
		},
		{
			name:  "tabs around forward arrow",
			input: "A=B\t->\tfoo.go",
			want: &File{Rules: []Rule{{
				Dest:  "foo.go",
				Items: []Item{{Name: "A", Rename: "B"}},
			}}},
		},
		{
			name:  "tabs around reverse arrow",
			input: "foo.go\t<-\tA",
			want: &File{Rules: []Rule{{
				Dest:  "foo.go",
				Items: []Item{{Name: "A"}},
			}}},
		},
		{
			name:  "package source with dotted field path",
			input: "./util.Server#Limits.min=Min -> x.go",
			want: &File{Rules: []Rule{{
				Dest:  "x.go",
				Items: []Item{{Source: "./util", Name: "Server", Field: "Limits.min", FieldRename: "Min", SourceExact: true}},
			}}},
		},
		{
			name:  "absolute package source with dotted field path",
			input: "example.com/mod/pkg.Server#Limits.min=Min",
			want: &File{Rules: []Rule{{
				Items: []Item{{Source: "example.com/mod/pkg", Name: "Server", Field: "Limits.min", FieldRename: "Min", SourceExact: true}},
			}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := Parse("test", []byte(tt.input))
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParseRegressionErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
	}{
		{"arrow without spaces", "A=B->x.go"},
		{"arrow attached to dest", "A -> ->x.go"},
		{"reverse arrow attached", "x.go<- A"},
		{"mixed arrows", "dst.go <- A -> B.go"},
		{"two forward arrows", "A -> B -> c.go"},
		{"arrow in continuation", "server.go <-\n\tA -> b.go"},
		{"multiple destinations", "A -> x.go y.go"},
		{"multiple reverse destinations", "x.go y.go <- A"},
		{"continuation after file move", "a.go -> b.go\n    X"},
		{"continuation after rename", "Foo=Bar\n    Baz"},
		{"continuation after forward rule", "A -> x.go\n\tB"},
		{"rename with extra equals", "Foo=Bar=Baz"},
		{"field with extra hash", "T#F#G=H"},
		{"package path without name", "./util -> x.go"},
		{"keyword name", "func -> x.go"},
		{"empty field path segment", "T#A..b=C"},
		{"invalid attach type", "fn=a.b#M"},
		{"invalid detach name", "T#M=!a.b"},
		{"invalid continuation item", "x.go <-\n\tFoo=Bar=Baz"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got, err := Parse("test", []byte(tt.input)); err == nil {
				t.Fatalf("expected error for %q, got %+v", tt.input, got)
			}
		})
	}
}

func TestParseFileMoveWithContinuation(t *testing.T) {
	t.Parallel()
	if got, err := Parse("test", []byte("a.go <- b.go\n\tX")); err == nil {
		t.Fatalf("expected error, got %+v", got)
	}
}

func TestParseSourceAndDirectiveEdges(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  *File
	}{
		{"C:/x/a.go:Name -> y.go", &File{Rules: []Rule{{
			Dest:  "y.go",
			Items: []Item{{Source: "C:/x/a.go", SourceExact: true, Name: "Name"}},
		}}}},
		{"y.go <- ./yaml.v3:Node", &File{Rules: []Rule{{
			Dest:  "y.go",
			Items: []Item{{Source: "./yaml.v3", SourceExact: true, Name: "Node"}},
		}}}},
		{"y.go <- ./.Node ../.Kind", &File{Rules: []Rule{{
			Dest:  "y.go",
			Items: []Item{{Source: "./", Name: "Node"}, {Source: "../", Name: "Kind"}},
		}}}},
		{"@fmt\tgoimports -w", &File{Directives: []Directive{{Key: "fmt", Value: "goimports -w"}}}},
		{"C:/x/a.go -> C:/x/b.go", &File{Rules: []Rule{{Dest: "C:/x/b.go", Items: []Item{{Source: "C:/x/a.go", IsFileMove: true}}}}}},
		{"@fmt= gofmt -s", &File{Directives: []Directive{{Key: "fmt", Value: "gofmt -s"}}}},
		{"@fmt =x", &File{Directives: []Directive{{Key: "fmt", Value: "x"}}}},
		{"@fmt = gofmt -s", &File{Directives: []Directive{{Key: "fmt", Value: "gofmt -s"}}}},
	}
	for _, tt := range tests {
		got, err := Parse("test", []byte(tt.input))
		if err != nil {
			t.Errorf("Parse(%q): %v", tt.input, err)
			continue
		}
		if diff := cmp.Diff(tt.want, got); diff != "" {
			t.Errorf("Parse(%q) mismatch (-want +got):\n%s", tt.input, diff)
		}
	}
}

func TestParseRejectsMalformedSources(t *testing.T) {
	t.Parallel()

	for _, input := range []string{
		"server.go <- :Name",             // empty file source
		"pkg/.T -> x.go",                 // empty last package element
		"pkg/.T#f=g",                     // empty last package element with '#'
		"T.A._=B -> x.go",                // blank field path segment
		"T._.b=B -> x.go",                // blank field path segment
		"1:x.go <- X",                    // not a drive letter
		"a.go:Serve.w=Server.Start",      // attach with a field
		"./x/a.go:Serve.w=Server.Start",  // attach with a field, file source
		"./yaml.v3#Node.Kind=Node.Start", // attach with a field, exact source
	} {
		if got, err := Parse("test", []byte(input)); err == nil {
			t.Errorf("Parse(%q): expected error, got %+v", input, got)
		}
	}
}

func TestParseNoArrowMessage(t *testing.T) {
	t.Parallel()

	for _, input := range []string{"T.f", "T#f"} {
		_, err := Parse("test", []byte(input))
		if err == nil || !strings.Contains(err.Error(), "does nothing without '->'") {
			t.Errorf("Parse(%q): want a \"does nothing\" error, got %v", input, err)
		}
	}
}

func TestStubsAssignment(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"@stubs=", "@stubs =   # value missing"} {
		if _, err := Parse("test", []byte(s)); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
	for _, s := range []string{"@stubs", "@stubs=false"} {
		if _, err := Parse("test", []byte(s)); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
}

func TestCommentAfterUnicodeSpace(t *testing.T) {
	t.Parallel()
	f, err := Parse("test", []byte("F=G\u00a0# comment"))
	if err != nil || len(f.Rules) != 1 || len(f.Rules[0].Items) != 1 {
		t.Fatalf("got %v, %v", f, err)
	}
}
