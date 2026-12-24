package mast

import "testing"

func TestExtractBuildTag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		path string
		src  string
		want string
	}{
		{
			name: "legacy constraint before a line directive", path: "foo.go", src: "// +build linux\n\n//line src:1\npackage p\n", want: "linux"}, {
			name: "go:build directive",
			path: "foo.go",
			src:  "//go:build linux\n\npackage p\n",
			want: "linux",
		},
		{
			name: "implicit cgo with filename and header",
			path: "foo_linux.go",
			src:  "//go:build special\n\npackage p\nimport \"C\"\n",
			want: "linux && cgo && special",
		},
		{
			name: "no constraint",
			path: "foo.go",
			src:  "package p\n",
			want: "",
		},
		{
			name: "filename GOOS",
			path: "foo_linux.go",
			src:  "package p\n",
			want: "linux",
		},
		{
			name: "filename GOARCH",
			path: "foo_amd64.go",
			src:  "package p\n",
			want: "amd64",
		},
		{
			name: "filename GOOS test",
			path: "foo_linux_test.go",
			src:  "package p\n",
			want: "linux",
		},
		{
			name: "filename GOARCH test",
			path: "foo_amd64_test.go",
			src:  "package p\n",
			want: "amd64",
		},
		{
			name: "filename GOOS_GOARCH",
			path: "foo_linux_amd64.go",
			src:  "package p\n",
			want: "linux && amd64",
		},
		{
			name: "filename GOOS_GOARCH test",
			path: "foo_linux_amd64_test.go",
			src:  "package p\n",
			want: "linux && amd64",
		},
		{
			name: "directive and filename combine",
			path: "foo_linux.go",
			src:  "//go:build amd64\n\npackage p\n",
			want: "linux && amd64",
		},
		{
			name: "directive or-expression and filename combine",
			path: "foo_windows_test.go",
			src:  "//go:build amd64 || arm64\n\npackage p\n",
			want: "windows && (amd64 || arm64)",
		},
		{
			name: "plus build and filename combine",
			path: "foo_linux.go",
			src:  "// +build cgo\n\npackage p\n",
			want: "linux && cgo",
		},
		{
			name: "filename reserved GOARCH",
			path: "foo_sparc64.go",
			src:  "package p\n",
			want: "sparc64",
		},
		{
			name: "filename GOOS reserved GOARCH",
			path: "foo_linux_mips64p32le.go",
			src:  "package p\n",
			want: "linux && mips64p32le",
		},
		{
			name: "prefix before first underscore is ignored",
			path: "linux.go",
			src:  "package p\n",
			want: "",
		},
		{
			name: "block comment before directive",
			path: "foo.go",
			src:  "/*\nCopyright\n*/\n\n//go:build !integration\n\npackage p\n",
			want: "!integration",
		},
		{
			name: "directive after package clause",
			path: "foo.go",
			src:  "package p\n\n//go:build linux\n",
			want: "",
		},
		{
			name: "plus build without blank line",
			path: "foo.go",
			src:  "// +build linux\npackage p\n",
			want: "",
		},
		{
			name: "plus build before block comment",
			path: "foo.go",
			src:  "// +build linux\n/* c */\n\npackage p\n",
			want: "",
		},
		{
			name: "plus build in later comment group",
			path: "foo.go",
			src:  "// Copyright\n\n// +build linux\n\n// Package p.\npackage p\n",
			want: "linux",
		},
		{
			name: "go:build wins over plus build",
			path: "foo.go",
			src:  "//go:build windows\n// +build linux\n\npackage p\n",
			want: "windows",
		},
		{
			name: "malformed go:build",
			path: "foo.go",
			src:  "//go:build linux &&\n\npackage p\n",
			want: "",
		},
		{
			name: "plain test file",
			path: "foo_test.go",
			src:  "package p\n",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := BuildTag(tt.path, []byte(tt.src))
			if got != tt.want {
				t.Errorf("BuildTag(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestArchitectureSelection(t *testing.T) {
	t.Parallel()
	sets := partitionFiles([]parsedFile{{buildTag: "amd64.v2"}, {buildTag: "amd64.v3"}, {buildTag: "arm.7"}})
	for _, set := range sets {
		for _, c := range set.cfgs {
			if c.Has("amd64.v2") && c.GOARCH != "amd64" || c.Has("amd64.v3") && !c.Has("amd64.v2") || c.Has("arm.7") && c.GOARCH != "arm" {
				t.Fatalf("incompatible architecture tags for %s: %v", c.GOARCH, c.Tags)
			}
		}
	}
}

func TestIndependentImportTags(t *testing.T) {
	t.Parallel()
	var cfgs []*buildConfig
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
		var passes []*typePass
		for _, v := range []bool{false, true} {
			passes = append(passes, &typePass{cfgs: []*buildConfig{{GOOS: "linux", GOARCH: "amd64", Tags: map[string]bool{name: v}}}})
		}
		cfgs = importConfigs(cfgs, passes)
	}
	if len(cfgs) >= 1<<12 {
		t.Fatal("checked all combinations of independent dependencies")
	}
	for tag := range cfgs[0].Tags {
		var yes, no bool
		for _, c := range cfgs {
			yes = yes || c.Tags[tag]
			no = no || !c.Tags[tag]
		}
		if !yes || !no {
			t.Errorf("missing variant for tag %s", tag)
		}
	}
}
