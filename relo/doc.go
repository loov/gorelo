// Package relo moves and renames Go declarations across files and packages.
//
// The entry point is [Compile], which takes a [mast.Index] (a multi-AST
// index of the loaded module), a slice of [Relo] instructions and a
// slice of [FileMove] instructions, and returns a [Plan] containing the
// file edits. [Apply] writes the plan to
// disk.
//
// # Workflow
//
// A typical caller:
//
//  1. Loads the module with [mast.Load] to obtain a [mast.Index].
//  2. Builds []Relo and []FileMove instructions, either directly or via
//     [FromRules].
//  3. Calls [Compile] to produce a [Plan].
//  4. Inspects [Plan.Warnings] and [Plan.Edits].
//  5. Calls [Apply] to write changes to disk.
//
// # Compilation phases
//
// Compile runs the following phases in order:
//
//   - Preparation: reject destinations Go ignores, split renames of
//     function locals from the declaration relos, point each removal at
//     a private sink file next to the declaration, and expand each
//     FileMove into per-declaration relos.
//
//   - Phases 0–1 (resolve): validate each Relo, deduplicate per mast
//     group and defining file (build-tag variants of a declaration can
//     move independently), and synthesize related moves. For example, when a type is moved
//     cross-package its methods are automatically added. Unexported methods
//     with no external callers stay unexported; those called from outside
//     the type's own methods are auto-exported. Methods declared in
//     _test.go files stay put on same-package moves. On cross-package
//     moves they go to <target>_test.go when only the type's own methods
//     call them, and otherwise to the target file with a warning, since
//     tests left in the source package can only reach production code.
//     Validators that need the whole resolved set then reject unexported
//     names that move away from their users, detach or attach results
//     with unexported names used elsewhere, and moves into a file that
//     is itself moving.
//
//   - Phases 2–3 (spans): compute the byte ranges of declarations and
//     specs to extract, respecting const/var/import block semantics.
//     Moving part of a const block is rejected when it would change a
//     constant's iota value or separate a spec from the one whose implied
//     value it repeats. Removals are refused here while code that stays
//     still refers to the removed declaration.
//
//   - Phase 4 (constraints): refuse moving a declaration from a
//     build-constrained file into a file with a different constraint.
//
//   - Phase 5 (conflicts): detect movement conflicts (same group sent to
//     different targets), naming conflicts (duplicate names in the target
//     package or among a type's fields and methods, promoted ones
//     included; names that shadow a builtin the
//     package uses; references captured by locals), references to
//     unexported or main-package symbols, and build-constraint
//     propagation issues.
//
//   - Phase 6 (renames): walk mast groups to find every occurrence of each
//     renamed identifier and produce text edits. When stubs are enabled,
//     old names in the source file are preserved for backward compatibility.
//     Renames of function locals are computed here too.
//
//   - Phase 7 (imports): determine which imports the moved declarations
//     need at the target, resolve name collisions with aliases, and remove
//     self-imports. Imports that cannot be carried over (blank and dot
//     imports in a source file) produce warnings.
//
//   - Phase 7a (detach and attach): rewrite methods into functions and
//     functions into methods, along with their call sites.
//
//   - Phase 7b (consumers): rewrite files that import moved symbols from
//     external packages, updating qualifier expressions and imports.
//
//   - Phases 7c–7d (moved code): rewrite qualifiers inside moved
//     declarations and emit the moves themselves.
//
//   - Phase 8 (assemble): extract declarations from source files, build
//     target files, apply renames and import edits, remove moved
//     declarations from sources, and optionally generate //go:fix
//     backward-compatibility stubs. Drop removal sink edits before
//     checking the import graph.
//
//   - Phase 8b (import cycles): rebuild the module's import graph from
//     the assembled files and reject import cycles and name clashes
//     with remaining imports.
//
//   - Phase 8c (verify): type-check edited packages and their direct
//     and indirect importers in the index. Check the host and other
//     supported build configurations, including untouched files.
//     See [Verify] for limits on cgo and toolchain modes.
//     Reject newly introduced type errors.
//     [Options.NoVerify] skips this step. [Verify] runs it separately.
//
// # Stubs
//
// When [Options.Stubs] is true, Compile generates //go:fix type aliases
// and wrapper functions in the original package so that existing consumers
// continue to compile during an incremental migration.
package relo
