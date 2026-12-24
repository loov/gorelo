package rules

import (
	"fmt"
	"go/token"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Parse parses rules from data. The filename is used in error messages.
func Parse(filename string, data []byte) (*File, error) {
	text := strings.TrimPrefix(string(data), "\uFEFF")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	file := &File{}
	var current *Rule
	var ruleLines []int // line number of each rule in file.Rules

	for i, line := range lines {
		lineno := i + 1

		// Check indentation and blankness before stripping comments, so
		// that comment-only lines do not break multiline blocks.
		indented := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
		blank := strings.TrimSpace(line) == ""

		line = stripComment(line)
		trimmed := strings.TrimSpace(line)

		if d, ok := parseDirective(trimmed); ok {
			switch d.Key {
			case "stubs":
				if d.Value == "" && trimmed != "@stubs" {
					return nil, fmt.Errorf("%s:%d: @stubs needs a boolean after =", filename, lineno)
				}
			case "attach":
				return nil, fmt.Errorf("%s:%d: @attach is no longer supported; use \"fn=Type.Method\" instead", filename, lineno)
			case "detach":
				return nil, fmt.Errorf("%s:%d: @detach is no longer supported; use \"Type.Method=!name\" instead", filename, lineno)
			}
			file.Directives = append(file.Directives, d)
			current = nil
			continue
		}
		if strings.HasPrefix(trimmed, "@") {
			return nil, fmt.Errorf("%s:%d: invalid directive", filename, lineno)
		}

		if trimmed == "" {
			if blank {
				current = nil
			}
			continue
		}
		if indented {
			if current == nil {
				return nil, fmt.Errorf("%s:%d: unexpected indented line; continuation lines must follow a \"dest <-\" rule", filename, lineno)
			}
			items, err := parseItems(strings.Fields(trimmed))
			if err != nil {
				return nil, fmt.Errorf("%s:%d: %w", filename, lineno, err)
			}
			for _, it := range items {
				if it.IsFileMove {
					return nil, fmt.Errorf("%s:%d: file-move items cannot appear in multiline blocks", filename, lineno)
				}
			}
			current.Items = append(current.Items, items...)
			continue
		}

		dest, items, err := parseLine(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", filename, lineno, err)
		}
		if err := validateDest(dest); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", filename, lineno, err)
		}
		file.Rules = append(file.Rules, Rule{Dest: dest, Items: items})
		ruleLines = append(ruleLines, lineno)
		current = nil
		// Only reverse rules accept indented continuation lines.
		if slices.Contains(strings.Fields(trimmed), "<-") {
			current = &file.Rules[len(file.Rules)-1]
		}
	}

	for i, r := range file.Rules {
		if len(r.Items) == 0 {
			return nil, fmt.Errorf("%s:%d: no items to move to %q; indent them below the rule", filename, ruleLines[i], r.Dest)
		}
		if err := validateFileMove(r.Items); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", filename, ruleLines[i], err)
		}
	}
	return file, nil
}

// parseLine parses a single non-indented rule line.
//
// Lines with an arrow ("->" or "<-") are move rules. Lines without an
// arrow are parsed as rename-only items with an empty destination.
// Arrows must be separated from the surrounding tokens by whitespace.
func parseLine(line string) (dest string, items []Item, err error) {
	fields := strings.Fields(line)
	arrow := -1
	for i, f := range fields {
		switch {
		case f == "->" || f == "<-":
			if arrow >= 0 {
				return "", nil, fmt.Errorf("multiple arrows in rule")
			}
			arrow = i
		case hasArrow(f):
			return "", nil, fmt.Errorf("arrow in %q must be surrounded by whitespace", f)
		}
	}
	if arrow < 0 {
		// No arrow: rename-only items (e.g. "Foo=Bar" or "T#Field=NewField").
		if !strings.ContainsAny(line, "=#.") {
			return "", nil, fmt.Errorf("expected '->' or '<-'")
		}
		items, err = parseItems(fields)
		if err != nil {
			return "", nil, err
		}
		for i, it := range items {
			if it.Rename == "" && it.FieldRename == "" && !it.Remove && !it.Detach && it.MethodOf == "" {
				return "", nil, fmt.Errorf("%q does nothing without '->'; rename it with '=' or move it with '-> dest.go'", fields[i])
			}
		}
		return "", items, nil
	}

	left, right := fields[:arrow], fields[arrow+1:]
	if fields[arrow] == "->" {
		if len(left) == 0 {
			return "", nil, fmt.Errorf("missing items before '->'")
		}
		switch {
		case len(right) == 0:
			return "", nil, fmt.Errorf("missing destination after '->'")
		case len(right) > 1:
			return "", nil, fmt.Errorf("expected a single destination after '->', got %q", strings.Join(right, " "))
		}
		items, err = parseItems(left)
		return right[0], items, err
	}

	switch {
	case len(left) == 0:
		return "", nil, fmt.Errorf("missing destination before '<-'")
	case len(left) > 1:
		return "", nil, fmt.Errorf("expected a single destination before '<-', got %q", strings.Join(left, " "))
	}
	items, err = parseItems(right)
	return left[0], items, err
}

func hasArrow(s string) bool {
	return strings.Contains(s, "->") || strings.Contains(s, "<-")
}

// parseItems parses a list of item tokens.
func parseItems(tokens []string) ([]Item, error) {
	items := make([]Item, 0, len(tokens))
	for _, tok := range tokens {
		if hasArrow(tok) {
			return nil, fmt.Errorf("unexpected arrow in %q", tok)
		}
		item, err := ParseItem(tok)
		if err != nil {
			return nil, err
		}
		if err := validateNames(item, tok); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// validateNames checks that every name in item is a Go identifier.
// ParseItem does not do this itself because command-line specifiers
// passed to it may contain glob patterns.
func validateNames(item Item, tok string) error {
	if item.IsFileMove {
		return nil
	}
	names := []struct{ what, s string }{
		{"name", item.Name},
		{"rename", item.Rename},
		{"type", item.MethodOf},
		{"field rename", item.FieldRename},
	}
	for _, n := range names {
		if n.s != "" && !token.IsIdentifier(n.s) {
			return fmt.Errorf("invalid %s %q in %q", n.what, n.s, tok)
		}
		if n.s == "_" {
			return fmt.Errorf("%s %q in %q cannot be the blank identifier", n.what, n.s, tok)
		}
	}
	if item.Field != "" {
		for seg := range strings.SplitSeq(item.Field, ".") {
			if !token.IsIdentifier(seg) {
				return fmt.Errorf("invalid field path %q in %q", item.Field, tok)
			}
			if seg == "_" {
				return fmt.Errorf("field path %q in %q cannot contain the blank identifier", item.Field, tok)
			}
		}
	}
	return nil
}

// ParseItem parses a single item token.
//
// Grammar:
//
//	path/to/file.go                      whole-file move (valid only with a .go dest)
//	[source:]name                        bare reference
//	[source:]name=new                    rename
//	[source:]name=Type.Method            attach function as method
//	[source:]Type.field                  bare field/method reference
//	[source:]Type.field=new              field rename
//	[source:]Type.method=!               detach method (keep name)
//	[source:]Type.method=!new            detach method and rename
//	[source:]name=-                      remove declaration
//	[source:]Type.method=-               remove method
//	package.name[...]                    package-qualified form of any above
//
// "#" may replace the first "." after the type name. After a package
// source it also makes the last "." before it end the package path,
// which is needed when both ./yaml and ./yaml.v3 define the item.
func ParseItem(tok string) (Item, error) {
	var item Item

	// Whole-file move: a token that looks like a .go file path with no
	// qualifier, rename, or field syntax. Must be paired with a .go dest.
	if strings.HasSuffix(tok, ".go") && !strings.ContainsAny(withoutDrive(tok), ":=#") {
		return Item{Source: tok, IsFileMove: true}, nil
	}

	rest := tok
	// An explicit ./file.go: qualifier can contain rule punctuation.
	// Otherwise only a colon before "=" or "#" ends a source, so
	// "Foo=a:b" remains a rename to an invalid name.
	lhs := tok
	if i := strings.LastIndex(tok, ".go:"); i >= 0 && strings.HasPrefix(tok, "./") {
		lhs = tok[:i+len(".go:")]
	} else if i := strings.IndexAny(tok, "=#"); i >= 0 {
		lhs = tok[:i]
	}
	if i := strings.LastIndex(lhs, ":"); i >= 0 {
		// Explicit file or directory source: "path:Name".
		if i == 0 {
			return Item{}, fmt.Errorf("missing source before ':' in %q", tok)
		}
		item.Source = tok[:i]
		rest = tok[i+1:]
		item.SourceExact = true
	} else {
		// Package reference (relative or absolute). Only the part before
		// any "#" or "=" is considered, so that dotted field paths such
		// as "./pkg.T#A.b" stay intact.
		//
		// With an explicit "#", the name is a single identifier, so the
		// last "." after the last "/" ends the package path; this keeps
		// "gopkg.in/yaml.v3.Node#Kind" intact. Otherwise the first "."
		// ends it, so "./pkg.T.field" names a field. A package whose last
		// element contains "." then parses with part of its path in the
		// name; relo.ResolveItem tries the later dots and keeps the split
		// whose package defines the name.
		head := tok
		explicitField := false
		if i := strings.IndexAny(tok, "#="); i >= 0 {
			head = tok[:i]
			explicitField = tok[i] == '#'
		}
		if lastSlash := strings.LastIndex(head, "/"); lastSlash >= 0 {
			last := head[lastSlash+1:]
			dotOff := strings.Index(last, ".")
			if explicitField {
				dotOff = strings.LastIndex(last, ".")
			} else if dotOff > 0 {
				// Components that cannot name a declaration must belong
				// to the package (./pkg.v2-beta.F or ./pkg.2.T.X).
				for start := dotOff + 1; start < len(last); {
					part, _, ok := strings.Cut(last[start:], ".")
					if !ok || part == "" {
						break
					}
					end := start + len(part)
					if !token.IsIdentifier(part) && !strings.ContainsAny(part, "*?[]") {
						dotOff = end
					}
					start = end + 1
				}
			}
			// "./.Name" names the package in the current directory,
			// but "pkg/.Name" has an empty last path element.
			if dir := path.Base(head[:lastSlash+1]); dotOff == 0 && dir != "." && dir != ".." {
				return Item{}, fmt.Errorf("missing package name before '.' in %q", tok)
			}
			if dotOff >= 0 {
				dot := lastSlash + 1 + dotOff
				item.Source = tok[:dot]
				item.SourceExact = explicitField
				rest = tok[dot+1:]
			}
		}
	}

	if rest == "" {
		return Item{}, fmt.Errorf("missing name in %q", tok)
	}

	// "Type.field" is shorthand for "Type#field", on the left of "="
	// and in an attach target on the right ("fn=Type.Method").
	if lhs, rhs, hasEq := strings.Cut(rest, "="); !strings.Contains(lhs, "#") {
		lhs = strings.Replace(lhs, ".", "#", 1)
		if hasEq && !strings.Contains(lhs, "#") && !strings.Contains(rhs, "#") {
			rhs = strings.Replace(rhs, ".", "#", 1)
		}
		rest = lhs
		if hasEq {
			rest += "=" + rhs
		}
	}

	// Route on the relative position of the first '#' and first '='.
	h := strings.Index(rest, "#")
	e := strings.Index(rest, "=")

	switch {
	case h < 0 && e < 0:
		item.Name = rest

	case e < 0:
		// Bare field/method reference: Type#Name.
		item.Name = rest[:h]
		item.Field = rest[h+1:]
		if item.Name == "" {
			return Item{}, fmt.Errorf("missing type before '#' in %q", tok)
		}
		if item.Field == "" {
			return Item{}, fmt.Errorf("missing field name after '#' in %q", tok)
		}

	case h < 0 || e < h:
		// Top-level rename or attach: name=rhs.
		item.Name = rest[:e]
		rhs := rest[e+1:]
		if item.Name == "" {
			return Item{}, fmt.Errorf("missing name before '=' in %q", tok)
		}
		if rhs == "" {
			return Item{}, fmt.Errorf("missing rename after '=' in %q", tok)
		}
		if strings.HasPrefix(rhs, "!") {
			return Item{}, fmt.Errorf("'=!' only valid after a method reference in %q", tok)
		}
		if rhs == "-" {
			item.Remove = true
		} else if typ, method, ok := strings.Cut(rhs, "#"); ok {
			// Attach: fn=Type#Method.
			item.MethodOf = typ
			item.Rename = method
			if item.MethodOf == "" {
				return Item{}, fmt.Errorf("missing type before '#' on right side of %q", tok)
			}
			if item.Rename == "" {
				return Item{}, fmt.Errorf("missing method name after '#' on right side of %q", tok)
			}
			if strings.Contains(item.Rename, "#") {
				return Item{}, fmt.Errorf("unexpected '#' in method name %q", item.Rename)
			}
		} else {
			item.Rename = rhs
		}

	default: // h < e: field form with rename or detach
		item.Name = rest[:h]
		item.Field = rest[h+1 : e]
		rhs := rest[e+1:]
		if item.Name == "" {
			return Item{}, fmt.Errorf("missing type before '#' in %q", tok)
		}
		if item.Field == "" {
			return Item{}, fmt.Errorf("missing field name before '=' in %q", tok)
		}
		if rhs == "-" {
			item.Remove = true
		} else if strings.HasPrefix(rhs, "!") {
			item.Detach = true
			item.FieldRename = rhs[1:]
			if strings.ContainsAny(item.FieldRename, "#=") {
				return Item{}, fmt.Errorf("unexpected '#' or '=' in detach name %q", item.FieldRename)
			}
		} else if i := strings.IndexAny(rhs, ".#"); i >= 0 && strings.Contains(item.Source, "/") &&
			!item.SourceExact {
			typ, method := rhs[:i], rhs[i+1:]
			// "./yaml.v3.fn=Node.F": no field is renamed to a dotted
			// name, so this attaches fn once relo.ResolveItem moves
			// "v3" into the package path. A ":" or "#" fixes the
			// package path, so there it is an attach with a field.
			if typ == "" || method == "" {
				return Item{}, fmt.Errorf("attach needs a receiver type and method name in %q", tok)
			}
			item.MethodOf = typ
			item.Rename = method
		} else {
			if strings.Contains(rhs, ".") {
				return Item{}, fmt.Errorf("cannot rename field %q to %q in %q; attach (fn=Type.Method) needs a function without a field on the left", item.Field, rhs, tok)
			}
			item.FieldRename = rhs
			if item.FieldRename == "" {
				return Item{}, fmt.Errorf("missing field rename after '=' in %q", tok)
			}
			if strings.ContainsAny(item.FieldRename, "#=") {
				return Item{}, fmt.Errorf("unexpected '#' or '=' in rename %q", item.FieldRename)
			}
		}
	}

	if item.Name == "" {
		return Item{}, fmt.Errorf("missing name in %q", tok)
	}

	return item, nil
}

func withoutDrive(rest string) string {
	if len(rest) >= 2 && rest[1] == ':' && 'a' <= rest[0]|0x20 && rest[0]|0x20 <= 'z' {
		rest = rest[2:] // Windows drive letter
	}
	return rest
}

// validateDest checks that a rule destination names a .go file. An empty
// dest (a rename-only rule) is valid.
func validateDest(dest string) error {
	if dest == "" {
		return nil
	}
	rest := withoutDrive(dest)
	base := path.Base(strings.ReplaceAll(rest, `\`, "/"))
	if !strings.HasSuffix(rest, ".go") || base == ".go" || strings.ContainsAny(rest, ":#=") {
		return fmt.Errorf("destination %q must be a .go file path", dest)
	}
	return nil
}

// validateFileMove enforces that file-move items appear alone.
func validateFileMove(items []Item) error {
	hasFileMove := false
	for _, it := range items {
		if it.IsFileMove {
			hasFileMove = true
			break
		}
	}
	if !hasFileMove {
		return nil
	}
	if len(items) != 1 {
		return fmt.Errorf("file-move rule must have exactly one source file")
	}
	return nil
}

// parseDirective checks whether trimmed is a "@key value" or "@key=value"
// directive. Comments must already be stripped.
func parseDirective(trimmed string) (Directive, bool) {
	if !strings.HasPrefix(trimmed, "@") {
		return Directive{}, false
	}
	rest := trimmed[1:]
	if rest == "" {
		return Directive{}, false
	}

	i := strings.IndexAny(rest, " =\t")
	if i < 0 {
		return Directive{Key: rest}, true
	}
	key, value := rest[:i], strings.TrimSpace(rest[i:])
	// "@key =value" and "@key = value" mean "@key=value".
	if v, ok := strings.CutPrefix(value, "="); ok {
		value = strings.TrimSpace(v)
	}
	if key == "" {
		return Directive{}, false
	}
	return Directive{Key: key, Value: value}, true
}

// stripComment removes the comment portion of a line.
// A '#' starts a comment only when it is at position 0 or preceded by whitespace,
// so that '#' inside tokens (e.g. Name#Field) is preserved.
func stripComment(line string) string {
	for i := range len(line) {
		if line[i] != '#' {
			continue
		}
		prev, _ := utf8.DecodeLastRuneInString(line[:i])
		if i == 0 || unicode.IsSpace(prev) {
			return line[:i]
		}
	}
	return line
}
