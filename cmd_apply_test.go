package main

import (
	"os"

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

func TestIsInlineRule(t *testing.T) {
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

	for _, name := range []string{"v=2.rules", "plain.rules", "missing.rules"} {
		if isInlineRule(name) {
			t.Errorf("%q should be a file", name)
		}
	}
	// A directory is not a rules file, so "a=b" stays a rule.
	for _, arg := range []string{"X=Y", "@stubs", "a=b"} {
		if !isInlineRule(arg) {
			t.Errorf("%q should be an inline rule", arg)
		}
	}
}
