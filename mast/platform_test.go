package mast_test

import (
	"runtime"
	"strings"
	"testing"

	"github.com/loov/gorelo/mast"
)

func TestPlatformSpecificType(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	fileIdents := findIdents(ix, "File")
	if len(fileIdents) == 0 {
		t.Fatal("no File idents found")
	}

	typeGroup := findTypeGroup(ix, "File", "platform_linux.go")
	if typeGroup == nil {
		typeGroup = findTypeGroup(ix, "File", "platform_windows.go")
	}
	if typeGroup == nil {
		t.Fatal("no TypeName group for File")
	}

	hasLinux := false
	hasWindows := false
	for _, id := range typeGroup.Idents {
		if strings.Contains(id.File.Path, "platform_linux.go") {
			hasLinux = true
		}
		if strings.Contains(id.File.Path, "platform_windows.go") {
			hasWindows = true
		}
	}
	if !hasLinux {
		t.Error("File type def from platform_linux.go not in group")
	}
	if !hasWindows {
		t.Error("File type def from platform_windows.go not in group")
	}
}

func TestPlatformSpecificTypeMethod(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	grp := findMethodGroup(ix, "PrintName", "platform_common.go")
	if grp == nil {
		t.Fatal("PrintName has no group")
	}
	if grp.Kind != mast.ObjectMethod {
		t.Errorf("expected Method kind for PrintName, got %v", grp.Kind)
	}
}

func TestPlatformSpecificCommonField(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	var fieldGroup *mast.Group
	for _, pathFrag := range []string{"platform_linux.go", "platform_windows.go"} {
		fieldGroup = findFieldGroup(ix, "Name", pathFrag)
		if fieldGroup != nil {
			break
		}
	}
	if fieldGroup == nil {
		t.Fatal("no Field group for File.Name")
	}

	// f.Name in platform_common.go should be in this group.
	found := false
	for _, id := range findIdentsInFile(ix, "Name", "platform_common.go") {
		if ix.Group(id) == fieldGroup {
			found = true
			break
		}
	}
	if !found {
		t.Error("f.Name in platform_common.go not linked to File.Name field group")
	}
}

func TestPlatformSpecificUniqueFields(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	fdGrp := findFieldGroup(ix, "FD", "platform_linux.go")
	if fdGrp == nil {
		t.Fatal("FD has no group")
	}

	handleGrp := findFieldGroup(ix, "Handle", "platform_windows.go")
	if handleGrp == nil {
		t.Fatal("Handle has no group")
	}

	if fdGrp == handleGrp {
		t.Error("FD and Handle should be in different groups")
	}
}

func TestCrossFilePlatformName(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	idents := findIdents(ix, "PlatformName")
	if len(idents) == 0 {
		t.Fatal("no PlatformName idents found")
	}

	grp := ix.Group(idents[0])
	if grp == nil {
		t.Fatal("PlatformName has no group")
	}
	for _, id := range idents {
		if ix.Group(id) != grp {
			t.Error("PlatformName idents not all in same group")
			break
		}
	}
	if len(grp.Idents) < 3 {
		t.Errorf("expected at least 3 PlatformName idents, got %d", len(grp.Idents))
	}
}

func TestCrossPackage(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	var subpkgName, platformFile string
	if runtime.GOOS == "linux" {
		subpkgName = "linux"
		platformFile = "platform_linux.go"
	} else {
		subpkgName = "linux"
		platformFile = "platform_linux.go"
	}

	subIdents := findIdentsInFile(ix, "Name", subpkgName+"/"+subpkgName+".go")
	if len(subIdents) == 0 {
		t.Skipf("no %s subpackage Name idents found", subpkgName)
	}

	subGrp := ix.Group(subIdents[0])
	if subGrp == nil {
		t.Fatalf("%s.Name has no group", subpkgName)
	}

	platIdents := findIdentsInFile(ix, "Name", platformFile)
	if len(platIdents) == 0 {
		t.Skipf("no Name idents found in %s", platformFile)
	}

	linked := false
	for _, id := range platIdents {
		if ix.Group(id) == subGrp {
			linked = true
			break
		}
	}
	if !linked {
		t.Errorf("cross-package link: %s.Name() call not linked to %s.Name definition", subpkgName, subpkgName)
	}
}

func TestCompoundBuildTags(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	hasAmd64 := false
	hasArm64 := false
	for _, pkg := range ix.Pkgs {
		for _, f := range pkg.Files {
			if strings.Contains(f.Path, "platform_linux_amd64.go") {
				hasAmd64 = true
				if f.BuildTag != "linux && amd64" {
					t.Errorf("expected build tag 'linux && amd64', got %q", f.BuildTag)
				}
			}
			if strings.Contains(f.Path, "platform_linux_arm64.go") {
				hasArm64 = true
				if f.BuildTag != "linux && arm64" {
					t.Errorf("expected build tag 'linux && arm64', got %q", f.BuildTag)
				}
			}
		}
	}
	if !hasAmd64 {
		t.Error("platform_linux_amd64.go not loaded")
	}
	if !hasArm64 {
		t.Error("platform_linux_arm64.go not loaded")
	}

	archIdents := findIdents(ix, "Arch")
	if len(archIdents) == 0 {
		t.Fatal("no Arch idents found")
	}
	grp := ix.Group(archIdents[0])
	if grp == nil {
		t.Fatal("Arch has no group")
	}
	for _, id := range archIdents {
		if ix.Group(id) != grp {
			t.Error("Arch idents not all in same group across compound tags")
		}
	}

	abGrp := findFuncGroup(ix, "ArchBits", "platform_linux_amd64.go")
	if abGrp == nil {
		abGrp = findFuncGroup(ix, "ArchBits", "platform_linux_arm64.go")
	}
	if abGrp == nil {
		t.Fatal("ArchBits has no group")
	}
}

func TestOrBuildTag(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	var found bool
	for _, pkg := range ix.Pkgs {
		for _, f := range pkg.Files {
			if strings.Contains(f.Path, "platform_unix.go") {
				found = true
				if f.BuildTag != "linux || darwin" {
					t.Errorf("expected build tag 'linux || darwin', got %q", f.BuildTag)
				}
			}
		}
	}
	if !found {
		t.Error("platform_unix.go not loaded")
	}

	checkLinkedAcrossPartitions(t, "IsUnix", map[string]string{
		"unix.go":      "//go:build linux || darwin\n\npackage m\n\nfunc IsUnix() bool { return true }\n",
		"use_linux.go": "package m\n\nvar _ = IsUnix()\n",
		"use.go":       "package m\n\nvar _ = IsUnix\n",
	})
}

func TestNegatedBuildTag(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	var found bool
	for _, pkg := range ix.Pkgs {
		for _, f := range pkg.Files {
			if strings.Contains(f.Path, "platform_notwindows.go") {
				found = true
				if f.BuildTag != "!windows" {
					t.Errorf("expected build tag '!windows', got %q", f.BuildTag)
				}
			}
		}
	}
	if !found {
		t.Error("platform_notwindows.go not loaded")
	}

	checkLinkedAcrossPartitions(t, "IsWindows", map[string]string{
		"notwindows.go":   "//go:build !windows\n\npackage m\n\nfunc IsWindows() bool { return false }\n",
		"use_darwin.go":   "package m\n\nvar _ = IsWindows()\n",
		"use_windows.go":  "package m\n\nfunc IsWindows() bool { return true }\n\nvar _ = IsWindows()\n",
		"use_notlinux.go": "//go:build !linux\n\npackage m\n\nvar _ = IsWindows\n",
	})
}

func TestCustomBuildTag(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	var found bool
	for _, pkg := range ix.Pkgs {
		for _, f := range pkg.Files {
			if strings.Contains(f.Path, "custom_tag.go") {
				found = true
				if f.BuildTag != "custom" {
					t.Errorf("expected build tag 'custom', got %q", f.BuildTag)
				}
			}
		}
	}
	if !found {
		t.Error("custom_tag.go not loaded")
	}

	checkLinkedAcrossPartitions(t, "CustomFeature", map[string]string{
		"custom.go":       "//go:build custom\n\npackage m\n\nvar CustomFeature = true\n",
		"use_linux.go":    "//go:build custom\n\npackage m\n\nvar _ = CustomFeature\n",
		"use_nocustom.go": "//go:build !custom\n\npackage m\n\nvar CustomFeature = false\n",
		"use.go":          "package m\n\nvar _ = CustomFeature\n",
	})
}

func TestBuildIgnoreFile(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	var found bool
	for _, pkg := range ix.Pkgs {
		for _, f := range pkg.Files {
			if strings.Contains(f.Path, "ignored.go") {
				found = true
				if f.BuildTag != "ignore" {
					t.Errorf("expected build tag 'ignore', got %q", f.BuildTag)
				}
			}
		}
	}
	if !found {
		t.Error("ignored.go not loaded")
	}

	checkLinkedAcrossPartitions(t, "IgnoredVar", map[string]string{
		"ignored.go":        "//go:build ignore\n\npackage m\n\nvar IgnoredVar = 1\n",
		"use_ignore.go":     "//go:build ignore && linux\n\npackage m\n\nvar _ = IgnoredVar\n",
		"use_ignore_win.go": "//go:build ignore && windows\n\npackage m\n\nvar _ = IgnoredVar\n",
	})
}

// checkLinkedAcrossPartitions loads files as a module, together with a
// function F declared in both a linux and a windows file so the package
// is checked in several passes, and checks that every ident named name
// is in one group, which holds every definition of name.
func checkLinkedAcrossPartitions(t *testing.T, name string, files map[string]string) {
	t.Helper()
	files["f_linux.go"] = "package m\n\nfunc F() {}\n"
	files["f_windows.go"] = "package m\n\nfunc F() {}\n"
	ix := loadModule(t, files)

	var grp *mast.Group
	n := 0
	for file := range files {
		if !strings.Contains(files[file], name) {
			continue
		}
		for i, id := range identsIn(t, ix, "/"+file, name) {
			g := ix.Group(id)
			if g == nil {
				t.Errorf("%s: %s ident %d is untracked", file, name, i)
				continue
			}
			n++
			if grp == nil {
				grp = g
			} else if g != grp {
				t.Errorf("%s: %s ident %d is in another group", file, name, i)
			}
		}
	}
	if grp != nil && len(grp.Idents) != n {
		t.Errorf("%s group has %d idents, want %d", name, len(grp.Idents), n)
	}
}
