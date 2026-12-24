# gorelo

A CLI for refactoring Go codebases. Every rule updates all references
in the module, across all build constraints.

## When to use gorelo

- Move a type, function, var, or const to another file or package.
- Rename a declaration, or a struct field (including nested
  anonymous-struct fields).
- Convert a function to a method, or detach a method back to a function.
- Split a flat package into subpackages, optionally exporting private
  identifiers during the split.

## Workflow

1. Explore: `gorelo ls`, `gorelo refs <name>`, `gorelo deps <name>`,
   `gorelo coverage --for <type> <entries>`, `gorelo grep <pattern>`,
   `gorelo cluster`.
2. Preview: `gorelo check <rules>`.
3. Apply: `gorelo apply <rules>` (`-v` to log every edit).
4. Verify: `go build ./...` passes and `gorelo ls`/`refs` show the
   declarations where you intended them.

## Commands

- `apply [rule-or-file ...]` — apply rules; default file `gorelo.rules`.
- `check [rule-or-file ...]` — dry-run.
- `ls [specifier ...]` — list package-level declarations.
  Flags: `--json`, `--refs`, `--deps`, `--detail` (= `--refs --deps`).
- `refs <specifier ...>` — references to each declaration. Flag: `--json`.
- `deps <specifier ...>` — what each declaration or method depends on.
  Methods are listed as `Type.Method`; a name that several packages
  share gets its package path. Flag: `--json`.
- `coverage --for <type> <entry ...>` — see "Coverage" below.
  Flags: `--json`, `--by-method`.
- `grep <pattern> [specifier ...]` — see "Grep" below. Flag: `--json`.
- `cluster [package ...]` — suggest groupings of the declarations in
  each package (all packages by default; a package is a directory or an
  import path, `/...` included). Flags: `--json`, `--rules` (print the
  groupings as move rules), `--gamma` (default 1; higher gives more,
  smaller clusters).
- `help` — rule-syntax cheat sheet.
- `skill` — this guide.

Each positional argument to `apply`/`check` is either a `.rules` file
path or an inline rule string. An existing regular file always wins,
even for names like `v=2.rules`. Otherwise an argument is inline when
it contains `->`, `<-`, `=`, `#`, or starts with `@`. Arguments are processed
in order. The last occurrence of a directive wins.

## Identifier specifiers

- `Name` — bare; errors if ambiguous across packages.
- `./pkg.Name` — qualified by relative package directory.
- `github.com/x/y.Name` — qualified by full import path.
- `file.go:Name` — qualified by source file (suffix match). Picks which
  build-tag copy moves; a rename still renames every copy.
- `Type.Method` — a method or field on a type.
- `Type.Outer.Inner` — a nested anonymous struct field.
- `./pkg.Type.Method` — the same behind a package source. A package
  directory with a dot in its name (`yaml.v3`) still resolves.
- `./pkg.Type#Method` — only needed when `./yaml.v3.Node.Kind` is
  reported as ambiguous, because `./yaml` defines `v3.Node.Kind` and
  `./yaml.v3` defines `Node.Kind`. `#` makes the last dot before it end
  the package path.

Globs (`*`, `?`) are accepted in `coverage` entry specifiers
(including `Type.Method*`), in the method part of `--for Type.Glob*`,
and in `grep` patterns and specifiers.
Not accepted elsewhere.

## Rule syntax

Move declarations:

```
Server ServerOption -> server.go     # forward
server.go <- Server ServerOption     # reverse
server.go <-                         # reverse, multi-line
    Server
    ServerOption
    Config
```

Rename:

```
OldName=NewName                      # rename in place
OldName=NewName -> target.go         # rename and move
Type.Field=NewField                  # rename a struct field
Type.Method=NewMethod                # rename a method
Func.w=writer                        # rename a parameter or local
Type.Method.s=srv                    # rename a receiver, param or local
Type.Outer.Inner=NewInner            # rename a nested anonymous field
```

Attach (function → method) and detach (method → function):

```
fn=Type.Method                       # first named parameter Type or *Type becomes the receiver
fn=Type.Method -> server.go          # attach and move
Type.Method=!                        # detach, keep the name
Type.Method=!newFn                   # detach and rename
Type.Method=! -> util.go             # detach and move
```

Remove (refused while references remain; a type takes its methods):

```
Helper=-                             # delete a declaration
Type.Method=-                        # delete a method
```

Move a whole file (preserves declaration order and doc comments; the
destination must not exist):

```
old.go -> new.go                     # within the same package
src/greet.go -> dst/greet.go         # across packages
```

Directives (in `.rules` files; also accepted as bare inline args):

```
@fmt goimports -w -local example.com/proj   # formatter for changed files
@stubs=true                                  # //go:fix backward-compat aliases
```

## Coverage

`coverage` answers "which methods of type T does each of these callers
actually reach, transitively?" It's a scoped static call-graph slice.

Use it to:

- See which tests exercise which methods of an API
  (`gorelo coverage --for ./db.DB 'Test*'`).
- Find unused methods on a type (methods with zero reaching entries) —
  candidates for deletion before a refactor.
- Plan a type split: group methods by which entries call them
  (`--by-method` inverts the report).
- Verify a refactor: re-run before and after to confirm coverage hasn't
  regressed.

The walk follows references to package-level functions and methods
through declaration bodies — a function passed as a value counts as
reached, not only calls. Dynamic dispatch is not resolved: a call
through an interface reaches the interface method, not its concrete
implementations. Initializers of package-level vars are not followed,
so a method reached only through `var x = f()` does not count.

An entry is a function or method name (`Test*`, `./pkg.Run`), a method
on a type (`Server.Handle`, `Server.*`), or either behind a source glob
(`*_test.go:Test*`). Entries with the same name in several packages are
labeled with their package path.

## Grep

`grep` finds functions and methods whose source contains a pattern. It
answers "which declarations contain this string or code snippet?"

The pattern is a glob matched, as a substring, against the full
declaration source (doc comment, signature, and body):

- `*` matches any run of characters, including `/` and newlines.
- `?` matches any single character.
- `|` separates alternatives (`A|B|C`); a declaration matches when it
  contains any one of them. An empty alternative is an error.
- `\` makes the next `|`, `*`, `?` or `\` literal: `'a \|\| b'` finds
  `a || b`.
- A pattern with no wildcards is a literal substring.

Unlike the name-oriented globs elsewhere, the pattern is unanchored, so
it need not be wrapped in `*...*`. Output lists each matching
declaration with the source lines where a match begins.

Optional specifiers restrict where to search (multiple = union; none =
the whole module):

```
gorelo grep 'ctx.Done()'             # anywhere in the module
gorelo grep 'http.*Handler'          # '*' spans any text
gorelo grep 'panic(|recover('        # '|' matches any alternative
gorelo grep 'panic(' './pkg.*'       # only declarations in ./pkg
gorelo grep 'recover()' file.go      # only a file (suffix match)
gorelo grep 'ctx' 'Handle*'          # only decls whose name matches
gorelo grep 'recover()' 'DB.*'       # only methods of type DB
gorelo grep 'recover()' DB           # bare type name expands to DB.*
```

## JSON output

`ls`, `refs`, `deps`, `coverage`, `grep`, and `cluster` accept
`--json`. Schemas:

- `ls`: `[{file, package, build_tag?, decls: [{name, kind, receiver?,
  line, end, lines, refs?, deps?}]}]`
- `refs`: `[{name, kind, def_file, def_line, defs: [...], refs: [...]}]`
  (`defs` has one entry per build-tag variant)
- `deps`: `[{name, kind, def_file, def_line, deps: [...]}]`
- `coverage`: `{type, package, filter?, methods: [...], entries: [...]}`
- `grep`: `[{name, kind, receiver?, file, line, end, matches: [{line,
  text}]}]`
- `cluster`: `[{package, total_declarations, total_dependencies,
  modularity, gamma, clusters: [{id, cohesion, decls: [{name, kind,
  file, line}]}], unclustered: [{name, kind, file, line}]}]` (one
  object per package; cluster ids match the text and `--rules` output)

## Pitfalls

- **Methods follow their type.** Moving a type takes its methods with
  it. List a method explicitly only when you want to rename or relocate
  it differently from the type.
- **Cross-package moves reject unexported names with external refs.**
  Add a rename to export first: `oldName=NewName -> dst/file.go`.
- **File-move target must not exist.** To merge into an existing file,
  use per-declaration rules.
- **Build variants share a rename.** A rename covers every platform.
  A move selects one definition. To move both Linux and Windows copies,
  write separate rules for `server_linux.go:Server` and
  `server_windows.go:Server` with different destination files.
- **Default rule file.** `gorelo apply` with no args reads
  `gorelo.rules` from the working directory. Pass the file explicitly
  when scripting.

## Minimal example

```
# move Server to its own package, exporting the constructor
server/server.go <-
    Server
    newServer=New

# detach a method into a function named Shutdown, next to Server
Server.cleanup=!Shutdown -> server/shutdown.go
```
