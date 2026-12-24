package mast_test

import (
	"path/filepath"
	"testing"

	"github.com/loov/gorelo/mast"
)

func TestFindDef(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	tests := []struct {
		name   string
		source string
		want   mast.ObjectKind // expected Group.Kind
	}{
		// Types
		{name: "User", want: mast.ObjectTypeName},
		{name: "Counter", want: mast.ObjectTypeName},
		{name: "Role", want: mast.ObjectTypeName},
		{name: "Pair", want: mast.ObjectTypeName},
		{name: "Stringer", want: mast.ObjectTypeName},
		{name: "Node", want: mast.ObjectTypeName},

		// Functions
		{name: "NewUser", want: mast.ObjectFunc},
		{name: "MakePair", want: mast.ObjectFunc},
		{name: "Names", want: mast.ObjectFunc},

		// Variables
		{name: "DefaultUser", want: mast.ObjectVar},
		{name: "ErrNotFound", want: mast.ObjectVar},

		// Constants
		{name: "MaxUsers", want: mast.ObjectConst},
		{name: "RoleGuest", want: mast.ObjectConst},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			id := ix.FindDef(tt.name, tt.source)
			if id == nil {
				t.Fatalf("FindDef(%q, %q) = nil, want %v", tt.name, tt.source, tt.want)
			}
			grp := ix.Group(id)
			if grp == nil {
				t.Fatalf("FindDef(%q, %q) returned ident with no group", tt.name, tt.source)
			}
			if grp.Kind != tt.want {
				t.Errorf("FindDef(%q, %q) kind = %v, want %v", tt.name, tt.source, grp.Kind, tt.want)
			}
			if id.Name != tt.name {
				t.Errorf("FindDef(%q, %q) ident name = %q", tt.name, tt.source, id.Name)
			}
		})
	}
}

func TestFindDefReturnsNilForUnknownName(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	for _, name := range []string{"DoesNotExist", "doesnotexist"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if id := ix.FindDef(name, ""); id != nil {
				t.Errorf("FindDef(%q, %q) = %s, want nil", name, "", id.Name)
			}
		})
	}
}

// TestFindDefSkipsMethods verifies that FindDef returns the package-level
// function and not a method that shares the same name, even when the method
// is declared first. See testdata/example/samename.go.
func TestFindDefSkipsMethods(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	id := ix.FindDef("sameName", "")
	if id == nil {
		t.Fatal("FindDef(\"sameName\", \"\") = nil, want the top-level function")
	}

	grp := ix.Group(id)
	if grp == nil {
		t.Fatalf("FindDef(\"sameName\", \"\") returned ident with no group")
	}
	if grp.Kind != mast.ObjectFunc {
		t.Errorf("FindDef(\"sameName\", \"\") kind = %v, want Func (got the method, not the top-level function)", grp.Kind)
	}
}

func TestFindDefSourcePackage(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	// "Info" exists in example/linux but not in the root example package.
	id := ix.FindDef("Info", "example/linux")
	if id == nil {
		t.Fatal("FindDef(\"Info\", \"example/linux\") = nil")
	}
	if id.Name != "Info" {
		t.Errorf("ident name = %q, want \"Info\"", id.Name)
	}

	// Searching in the wrong package returns nil.
	id = ix.FindDef("Info", "example")
	if id != nil {
		t.Errorf("FindDef(\"Info\", \"example\") = %s, want nil", id.Name)
	}
}

func TestFindDefSourceFile(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	// "User" is defined in structs.go.
	id := ix.FindDef("User", "structs.go")
	if id == nil {
		t.Fatal("FindDef(\"User\", \"structs.go\") = nil")
	}

	// "User" is not defined in types.go.
	id = ix.FindDef("User", "types.go")
	if id != nil {
		t.Errorf("FindDef(\"User\", \"types.go\") = %s, want nil", id.Name)
	}
}

func TestFindDefSubpackageFunc(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	// "Name" exists in example/linux.
	id := ix.FindDef("Name", "example/linux")
	if id == nil {
		t.Fatal("FindDef(\"Name\", \"example/linux\") = nil")
	}

	grp := ix.Group(id)
	if grp == nil || grp.Kind != mast.ObjectFunc {
		t.Errorf("expected Func kind for Name in example/linux")
	}
}

func TestFindDefReturnsDefIdent(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	// The returned ident must be the definition, not a use.
	id := ix.FindDef("Server", "")
	if id == nil {
		t.Fatal("FindDef(\"Server\", \"\") = nil")
	}

	grp := ix.Group(id)
	if grp == nil {
		t.Fatal("Server has no group")
	}

	// Verify the returned ident is the Def in the group.
	var found bool
	for _, gid := range grp.Idents {
		if gid.Ident == id && gid.Kind == mast.IdentDef {
			found = true
			break
		}
	}
	if !found {
		t.Error("FindDef returned an ident that is not marked as Def in its group")
	}
}

func TestFindDefSourceFileWithDir(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	// A forward-slash directory-qualified source must match even on Windows,
	// where file.Path uses backslashes.
	id := ix.FindDef("Name", "linux/linux.go")
	if id == nil {
		t.Fatal("FindDef(\"Name\", \"linux/linux.go\") = nil")
	}
	if id.Name != "Name" {
		t.Errorf("ident name = %q, want \"Name\"", id.Name)
	}

	// Wrong directory should not match.
	id = ix.FindDef("Name", "windows/linux.go")
	if id != nil {
		t.Errorf("FindDef(\"Name\", \"windows/linux.go\") = %s, want nil", id.Name)
	}
}

func TestFindFieldDefSourceFileWithDir(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	// Directory-qualified source with forward slashes.
	id := ix.FindFieldDef("Info", "Distro", "linux/linux.go")
	if id == nil {
		t.Fatal("FindFieldDef(\"Info\", \"Distro\", \"linux/linux.go\") = nil")
	}

	// Wrong directory should not match.
	id = ix.FindFieldDef("Info", "Distro", "windows/linux.go")
	if id != nil {
		t.Error("FindFieldDef(\"Info\", \"Distro\", \"windows/linux.go\") should be nil")
	}
}

func TestFindFieldDef(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	tests := []struct {
		desc      string
		typeName  string
		fieldPath string
		wantIdent string // expected ident name (last segment of path)
		source    string
	}{
		{desc: "User.Name", typeName: "User", fieldPath: "Name", wantIdent: "Name"},
		{desc: "User.Email", typeName: "User", fieldPath: "Email", wantIdent: "Email"},
		{desc: "User.Age", typeName: "User", fieldPath: "Age", wantIdent: "Age"},
		{desc: "Server.Addr", typeName: "Server", fieldPath: "Addr", wantIdent: "Addr"},
		{desc: "Node.Value", typeName: "Node", fieldPath: "Value", wantIdent: "Value"},
		{desc: "Node.Children", typeName: "Node", fieldPath: "Children", wantIdent: "Children"},
		{desc: "Pair.First", typeName: "Pair", fieldPath: "First", wantIdent: "First"},
		{desc: "Pair.Second", typeName: "Pair", fieldPath: "Second", wantIdent: "Second"},
		{desc: "Admin.Permissions", typeName: "Admin", fieldPath: "Permissions", wantIdent: "Permissions"},

		// Anonymous struct in var declaration.
		{desc: "Config.Host", typeName: "Config", fieldPath: "Host", wantIdent: "Host"},
		{desc: "Config.Port", typeName: "Config", fieldPath: "Port", wantIdent: "Port"},

		// Nested field paths through anonymous struct fields.
		{desc: "Server.TLS.CertFile", typeName: "Server", fieldPath: "TLS.CertFile", wantIdent: "CertFile"},
		{desc: "Server.TLS.KeyFile", typeName: "Server", fieldPath: "TLS.KeyFile", wantIdent: "KeyFile"},
		{desc: "Database.TLS.CertFile", typeName: "Database", fieldPath: "TLS.CertFile", wantIdent: "CertFile"},
		{desc: "Database.TLS.CAFile", typeName: "Database", fieldPath: "TLS.CAFile", wantIdent: "CAFile"},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			t.Parallel()

			id := ix.FindFieldDef(tt.typeName, tt.fieldPath, tt.source)
			if id == nil {
				t.Fatalf("FindFieldDef(%q, %q, %q) = nil", tt.typeName, tt.fieldPath, tt.source)
			}
			if id.Name != tt.wantIdent {
				t.Errorf("ident name = %q, want %q", id.Name, tt.wantIdent)
			}
			grp := ix.Group(id)
			if grp == nil {
				t.Fatalf("returned ident has no group")
			}
			if grp.Kind != mast.ObjectField {
				t.Errorf("group kind = %v, want Field", grp.Kind)
			}
		})
	}
}

func TestFindFieldDefReturnsNilForMissingField(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	tests := []struct {
		desc      string
		typeName  string
		fieldPath string
	}{
		{desc: "User.Missing", typeName: "User", fieldPath: "Missing"},
		{desc: "Missing.Name", typeName: "Missing", fieldPath: "Name"},
		{desc: "Counter.X (not a struct)", typeName: "Counter", fieldPath: "X"},
		{desc: "Config.Missing", typeName: "Config", fieldPath: "Missing"},
		{desc: "Server.TLS.Missing", typeName: "Server", fieldPath: "TLS.Missing"},
		{desc: "Server.Missing.CertFile", typeName: "Server", fieldPath: "Missing.CertFile"},
		{desc: "Server.Addr.X (not nested struct)", typeName: "Server", fieldPath: "Addr.X"},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			t.Parallel()

			if id := ix.FindFieldDef(tt.typeName, tt.fieldPath, ""); id != nil {
				t.Errorf("FindFieldDef(%q, %q, %q) = %s, want nil", tt.typeName, tt.fieldPath, "", id.Name)
			}
		})
	}
}

func TestFindFieldDefSourceFilter(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	// User.Name is in structs.go.
	id := ix.FindFieldDef("User", "Name", "structs.go")
	if id == nil {
		t.Fatal("FindFieldDef(\"User\", \"Name\", \"structs.go\") = nil")
	}

	// User.Name is not in types.go.
	id = ix.FindFieldDef("User", "Name", "types.go")
	if id != nil {
		t.Error("FindFieldDef(\"User\", \"Name\", \"types.go\") should be nil")
	}

	// Info.Distro is in example/linux.
	id = ix.FindFieldDef("Info", "Distro", "example/linux")
	if id == nil {
		t.Fatal("FindFieldDef(\"Info\", \"Distro\", \"example/linux\") = nil")
	}

	// Info.Distro is not in example root.
	id = ix.FindFieldDef("Info", "Distro", "example")
	if id != nil {
		t.Error("FindFieldDef(\"Info\", \"Distro\", \"example\") should be nil")
	}
}

func TestFindFieldDefReturnsDefIdent(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	id := ix.FindFieldDef("User", "Email", "")
	if id == nil {
		t.Fatal("FindFieldDef(\"User\", \"Email\", \"\") = nil")
	}

	grp := ix.Group(id)
	if grp == nil {
		t.Fatal("Email has no group")
	}

	var found bool
	for _, gid := range grp.Idents {
		if gid.Ident == id && gid.Kind == mast.IdentDef {
			found = true
			break
		}
	}
	if !found {
		t.Error("FindFieldDef returned an ident that is not marked as Def in its group")
	}
}

func TestFindFieldDefInterface(t *testing.T) {
	t.Parallel()

	dir, err := filepath.Abs("testdata/iface")
	if err != nil {
		t.Fatal(err)
	}
	ix, err := mast.Load(&mast.Config{Dir: dir}, ".")
	if err != nil {
		t.Fatal(err)
	}
	id := ix.FindFieldDef("Reader", "Read", "")
	if id == nil {
		t.Fatal("FindFieldDef returned nil for interface method")
	}
	if id.Name != "Read" {
		t.Errorf("got %q, want %q", id.Name, "Read")
	}
}

func TestFindFieldDefInterfaceExisting(t *testing.T) {
	t.Parallel()

	ix := loadTestdata(t)

	// Stringer interface in types.go defines a String() method.
	id := ix.FindFieldDef("Stringer", "String", "")
	if id == nil {
		t.Fatal("FindFieldDef returned nil for interface method")
	}
	if id.Name != "String" {
		t.Errorf("got %q, want %q", id.Name, "String")
	}
}

// TestFindFieldDefEmbedded verifies that embedded fields are found by
// their implicit field name, in all spellings of the embedded type.
func TestFindFieldDefEmbedded(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go": "package a\n\ntype Ext struct{}\n",
		"s.go": `package m

import "m/a"

type Base struct{}
type Ptr struct{}
type Gen[T any] struct{}

type Server struct {
	Base
	*Ptr
	a.Ext
	Gen[int]
}
`,
	})
	for _, name := range []string{"Base", "Ptr", "Ext", "Gen"} {
		id := ix.FindFieldDef("Server", name, "")
		if id == nil {
			t.Errorf("FindFieldDef(Server, %s) = nil", name)
			continue
		}
		if id.Name != name {
			t.Errorf("FindFieldDef(Server, %s) = %s", name, id.Name)
		}
	}
}

// TestFindFieldDefs covers several results, values matched by index,
// pointer types and values, and parenthesized receivers.
func TestFindFieldDefs(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"a/a.go": `package a

type T struct{ X int }

func (p (*T)) M() {}

var A, B = struct{ X int }{}, struct{ X int }{}

var P *struct{ Y int }

var Q = &struct{ Z int }{}
`,
		"b/b.go": "package b\n\ntype T struct{ X int }\n",
	})
	if got := len(ix.FindFieldDefs("T", "X", "")); got != 2 {
		t.Errorf("FindFieldDefs(T, X) = %d results, want 2", got)
	}
	if got := len(ix.FindFieldDefs("A", "X", "")); got != 1 {
		t.Errorf("FindFieldDefs(A, X) = %d results, want 1", got)
	}
	for _, tt := range []struct{ typ, field string }{{"P", "Y"}, {"Q", "Z"}, {"T", "M"}} {
		if ix.FindFieldDef(tt.typ, tt.field, "") == nil {
			t.Errorf("FindFieldDef(%s, %s) = nil", tt.typ, tt.field)
		}
	}
}

func TestFindFieldDefAnonymousPointer(t *testing.T) {
	t.Parallel()
	ix := loadModule(t, map[string]string{
		"x.go": "package m\ntype T struct { TLS (*struct{ Cert (struct{ Key int }) }) }\nvar V (*struct{ Key int })\nvar W = (&(struct{ Key int }{}))\n",
	})
	for typ, path := range map[string]string{"T": "TLS.Cert.Key", "V": "Key", "W": "Key"} {
		if id := ix.FindFieldDef(typ, path, ""); id == nil || id.Name != "Key" {
			t.Errorf("%s.%s = %v, want Key", typ, path, id)
		}
	}
}
