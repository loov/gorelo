package rules

import (
	"cmp"
	"fmt"
	"strconv"
)

// File represents a parsed rules file.
type File struct {
	Directives []Directive
	Rules      []Rule
}

// Directive is a key-value pair declared with the "@" prefix.
type Directive struct {
	Key   string
	Value string
}

// Rule maps one or more items to a destination file path.
type Rule struct {
	Dest  string // destination file path
	Items []Item
}

// Item describes a single declaration to move or rename.
type Item struct {
	Source      string // optional source file or package path; holds the source path when IsFileMove
	Name        string // declaration name; empty when IsFileMove
	Rename      string // optional new name for the declaration
	Field       string // optional field path (e.g. "Listen", "Limits.min")
	FieldRename string // optional new field name
	Detach      bool   // convert method to standalone function (Type.Name=!newName)
	Remove      bool   // delete the declaration (Name=- or Type.Method=-)
	MethodOf    string // convert function to method on this type (name=Type.Method)
	IsFileMove  bool   // the item is a whole-file move; Source holds the source path
	SourceExact bool   // a ":" or "#" fixed where the package path in Source ends
}

// Stubs returns the last @stubs setting, or false if none was given.
// A bare @stubs enables stubs. All explicit values must be valid.
func (f *File) Stubs() (bool, error) {
	var enabled bool
	for _, d := range f.Directives {
		if d.Key != "stubs" {
			continue
		}
		v, err := strconv.ParseBool(cmp.Or(d.Value, "true"))
		if err != nil {
			return false, fmt.Errorf("@stubs: invalid value %q, want true or false", d.Value)
		}
		enabled = v
	}
	return enabled, nil
}
