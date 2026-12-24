// Package mast ("multi-AST") loads Go source code across multiple
// packages and build constraints, type-checks every file, and links
// all [go/ast.Ident] nodes that refer to the same logical entity into
// rename groups.
//
// # Overview
//
// Standard Go tooling type-checks one build-tag configuration at a
// time, so platform-specific files are invisible to each other. mast
// solves this by discovering every .go file in a package directory,
// partitioning them by build constraint, type-checking each partition
// separately, and merging the results into a single [Index]. The
// result is a unified view of every identifier across all platforms.
//
// # Loading
//
// Call [Load] with one or more package patterns:
//
//	ix, err := mast.Load(&mast.Config{Dir: "."}, "./...")
//
// [Load] returns an [Index] containing:
//   - Fset — the shared [go/token.FileSet] for position information.
//   - Pkgs — all loaded packages with their files and parsed ASTs.
//   - Foreign — files whose package clause differs from their
//     directory's package, each as its own package.
//   - Errors — non-fatal errors encountered during loading.
//   - FilesByPath — every file of Pkgs and Foreign by path.
//
// Load fails only when packages.Load itself fails. Errors in single
// packages or files, such as a missing directory or a syntax error, are
// collected in Errors and loading continues.
//
// Patterns are passed to [golang.org/x/tools/go/packages]. A directory
// whose files the host build excludes is still loaded when a pattern
// names it: "dir/..." covers dir and what lies below, a plain directory
// pattern only that directory.
//
// # Identifier groups
//
// Every [go/ast.Ident] that refers to a user-defined entity is
// assigned to a [Group]. A group collects all identifiers — both
// definitions and uses — that refer to the same logical entity across
// files and build-tag partitions. Renaming a group means renaming
// every identifier in it.
//
//	grp := ix.Group(ident) // returns *Group or nil
//	for _, id := range grp.Idents {
//	    fmt.Printf("%s at %s (%v)\n",
//	        id.Ident.Name,
//	        ix.Fset.Position(id.Ident.Pos()),
//	        id.Kind)
//	}
//
// Each [Group] carries:
//   - Name — the identifier name.
//   - Kind — the entity classification ([ObjectTypeName], [ObjectFunc],
//     [ObjectMethod], [ObjectField], [ObjectVar], [ObjectConst],
//     [ObjectPackageName], [ObjectLabel]).
//   - Pkg — the package path where the entity is defined.
//   - Idents — every occurrence, each marked as [IdentDef] or [IdentUse].
//
// Blank identifiers and uses that always resolve to the universe
// scope return nil from [Index.Group]. [Index.MixedUniverseUse]
// identifies uses with both predeclared and tracked bindings.
//
// # Build constraints and test files
//
// mast discovers all .go files in a package directory, including
// _test.go files, and extracts build constraints from //go:build
// directives and filename conventions (_linux.go, _amd64.go, etc.).
//
// Files are partitioned into sets that can be type-checked together.
// For each GOOS/GOARCH pair mast enumerates architecture levels,
// cumulative Go releases and up to eight independent switches, of
// which at most six may be custom tags. Above either limit it checks
// each constraint group separately with the unconstrained files.
//
// Identifiers that appear in multiple passes (for example a type
// defined in a shared file and used in two platform files) are
// automatically merged into the same group.
//
// Each file set is checked after its compatible imports. For example,
// two packages may import each other on different platforms. When
// combining dependencies would exceed 256 builds per platform, mast
// covers individual configurations but can skip combinations of them.
// Dependencies outside the load and cycles remaining among compatible
// file sets fall back to go/packages on the host.
//
// Production files are checked both alone and with same-package tests.
// External tests (package foo_test) can import the test helpers and
// appear as a separate [Package] with path "pkg_test".
//
// Every [File] carries a Pkg pointer back to the [Package] it belongs
// to, so from any [Ident] the containing package is available via
// ident.File.Pkg. This is needed when moving declarations between
// packages, where each use site may need its package qualifier and
// imports adjusted.
//
// # Embedded fields
//
// For embedded (anonymous) struct fields the field identifier is
// linked to the embedded type's group, so that renaming the type also
// renames the embedding site.
//
// # Limitations
//
// Type-checker errors are intentionally suppressed. This allows loading
// cross-platform code that would fail to compile under the host's build
// tags (e.g. a syscall used only on Linux), but it also means that
// invalid code is silently accepted. Only AST definitions, uses, and
// selections from the type-checker are retained; diagnostics are
// discarded.
//
// Above the switch limits the per-group passes do not see the
// files of other groups that a real build would combine with them;
// cross-partition linking (below) covers only package-level names.
//
// Cross-partition linking relies on [go/ast.File.Unresolved]: after all
// type-check passes, identifiers that remain untracked are matched to
// package-scope groups by name. This only links package-level symbols
// (not local variables, fields, or methods). If two package-scope
// symbols share a name (which cannot happen in valid Go but can in
// constraint-partitioned code with suppressed errors), the linking is
// ambiguous.
//
// Members of anonymous types reachable from package-level declarations
// use an owner path, such as Config.Items[] for the struct elements
// of a slice field. Named types own their members even when an alias
// or another defined type shares the same underlying struct. Members
// without a known owner fall back to a position-based key, stable
// within a single load only.
//
// Import aliases are treated as file-scoped (each gets a position-based
// key) to prevent merging two files' aliases for different packages
// into the same group. This means renaming one import alias does not
// automatically rename another file's alias for the same package.
//
// Embedded field identifiers are linked to the embedded type's group
// rather than a dedicated field group. [Index.EmbeddedFieldGroups]
// returns synthetic Use-only groups for composite literal keys and
// selectors that refer to the embedded field by name, but these groups
// have no Def ident — the definition site is part of the type name's
// group.
package mast
