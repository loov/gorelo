// Package rules parses relocation rule files that describe how Go
// declarations should be moved between files and optionally renamed.
//
// # Syntax overview
//
// A rules file is a sequence of rules, directives, comments, and blank lines.
// All file paths and package paths use forward slashes (/) as separators,
// regardless of the host operating system.
//
// # Comments
//
// Lines starting with # are comments. A # preceded by whitespace also starts
// an inline comment. The # inside an item token (e.g. ./pkg.Type#Field) is not
// treated as a comment.
//
//	# This is a comment.
//	server.go <- Server  # This is an inline comment.
//
// # Rules
//
// Each rule maps one or more items to a destination file path. There are
// three notations:
//
// Forward notation places items on the left and the destination on the right:
//
//	Server ServerOption -> server.go
//
// Reverse notation places the destination on the left:
//
//	server.go <- Server ServerOption
//
// Multiline notation uses reverse with indented continuation lines:
//
//	server.go <-
//	    Server
//	    ServerOption
//
// A rule starts in the first column; an indented line continues the
// rule above it. The arrow must be separated from the items and the
// destination by whitespace, and a rule has at most one arrow and one
// destination.
//
// In multiline notation, each indented line may contain one or more
// whitespace-separated items. The block ends at the next blank line,
// directive, or non-indented rule; comment lines do not end it.
// Indented lines are only allowed after a reverse rule.
//
// # Items
//
// An item identifies a declaration to move. In its simplest form it is
// just a name:
//
//	Server
//
// Items can carry additional modifiers described below. All modifiers
// are concatenated without spaces into a single token.
//
// # Renaming declarations
//
// Use = to rename a declaration at the destination:
//
//	Server=Core ServerOptions=Options -> server/core.go
//
// # Renaming struct fields and methods
//
// Write Type.Name to target a field or method of a type, and = to
// rename it:
//
//	server/core.go <-
//	    ServerOptions.Listen=Address
//	    Server.handle=Handle
//
// For fields nested inside anonymous (embedded) structs, use a dotted
// path through the anonymous field names:
//
//	server/core.go <-
//	    ServerOptions.Limits.min=Min
//
// A field can also be referenced without renaming:
//
//	server/core.go <-
//	    ServerOptions.Listen
//
// # Renaming parameters and locals
//
// Write Func.name or Type.Method.name to rename a parameter, result,
// receiver or local variable of a function or method. A field or
// method of that name takes precedence.
//
//	Serve.w=writer
//	Server.Start.s=srv
//
// "#" may be written in place of the first "." (ServerOptions#Listen).
// It is only needed after some package sources; see below.
//
// # Removing declarations
//
// Use =- to delete a declaration, or a method of a type:
//
//	Helper=-
//	Server.debug=-
//
// Removing a type also removes its methods. The removal is refused
// while code that stays refers to the declaration.
//
// # Attaching and detaching methods
//
// A top-level function can be turned into a method on a type by
// writing the target method on the right of the rename:
//
//	start=Server.Start                # attach 'start' as (*Server).Start
//	StartServer=Server.Start          # attach 'StartServer' as (*Server).Start
//	start=Server.Start -> server.go   # attach and move in one rule
//
// A method can be detached into a standalone function with "=!"
// (read as "cut"). The name after "!" becomes the function name;
// leave it empty to keep the method's name:
//
//	Server.Start=!                      # detach, keep the name "Start"
//	Server.Start=!startServer           # detach and rename to startServer
//	Server.Start=! -> util.go           # detach and move
//
// # Moving whole files
//
// An item that is a path ending in .go moves the whole file. It must be
// the only item of its rule and cannot appear on a continuation line:
//
//	old.go -> new.go
//	src/greet.go -> dst/greet.go
//
// # Source specifiers
//
// By default an item is resolved in the current package. A source
// specifier overrides this.
//
// Use : to specify a source file path (relative or with ./):
//
//	server/core_linux.go <-
//	    server_linux.go:File
//	    ./util/file_linux.go:File
//
// The path before : may also be a package directory. Everything before
// the last : is the path, so ./yaml.v3:Node names Node in ./yaml.v3.
//
// A file source picks which build-tag copy of a declaration moves. A
// rename applies to every copy, because files without a build tag
// refer to all of them under one name.
//
// Any path containing / is treated as a package path. The first dot
// after the last / separates the package from the declaration name, so
// further dots name a field or method. This works for both relative and
// absolute package paths:
//
//	server/core_linux.go <-
//	    ./util.File
//	    ./util.Server.Listen=Address
//	    github.com/loov/gorelo.Server
//
// ./.Server names Server in the package in the current directory.
//
// A package whose last path element contains a dot, such as
// gopkg.in/yaml.v3, still works: each dot is tried as the end of the
// package path, and the split whose package defines the named
// declaration wins. When both ./yaml and ./yaml.v3 define it (./yaml a
// type v3 with field Node.Kind, ./yaml.v3 a type Node with field Kind),
// the item is ambiguous and reported as an error. Write the field or
// method with # in that case; the last dot before the # then ends the
// package path:
//
//	./yaml.v3.Node#Kind=Tag    # field Kind of type Node in ./yaml.v3
//	./yaml.v3#Node.Kind=Tag    # field Node.Kind of type v3 in ./yaml
//
// Source specifiers can be combined with renames and field renames:
//
//	server.go <- file.go:Server=Core
//	server.go <- ./util.Server.Listen=Address
//	server.go <- github.com/loov/gorelo.Server=Core
//
// # Directives
//
// Lines starting with @ declare key-value directives that configure
// processing behavior. They are not rules and do not move or rename
// anything.
//
// Space-separated form:
//
//	@fmt goimports
//
// Equals-separated form:
//
//	@stubs=true
//
// Flag form (no value):
//
//	@verbose
//
// # Item grammar
//
// The full grammar for a single item token is:
//
//	item     = filepath                      # whole-file move (a path ending in .go)
//	         | [source] name [sep fieldpath] ["=" rhs]
//	source   = path ":"                      # file or package directory source
//	         | pkg "."                       # package source (any path with "/")
//	name     = identifier
//	sep      = "#" | "."
//	rhs      = identifier                    # plain rename
//	         | "-"                           # remove
//	         | "!" [identifier]              # detach (requires a field on the left)
//	         | identifier sep identifier     # attach (requires no field on the left)
//
// An attach cannot have a field on the left. ./p.T.f=A.B still parses,
// with T read as part of the package path ./p.T: the item attaches the
// function f of that package as method B of A.
//
//	fieldpath = identifier {"." identifier}
package rules
