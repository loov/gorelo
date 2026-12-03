package rules

import (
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
	}{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got, err := Parse("test", []byte(tt.input)); err == nil {
				t.Fatalf("expected error for %q, got %+v", tt.input, got)
			}
		})
	}
}
