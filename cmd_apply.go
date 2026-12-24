package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/scanner"
	"io"
	"os"
	"os/exec"
	"runtime/pprof"
	"strconv"
	"strings"

	"github.com/zeebo/clingy"

	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/relo"
	"github.com/loov/gorelo/rules"
)

type cmdApply struct {
	args       []string
	verbose    bool
	cpuprofile string
	dryRun     bool
	noVerify   bool
}

func (c *cmdApply) Setup(params clingy.Parameters) {
	verboseOpts := []clingy.Option{clingy.Short('v'), clingy.Transform(strconv.ParseBool), clingy.Boolean}
	if c.dryRun {
		// check always prints the plan; -v stays accepted for old scripts.
		verboseOpts = append(verboseOpts, clingy.Hidden)
	}
	c.verbose = params.Flag("verbose", "print each file edit to stderr", false, verboseOpts...).(bool)
	c.noVerify = params.Flag("no-verify", "skip type-checking the edited packages before writing", false,
		clingy.Transform(strconv.ParseBool), clingy.Boolean).(bool)
	c.cpuprofile = params.Flag("cpuprofile", "write CPU profile to file", "", clingy.Advanced).(string)
	c.args = params.Arg("rule-or-file", "rule string or path to a .rules file",
		clingy.Repeated, clingy.Optional).([]string)
}

func (c *cmdApply) Execute(ctx context.Context) error {
	ruleFiles, inlineRules := classifyArgs(c.args)
	defaultFile := len(c.args) == 0
	if defaultFile {
		ruleFiles = []string{"gorelo.rules"}
	}
	return withProfile(c.cpuprofile, func() error {
		return runRelo(ctx, reloOptions{
			verbose:      c.verbose,
			dryRun:       c.dryRun,
			noVerify:     c.noVerify,
			ruleFiles:    ruleFiles,
			inlineRules:  inlineRules,
			defaultFiles: defaultFile,
		})
	})
}

// classifyArgs splits args into rule files and inline rules. An argument
// naming an existing regular file is a file even when it looks like a
// rule, so that "v=2.rules" can be loaded.
func classifyArgs(args []string) (files, rules []string) {
	for _, arg := range args {
		if fi, err := os.Stat(arg); err == nil && fi.Mode().IsRegular() {
			files = append(files, arg)
		} else if isRuleSyntax(arg) {
			rules = append(rules, arg)
		} else {
			files = append(files, arg)
		}
	}
	return files, rules
}

func isRuleSyntax(s string) bool {
	return strings.Contains(s, "->") ||
		strings.Contains(s, "<-") ||
		strings.Contains(s, "=") ||
		strings.Contains(s, "#") ||
		strings.HasPrefix(s, "@")
}

func withProfile(path string, fn func() error) (err error) {
	if path == "" {
		return fn()
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if err := pprof.StartCPUProfile(f); err != nil {
		return err
	}
	defer pprof.StopCPUProfile()
	return fn()
}

type reloOptions struct {
	verbose      bool
	dryRun       bool
	noVerify     bool
	ruleFiles    []string
	inlineRules  []string
	defaultFiles bool
}

func runRelo(ctx context.Context, opts reloOptions) error {
	var merged rules.File
	stdout, stderr := clingy.Stdout(ctx), clingy.Stderr(ctx)

	for _, rulesPath := range opts.ruleFiles {
		data, err := os.ReadFile(rulesPath)
		if err != nil {
			if opts.defaultFiles && os.IsNotExist(err) {
				return fmt.Errorf("%s not found; pass rules or a rules file", rulesPath)
			}
			return err
		}
		f, err := rules.Parse(rulesPath, data)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", rulesPath, err)
		}
		merged.Directives = append(merged.Directives, f.Directives...)
		merged.Rules = append(merged.Rules, f.Rules...)
	}

	for i, r := range opts.inlineRules {
		f, err := rules.Parse(fmt.Sprintf("arg[%d]", i), []byte(r))
		if err != nil {
			return fmt.Errorf("parsing rule %q: %w", r, err)
		}
		merged.Directives = append(merged.Directives, f.Directives...)
		merged.Rules = append(merged.Rules, f.Rules...)
	}

	if len(merged.Rules) == 0 {
		return fmt.Errorf("no rules specified")
	}

	// Process directives.
	reloOpts := &relo.Options{NoVerify: opts.noVerify}
	var fmtCmd string
	for _, d := range merged.Directives {
		switch d.Key {
		case "stubs":
			stubs, err := strconv.ParseBool(cmp.Or(d.Value, "true"))
			if err != nil {
				return fmt.Errorf("@stubs: invalid value %q, want true or false", d.Value)
			}
			reloOpts.Stubs = stubs
		case "fmt":
			if strings.TrimSpace(d.Value) == "" {
				return fmt.Errorf("@fmt needs a formatter command")
			}
			fmtCmd = d.Value
		default:
			return fmt.Errorf("unknown directive @%s", d.Key)
		}
	}

	// Load index.
	ix, absDir, err := loadIndex()
	if err != nil {
		return err
	}
	warnLoadErrors(ctx, ix)
	relos, fileMoves, err := relo.FromRules(ix, merged.Rules, absDir)
	if err != nil {
		return err
	}

	// Compile plan.
	plan, err := relo.Compile(ix, relos, fileMoves, reloOpts)
	if err != nil {
		return fmt.Errorf("compiling plan: %w", err)
	}

	// Print warnings to stderr (always).
	for _, w := range plan.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
	}

	// Writing a file that did not parse would drop what the parser
	// skipped.
	broken := syntaxErrorFiles(ix)
	for _, edit := range plan.Edits {
		if broken[edit.Path] {
			return fmt.Errorf("%s has syntax errors; fix them before applying", relPath(absDir, edit.Path))
		}
	}

	// Dry run or verbose: print plan summary.
	if opts.dryRun || opts.verbose {
		// check prints the plan as its output; apply -v reports it on
		// stderr next to the writes.
		w := stdout
		if !opts.dryRun {
			w = stderr
		}
		printDeclSummary(w, ix, relos, fileMoves, absDir)
		fmt.Fprintln(w)
		for _, edit := range plan.Edits {
			fmt.Fprintf(w, "  %-7s %s\n", editAction(edit), relPath(absDir, edit.Path))
		}
		if opts.dryRun {
			return nil
		}
	}

	// Apply plan.
	if err := relo.Apply(plan); err != nil {
		return fmt.Errorf("applying plan: %w", err)
	}

	// Run formatter if configured.
	if fmtCmd != "" {
		var paths []string
		for _, edit := range plan.Edits {
			if !edit.IsDelete {
				paths = append(paths, edit.Path)
			}
		}
		if len(paths) > 0 {
			if err := runFormatter(fmtCmd, paths, stdout, stderr); err != nil {
				return fmt.Errorf("edits were written, but formatter %q failed: %w", fmtCmd, err)
			}
		}
	}

	return nil
}

// syntaxErrorFiles returns the paths of the files that failed to parse.
func syntaxErrorFiles(ix *mast.Index) map[string]bool {
	files := make(map[string]bool)
	for _, err := range ix.Errors {
		var list scanner.ErrorList
		if errors.As(err, &list) {
			for _, e := range list {
				files[e.Pos.Filename] = true
			}
		}
	}
	return files
}

// runFormatter splits the command string and runs it with the given file paths appended.
func runFormatter(cmdStr string, paths []string, stdout, stderr io.Writer) error {
	parts := strings.Fields(cmdStr)
	if len(parts) == 0 {
		return nil
	}
	args := make([]string, 0, len(parts)-1+len(paths))
	args = append(args, parts[1:]...)
	args = append(args, paths...)
	cmd := exec.Command(parts[0], args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func editAction(edit relo.FileEdit) string {
	switch {
	case edit.IsNew:
		return "create"
	case edit.IsDelete:
		return "delete"
	default:
		return "modify"
	}
}

func printDeclSummary(w io.Writer, ix *mast.Index, relos []relo.Relo, fileMoves []relo.FileMove, absDir string) {
	for _, fm := range fileMoves {
		from := relPath(absDir, fm.From)
		to := relPath(absDir, fm.To)
		fmt.Fprintf(w, "  move    %s -> %s\n", from, to)
	}

	for _, r := range relos {
		grp := ix.Group(r.Ident)
		if grp == nil {
			continue
		}

		name := grp.Name
		kind := objectKindString(grp.Kind)

		srcFile := physicalLocation(ix, absDir, r.Ident).File

		// Describe the action.
		switch {
		case r.Remove:
			fmt.Fprintf(w, "  remove  %-7s %-20s %s\n", kind, name, srcFile)

		case r.Detach && r.MoveTo != "" && r.Rename != "":
			fmt.Fprintf(w, "  detach  %-7s %s -> %s=%s\n",
				kind, name, relPath(absDir, r.MoveTo), r.Rename)
		case r.Detach && r.MoveTo != "":
			fmt.Fprintf(w, "  detach  %-7s %s -> %s\n",
				kind, name, relPath(absDir, r.MoveTo))
		case r.Detach && r.Rename != "":
			fmt.Fprintf(w, "  detach  %-7s %s -> %s\n", kind, name, r.Rename)
		case r.Detach:
			fmt.Fprintf(w, "  detach  %-7s %s\n", kind, name)

		case r.MethodOf != "" && r.MoveTo != "":
			fmt.Fprintf(w, "  attach  %-7s %s -> %s.%s in %s\n",
				kind, name, r.MethodOf, r.Rename, relPath(absDir, r.MoveTo))
		case r.MethodOf != "":
			fmt.Fprintf(w, "  attach  %-7s %s -> %s.%s\n",
				kind, name, r.MethodOf, r.Rename)

		case r.MoveTo != "" && r.Rename != "":
			fmt.Fprintf(w, "  move    %-7s %s=%s  %s -> %s\n",
				kind, name, r.Rename, srcFile, relPath(absDir, r.MoveTo))
		case r.MoveTo != "":
			fmt.Fprintf(w, "  move    %-7s %-20s %s -> %s\n",
				kind, name, srcFile, relPath(absDir, r.MoveTo))
		case r.Rename != "":
			fmt.Fprintf(w, "  rename  %-7s %s -> %s  in %s\n",
				kind, name, r.Rename, srcFile)
		}
	}
}
