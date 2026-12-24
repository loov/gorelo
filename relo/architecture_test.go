package relo

import (
	"go/build"
	"go/build/constraint"
	"slices"
	"testing"
)

func TestArchitectureLevels(t *testing.T) {
	t.Parallel()
	var exprs []constraint.Expr
	for _, tag := range []string{"amd64.v1", "amd64.v2", "amd64.v3", "amd64.v4", "arm.5", "arm.6", "arm.7"} {
		exprs = append(exprs, &constraint.TagExpr{Tag: tag})
	}
	configs, err := configsForTags(exprs)
	if err != nil {
		t.Fatal(err)
	}
	// Each architecture has cumulative levels. Other ports use none.
	if len(configs) != 8 {
		t.Fatalf("got %d selections, want 8", len(configs))
	}
	for _, c := range configs {
		if len(c.tags) != 0 {
			t.Errorf("unexpected -tags=%v", c.tags)
		}
		if c.selection == "\x01\x01\x00\x00\x00\x00\x00" {
			if c.goos == "" {
				if !slices.Contains(build.Default.ToolTags, "amd64.v2") || slices.Contains(build.Default.ToolTags, "amd64.v3") {
					t.Error("host selection does not match amd64.v2")
				}
			} else if c.goarch != "amd64" || !slices.Contains(c.env(), "GOAMD64=v2") {
				t.Errorf("amd64.v2 environment = %v", c.env())
			}
		}
	}
}
