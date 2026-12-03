package relo

import (
	"bytes"
	"fmt"
	"sort"

	ed "github.com/loov/gorelo/edit"
)

// emitCrossFileExtraction emits the Plan primitives that move each
// cross-file extracted span to its target file: a Move per unique
// source span (with appropriate GroupRender so the destination text
// is wrapped/separated correctly), plus carried Insert/Delete/Replace
// primitives in the source span for the qualification rewrites
// (renames, cross-target package qualifications, self-import
// removals, import-alias rewrites). Cross-target imports/aliases
// discovered during the walk are added to the importSet so that
// applyImportsPass can install them in the destination file.
//
// File-move-synthesized rrs are skipped — assembleFileMoves owns
// their rendering via a sub-Plan.
// rewriteAllCrossFileQualifiers rewrites qualifier references inside
// every cross-file-moved span in a single pass. Both per-decl
// extraction and file-move paths share this loop; only the Move
// emission differs.
func rewriteAllCrossFileQualifiers(cc *compileCtx) {
	for _, rr := range cc.resolved {
		if !rr.isCrossFileMove() || rr.File == nil {
			continue
		}
		s := cc.spans[rr]
		if s == nil {
			continue
		}
		origin := "extract"
		if rr.FromFileMove != nil {
			origin = "filemove"
		}
		rewriteSpanQualifiers(cc, rr, s, origin)
	}
}

func emitCrossFileExtraction(cc *compileCtx) {
	spans, edits := cc.spans, cc.edits
	type spanKey struct {
		path       string
		start, end int
	}
	emittedSpan := make(map[spanKey]bool)

	for _, rr := range cc.resolved {
		if !rr.isCrossFileMove() || rr.File == nil || rr.FromFileMove != nil {
			continue
		}
		s := spans[rr]
		if s == nil {
			continue
		}
		srcPath := rr.File.Path

		key := spanKey{srcPath, s.Start, s.End}
		if emittedSpan[key] {
			continue
		}
		emittedSpan[key] = true

		opts := ed.MoveOptions{Dedent: s.IsGrouped}
		if s.IsGrouped {
			opts.GroupKeyword = s.Keyword
			if s.Keyword == "const" {
				// iota and implicit repetition depend on the block a
				// spec sits in, so specs from different const blocks
				// must not merge into one block at the destination.
				opts.GroupKeyword = fmt.Sprintf("const\x00%s:%d", srcPath, s.Decl.Pos())
			}
			opts.GroupRender = goBlockRenderer(s.Keyword)
		} else {
			opts.GroupRender = goItemRenderer()
		}
		edits.Move(
			ed.Span{Path: srcPath, Start: s.Start, End: s.End},
			ed.Anchor{Path: rr.TargetFile, Offset: -1},
			opts,
			"extract",
		)
	}
}

// emitEdit emits a single Insert, Delete, or Replace primitive onto
// plan based on whether start==end (Insert), new=="" (Delete), or
// neither (Replace).
func emitEdit(plan *ed.Plan, path string, start, end int, new string, origin string) {
	switch {
	case start == end:
		plan.Insert(ed.Anchor{Path: path, Offset: start}, new, ed.SideBefore, origin)
	case new == "":
		plan.Delete(ed.Span{Path: path, Start: start, End: end}, origin)
	default:
		plan.Replace(ed.Span{Path: path, Start: start, End: end}, new, origin)
	}
}

// goBlockRenderer returns an edit.GroupRenderer that wraps a same-keyword
// run of items in Go's `keyword (\n\t…\n)\n` block form, or in the
// inline `keyword X` form when there's a single item. The single-item
// form inserts the keyword before the first non-comment line so that
// any leading doc comment stays above the keyword. The renderer
// prepends a leading newline so consecutive groups at one destination
// are visually separated.
func goBlockRenderer(kw string) ed.GroupRenderer {
	return func(items [][]byte) []byte {
		if len(items) == 1 {
			body := bytes.TrimRight(items[0], "\n")
			return []byte("\n" + prependKeyword(string(body), kw) + "\n")
		}
		var b bytes.Buffer
		b.WriteString("\n" + kw + " (\n")
		for _, item := range items {
			body := bytes.TrimRight(item, "\n")
			for line := range bytes.SplitSeq(body, []byte{'\n'}) {
				b.WriteByte('\t')
				b.Write(line)
				b.WriteByte('\n')
			}
		}
		b.WriteString(")\n")
		return b.Bytes()
	}
}

// goItemRenderer returns the GroupRenderer used for non-grouped
// declarations (empty GroupKeyword): each item becomes its own
// `\n<text>\n` block so adjacent items at the same destination are
// separated by a blank line.
func goItemRenderer() ed.GroupRenderer {
	return func(items [][]byte) []byte {
		var b bytes.Buffer
		for _, item := range items {
			body := bytes.TrimRight(item, "\n")
			b.WriteByte('\n')
			b.Write(body)
			b.WriteByte('\n')
		}
		return b.Bytes()
	}
}

// planEditPaths returns the sorted set of file paths referenced by any
// primitive in p.
func planEditPaths(p *ed.Plan) []string {
	seen := make(map[string]bool)
	for _, prim := range p.Primitives() {
		switch x := prim.(type) {
		case ed.Insert:
			seen[x.Anchor.Path] = true
		case ed.Delete:
			seen[x.Span.Path] = true
		case ed.Replace:
			seen[x.Span.Path] = true
		case ed.Move:
			seen[x.Span.Path] = true
		}
	}
	out := make([]string, 0, len(seen))
	for path := range seen {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}
