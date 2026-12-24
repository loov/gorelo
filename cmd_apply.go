package main

import (
	"context"
	"errors"
	"fmt"
	"go/scanner"
	"io"
	"os"
	"os/exec"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"unicode"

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
	return withProfile(c.cpuprofile, func() error {
		return c.runRelo(ctx)
	})
}

// An existing regular file wins even when its name looks like a rule.
func isInlineRule(arg string) bool {
	if !isRuleSyntax(arg) {
		return false
	}
	fi, err := os.Stat(arg)
	return err != nil || !fi.Mode().IsRegular()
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

func (c *cmdApply) runRelo(ctx context.Context) error {
	var merged rules.File
	stdout, stderr := clingy.Stdout(ctx), clingy.Stderr(ctx)

	args := c.args
	if len(args) == 0 {
		args = []string{"gorelo.rules"}
	}
	for i, arg := range args {
		name := arg
		var data []byte
		if isInlineRule(arg) {
			name = fmt.Sprintf("arg[%d]", i)
			data = []byte(arg)
		} else {
			var err error
			data, err = os.ReadFile(arg)
			if err != nil {
				if len(c.args) == 0 && os.IsNotExist(err) {
					return fmt.Errorf("%s not found; pass rules or a rules file", arg)
				}
				return err
			}
		}
		f, err := rules.Parse(name, data)
		if err != nil {
			return fmt.Errorf("parsing %q: %w", arg, err)
		}
		merged.Directives = append(merged.Directives, f.Directives...)
		merged.Rules = append(merged.Rules, f.Rules...)
	}

	if len(merged.Rules) == 0 {
		return fmt.Errorf("no rules specified")
	}

	// Process directives.
	stubs, err := merged.Stubs()
	if err != nil {
		return err
	}
	reloOpts := &relo.Options{NoVerify: c.noVerify, Stubs: stubs}
	var fmtCmd string
	var formatter []string
	for _, d := range merged.Directives {
		switch d.Key {
		case "stubs":
			continue
		case "fmt":
			formatter, err = formatterArgs(d.Value)
			if err != nil {
				return err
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

	var batches [][]string
	if len(formatter) > 0 {
		var paths []string
		for _, edit := range plan.Edits {
			if !edit.IsDelete {
				paths = append(paths, edit.Path)
			}
		}
		if len(paths) > 0 {
			formatter[0], err = exec.LookPath(formatter[0])
			if err != nil {
				return fmt.Errorf("@fmt: %w", err)
			}
			// Leave space for quoting and escaping on Windows.
			batches, err = formatterBatches(formatter, paths, 15*1024)
			if err != nil {
				return err
			}
		}
	}

	// Dry run or verbose: print plan summary.
	if c.dryRun || c.verbose {
		// check prints the plan as its output; apply -v reports it on
		// stderr next to the writes.
		w := stdout
		if !c.dryRun {
			w = stderr
		}
		printDeclSummary(w, ix, relos, fileMoves, absDir)
		fmt.Fprintln(w)
		for _, edit := range plan.Edits {
			fmt.Fprintf(w, "  %-7s %s\n", editAction(edit), relPath(absDir, edit.Path))
		}
		if c.dryRun {
			return nil
		}
	}

	// Apply plan.
	if err := relo.Apply(plan); err != nil {
		return fmt.Errorf("applying plan: %w", err)
	}

	for _, batch := range batches {
		cmd := exec.Command(formatter[0], append(slices.Clone(formatter[1:]), batch...)...)
		cmd.Stdout, cmd.Stderr = stdout, stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("edits were written, but formatter %q failed: %w", fmtCmd, err)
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

// formatterArgs groups quoted text without invoking a shell or treating
// backslashes in Windows paths as escapes. A single quote starts a
// quoted argument or flag value, but stays literal inside O'Brien.
func formatterArgs(text string) ([]string, error) {
	var args []string
	for text = strings.TrimSpace(text); text != ""; text = strings.TrimSpace(text) {
		var word strings.Builder
		var quote rune
		end := len(text)
		for i, c := range text {
			if quote != 0 {
				if c == quote {
					quote = 0
				} else {
					word.WriteRune(c)
				}
			} else if c == '"' || c == '\'' && (i == 0 || text[i-1] == '=') {
				quote = c
			} else if unicode.IsSpace(c) {
				end = i
				break
			} else {
				word.WriteRune(c)
			}
		}
		if quote != 0 {
			return nil, fmt.Errorf("@fmt: unterminated quote")
		}
		args = append(args, word.String())
		text = text[end:]
	}
	if len(args) == 0 || args[0] == "" {
		return nil, fmt.Errorf("@fmt needs a formatter command")
	}
	return args, nil
}

func formatterBatches(command, paths []string, limit int) ([][]string, error) {
	for _, arg := range command {
		limit -= len(arg) + 3
	}
	var batches [][]string
	start, remaining := 0, limit
	for i, path := range paths {
		size := len(path) + 3
		if size > limit {
			return nil, fmt.Errorf("@fmt command too long for %q", path)
		}
		if size > remaining {
			batches = append(batches, paths[start:i])
			start, remaining = i, limit
		}
		remaining -= size
	}
	if start < len(paths) {
		batches = append(batches, paths[start:])
	}
	return batches, nil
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
