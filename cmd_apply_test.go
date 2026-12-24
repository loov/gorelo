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

func TestFormatterArgs(t *testing.T) {
	t.Parallel()
	got, err := formatterArgs(`"C:\Go Tools\fmt" -w -local='my module'`)
	if err != nil || !slices.Equal(got, []string{`C:\Go Tools\fmt`, "-w", "-local=my module"}) {
		t.Fatalf("%q %v", got, err)
	}
	paths := []string{"a.go", "b.go", "c.go"}
	batches, err := formatterBatches([]string{"fmt"}, paths, 20)
	if err != nil || len(batches) != 2 || len(batches[0]) != 2 || !slices.Equal(slices.Concat(batches...), paths) {
		t.Fatalf("%v %v", batches, err)
	}
	if _, err := formatterBatches([]string{"fmt"}, paths, 12); err == nil {
		t.Fatal("oversized command accepted")
	}
}

func TestFormatterApostrophes(t *testing.T) {
	t.Parallel()
	got, err := formatterArgs(`./O'Brien/gofmt -local=O'Brien 'O"Neil Tools' "O'Brien Tools"`)
	want := []string{"./O'Brien/gofmt", "-local=O'Brien", `O"Neil Tools`, "O'Brien Tools"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %q, %v, want %q", got, err, want)
	}
	if _, err := formatterArgs(`gofmt -local='missing quote`); err == nil {
		t.Error("accepted unterminated quoted value")
	}
}
