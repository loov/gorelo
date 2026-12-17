package main

import (
	"os"
	"slices"
	"testing"
)

func TestIsRuleSyntax(t *testing.T) {
	tests := []struct {
		arg  string
		want bool
	}{
		{"Server -> server.go", true},
		{"server.go <- Server", true},
		{"Old=New", true},
		{"./yaml.v3.Type#Field=F", true},
		{"@stubs", true},
		{"@fmt goimports -w", true},
		{"refactor.rules", false},
		{"dir/refactor.rules", false},
		{"Server", false},
	}
	for _, tt := range tests {
		if got := isRuleSyntax(tt.arg); got != tt.want {
			t.Errorf("isRuleSyntax(%q) = %v, want %v", tt.arg, got, tt.want)
		}
	}
}

func TestClassifyArgs(t *testing.T) {
	t.Chdir(t.TempDir())
	// An existing file wins even when its name looks like a rule.
	for _, name := range []string{"v=2.rules", "plain.rules"} {
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir("a=b", 0o755); err != nil {
		t.Fatal(err)
	}

	files, rules := classifyArgs([]string{"v=2.rules", "plain.rules", "missing.rules", "X=Y", "@stubs", "a=b"})
	if want := []string{"v=2.rules", "plain.rules", "missing.rules"}; !slices.Equal(files, want) {
		t.Errorf("files = %q, want %q", files, want)
	}
	// A directory is not a rules file, so "a=b" stays a rule.
	if want := []string{"X=Y", "@stubs", "a=b"}; !slices.Equal(rules, want) {
		t.Errorf("rules = %q, want %q", rules, want)
	}
}
