package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/zeebo/clingy"

	"github.com/loov/gorelo/mast"
)

func main() { os.Exit(run()) }

func run() int {
	return runCLI(os.Args[1:], os.Stdout, os.Stderr)
}

func runCLI(args []string, out, errOut io.Writer) int {
	// A buffered writer remembers the first failed write even if a
	// command prints multiple rows without checking each one.
	stdout, stderr := bufio.NewWriter(out), bufio.NewWriter(errOut)
	ctx := context.Background()
	ok, err := (clingy.Environment{
		Name: "gorelo", Args: args, Stdout: stdout, Stderr: stderr,
	}).Run(ctx, func(cmds clingy.Commands) {
		// clingy guarantees that Flag/Arg results have the dynamic type
		// implied by the default value and transforms, so the bare type
		// assertions in each command's Setup are intentional — a mismatch
		// is a programmer bug, not a user error.
		cmds.New("apply", "apply rules from files and/or inline arguments", new(cmdApply))
		cmds.New("check", "dry-run: print plan without writing", &cmdApply{dryRun: true})
		cmds.New("deps", "show what a declaration depends on", new(cmdDeps))
		cmds.New("ls", "list declarations in the codebase", new(cmdLs))
		cmds.New("refs", "show where declarations are referenced", new(cmdRefs))
		cmds.New("coverage", "show which methods of a type each entry transitively reaches", new(cmdCoverage))
		cmds.New("grep", "find functions and methods whose source matches a glob", new(cmdGrep))
		cmds.New("cluster", "suggest declaration groupings", new(cmdCluster))
		cmds.New("help", "print rule syntax and examples", new(cmdHelp))
		cmds.New("skill", "print an LLM-oriented guide to using gorelo", new(cmdSkill))
	})
	if writeErr := stdout.Flush(); writeErr != nil && err == nil {
		err = fmt.Errorf("writing output: %w", writeErr)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gorelo: %v\n", err)
	}
	if stderr.Flush() != nil || !ok || err != nil {
		return 1
	}
	return 0
}

// loadIndex loads every package of the module that holds the working
// directory, or of every module in its go.work workspace, and returns the
// index together with the absolute working directory. Loading from the root
// lets a rename reach importers outside the working directory; relative
// paths in rules and arguments still resolve against the working directory.
//
// A working directory reached through a symlink is resolved first and
// published as PWD, so os.Getwd, filepath.Abs (used here and in relo) and the
// go command all see the same symlink-free path. Otherwise declarations in
// the same package can look like they live in different directories.
func loadIndex() (*mast.Index, string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, "", fmt.Errorf("resolving working directory: %w", err)
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, "", fmt.Errorf("resolving working directory: %w", err)
	}
	if err := os.Setenv("PWD", dir); err != nil {
		return nil, "", fmt.Errorf("resolving working directory: %w", err)
	}
	root, patterns, err := loadRoot(dir)
	if err != nil {
		return nil, "", err
	}
	ix, err := mast.Load(&mast.Config{Dir: root}, patterns...)
	if err != nil {
		return nil, "", fmt.Errorf("loading packages: %w", err)
	}
	if len(ix.Pkgs) == 0 {
		return nil, "", fmt.Errorf("no Go packages found in %s", root)
	}
	return ix, dir, nil
}

// loadRoot returns the directory to load packages from and the patterns
// that cover the build: the workspace root and each of its modules when
// go.work is in effect, otherwise the main module's root. Outside any
// module it falls back to dir itself.
func loadRoot(dir string) (string, []string, error) {
	out, err := goCmd(dir, "env", "GOWORK", "GOMOD")
	if err != nil {
		return "", nil, err
	}
	gowork, gomod, _ := strings.Cut(out, "\n")
	if gowork == "" || gowork == "off" {
		if gomod == "" || gomod == os.DevNull {
			return dir, []string{"./..."}, nil
		}
		root, err := filepath.EvalSymlinks(filepath.Dir(gomod))
		if err != nil {
			return "", nil, fmt.Errorf("resolving module root: %w", err)
		}
		return root, []string{"./..."}, nil
	}

	root, err := filepath.EvalSymlinks(filepath.Dir(gowork))
	if err != nil {
		return "", nil, fmt.Errorf("resolving workspace root: %w", err)
	}
	out, err = goCmd(root, "list", "-m", "-f", "{{.Dir}}")
	if err != nil {
		return "", nil, err
	}
	var patterns []string
	for modDir := range strings.SplitSeq(out, "\n") {
		if d, err := filepath.EvalSymlinks(modDir); err == nil {
			modDir = d
		}
		rel, err := filepath.Rel(root, modDir)
		if err != nil {
			return "", nil, fmt.Errorf("resolving workspace module %s: %w", modDir, err)
		}
		// path.Join turns a root module's "." into "./..." rather than "././...".
		patterns = append(patterns, "./"+path.Join(filepath.ToSlash(rel), "..."))
	}
	return root, patterns, nil
}

// goCmd runs the go command in dir and preserves empty output lines.
func goCmd(dir string, args ...string) (string, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSuffix(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n"), nil
}

type cmdHelp struct{}

func (c *cmdHelp) Setup(params clingy.Parameters) {}

func (c *cmdHelp) Execute(ctx context.Context) error {
	fmt.Fprint(clingy.Stdout(ctx), helpText)
	return nil
}

const helpText = `gorelo is a tool for refactoring Go codebases.
It applies moves, renames and rewrites to every file that
references the affected declarations, across all build tags at once.

Each positional argument to apply and check is either a path to a
.rules file or an inline rule string. An argument naming an existing
file is loaded as a file. Otherwise arguments containing rule syntax
(->, <-, =, #) or starting with @ are treated as inline rules, and
everything else is loaded as a file. With no arguments, gorelo.rules
is loaded by default.

Examples:
  gorelo apply                                    # apply gorelo.rules
  gorelo apply refactor.rules                     # different rules file
  gorelo apply "Server -> server.go"              # inline rule
  gorelo apply refactor.rules "X=Y -> target.go"  # file plus inline rule
  gorelo apply "@stubs" "Server -> server.go"     # with stubs directive

  gorelo check                 # preview without writing
  gorelo check refactor.rules  # preview specific file

  gorelo ls                    # list all declarations
  gorelo ls --json             # JSON output for tooling
  gorelo ls --detail Server    # include refs and deps for a type
  gorelo ls Server             # list a type and its methods
  gorelo ls ./pkg.Server       # qualified by package
  gorelo ls server.go:Server   # qualified by file

  gorelo deps Server           # show what Server depends on
  gorelo deps ./pkg.Server     # qualified by package

  gorelo refs Server           # show references to Server
  gorelo refs ./pkg.Server     # qualified by package
  gorelo refs Server.Start     # references to a method

  gorelo coverage -for DB 'Test*'                  # which DB methods each Test* reaches
  gorelo coverage -for ./pkg.DB '*_test.go:Test*'  # restrict entries by source glob
  gorelo coverage -for DB --by-method 'Test*'      # invert: per-method entry lists
  gorelo coverage -for 'DB.Get' 'Test*'            # narrow target to one method
  gorelo coverage -for 'DB.Get*' 'Test*'           # glob over methods of DB

  gorelo grep 'ctx.Done()'             # decls whose source contains the snippet
  gorelo grep 'http.*Handler'          # '*' spans any text, including newlines
  gorelo grep 'panic(|recover('        # '|' matches any of several patterns
  gorelo grep 'a \|\| b'                # '\' makes '|', '*' or '?' literal
  gorelo grep 'panic(' './pkg.*'       # restrict the search to a package
  gorelo grep 'recover()' 'DB.*'       # restrict to methods of type DB

  gorelo cluster               # suggest groupings for every package
  gorelo cluster ./pkg         # package and descendants (directory or import path)
  gorelo cluster --gamma 2     # higher gamma, more and smaller clusters
  gorelo cluster --rules ./pkg # print the groupings as move rules

Rule syntax:
  Server -> server.go                  # move declaration to file (forward)
  server.go <- Server Client           # move declarations to file (reverse)
  server.go <-                         # multiline reverse block
      Server
      Client

  old.go -> new.go                     # move a whole file (preserves order)
  src/greet.go -> dst/greet.go         # file move across packages

  OldName=NewName -> target.go         # move and rename
  Type.Field=NewField                  # rename a struct field or method
  Type.Outer.Inner=NewInner            # rename nested anonymous struct field
  Func.w=writer                        # rename a parameter or local
  Type.Method.t=rcvr                   # rename a receiver, param or local

  fn=Type.Method                       # attach function as a method
  fn=Type.Method -> server.go          # attach and move
  Type.Method=!                        # detach method, keep the name
  Type.Method=!newFn                   # detach and rename
  Type.Method=! -> util.go             # detach and move

  Helper=-                             # remove a declaration
  Type.Method=-                        # remove a method

  file.go:Server -> target.go          # disambiguate by source file
  ./pkg.Name -> target.go              # disambiguate by relative package
  ./pkg.Type.Field=NewField            # field or method behind a package
  ./yaml.v3.Type#Field=NewField        # '#' when ./yaml also has v3.Type.Field
  github.com/x/y.Name -> target.go     # disambiguate by full package path

Directives (in rules files):
  # run formatter on modified files
  @fmt goimports -w -local example.com/project
  # generate //go:fix backward-compat stubs
  @stubs=true
`
