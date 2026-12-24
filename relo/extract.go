package relo

import (
	"bytes"
	"fmt"

	ed "github.com/loov/gorelo/edit"
)

// movedDeclarations visits each source span once. A const block
// moving as a unit has a resolvedRelo for every name but takes one
// qualifier pass and one Move.
func (cc *compileCtx) movedDeclarations(yield func(*resolvedRelo, *span) bool) {
	seen := make(map[ed.Span]bool)
	for _, rr := range cc.resolved {
		s := cc.spans[rr]
		if s == nil || !rr.isCrossFileMove() {
			continue
		}
		key := ed.Span{Path: rr.File.Path, Start: s.Start, End: s.End}
		if seen[key] {
			continue
		}
		seen[key] = true
		if !yield(rr, s) {
			return
		}
	}
}

// rewriteAllCrossFileQualifiers rewrites qualifier references inside
// every cross-file-moved span in a single pass: renames, cross-target
// package qualifications, self-import removals and import-alias
// rewrites, emitted as Insert/Delete/Replace primitives in the source
// span that the span's Move carries along. Imports the rewritten code
// needs are added to the importSet so that applyImportsPass can
// install them in the destination file. Per-decl extractions and file
// moves share this loop; only the Move emission differs.
func rewriteAllCrossFileQualifiers(cc *compileCtx) {
	for rr, s := range cc.movedDeclarations {
		origin := "extract"
		if rr.FromFileMove != nil {
			origin = "filemove"
		}
		rewriteSpanQualifiers(cc, rr, s, origin)
	}
}

// emitCrossFileExtraction emits a Move per unique cross-file extracted
// span to its target file, with a GroupRender so the destination text
// is wrapped and separated correctly. File-move-synthesized relos are
// skipped; emitFileMoveEdits moves their whole file.
func emitCrossFileExtraction(cc *compileCtx) {
	for rr, s := range cc.movedDeclarations {
		if rr.FromFileMove != nil {
			continue
		}
		srcPath := rr.File.Path
		var opts ed.MoveOptions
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
		cc.edits.Move(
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
			// Indentation on continuation lines can be part of a raw string.
			b.Write(bytes.TrimRight(item, "\n"))
			b.WriteByte('\n')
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

// planEditPaths returns the set of file paths referenced by any
// primitive in p.
func planEditPaths(p *ed.Plan) map[string]bool {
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
			seen[x.Dest.Path] = true
		}
	}
	return seen
}
