package edit

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

// ConflictError is returned by Plan.Apply when two primitives overlap in
// a way that is not resolved by the carrying or endpoint-ordering rules.
//
// When a debug Plan is used, the conflicting primitives' Frames() method
// returns the call stacks recorded at the point they were added, which
// is the typical way to locate the emission sites responsible for a
// conflict.
type ConflictError struct {
	A, B   Primitive
	Reason string
}

func (e *ConflictError) Error() string {
	msg := fmt.Sprintf("edit conflict between %q and %q: %s", e.A.Origin(), e.B.Origin(), e.Reason)
	if loc := topFrame(e.A); loc != "" {
		msg += fmt.Sprintf("\n  A added at %s", loc)
	}
	if loc := topFrame(e.B); loc != "" {
		msg += fmt.Sprintf("\n  B added at %s", loc)
	}
	return msg
}

// topFrame returns a compact "file:line function" string for the innermost
// recorded frame of prim, or "" when no frames were captured.
func topFrame(prim Primitive) string {
	frames := prim.Frames()
	if len(frames) == 0 {
		return ""
	}
	f := frames[0]
	return fmt.Sprintf("%s:%d %s", f.File, f.Line, f.Function)
}

// Apply applies the plan to files and returns the resulting contents.
//
// files is a map from file path to original byte contents. Paths not
// present in files but referenced by a primitive are treated as if
// their original content were empty (Move destinations may create new
// files this way).
//
// On any composition conflict Apply returns a *ConflictError; on a
// bounds error or other structural problem it returns a plain error.
func (p *Plan) Apply(files map[string][]byte) (map[string][]byte, error) {
	moves := make(map[string][]int)
	for i, prim := range p.prims {
		if err := validatePrimitive(prim, files); err != nil {
			return nil, err
		}
		if mv, ok := prim.(Move); ok {
			moves[mv.Span.Path] = append(moves[mv.Span.Path], i)
		}
	}

	parent, err := classifyContainment(p.prims, files, moves)
	if err != nil {
		return nil, err
	}

	topLevel, err := p.lowerMoves(parent, files, moves)
	if err != nil {
		return nil, err
	}

	byFile := make(map[string][]Primitive)
	for _, prim := range topLevel {
		byFile[pathOf(prim)] = append(byFile[pathOf(prim)], prim)
	}

	out := make(map[string][]byte, len(files))
	for path, src := range files {
		dup := make([]byte, len(src))
		copy(dup, src)
		out[path] = dup
	}

	// Sorted so that the reported conflict does not depend on map order.
	for _, path := range slices.Sorted(maps.Keys(byFile)) {
		prims := byFile[path]
		src := out[path]
		newSrc, err := p.applyToFile(src, prims)
		if err != nil {
			return nil, err
		}
		if _, ok := files[path]; !ok && len(newSrc) == 0 {
			// Only no-op primitives named this new file; don't create it.
			continue
		}
		out[path] = newSrc
	}
	return out, nil
}

// pathOf returns the file path a primitive addresses.
func pathOf(prim Primitive) string {
	switch x := prim.(type) {
	case Insert:
		return x.Anchor.Path
	case Delete:
		return x.Span.Path
	case Replace:
		return x.Span.Path
	}
	return ""
}

// validatePrimitive checks a primitive's coordinates against the input
// file lengths. Move destinations on new files are permitted; all other
// coordinates must be within their file's bounds.
func validatePrimitive(prim Primitive, files map[string][]byte) error {
	switch x := prim.(type) {
	case Insert:
		if x.Side != SideBefore && x.Side != SideAfter {
			return fmt.Errorf("edit: Insert at %d in %q has invalid Side (origin %q)",
				x.Anchor.Offset, x.Anchor.Path, x.Origin())
		}
		src := files[x.Anchor.Path]
		off := x.Anchor.Offset
		if off == -1 {
			return nil
		}
		if off < 0 || off > len(src) {
			return fmt.Errorf("edit: Insert offset %d out of range [0,%d] in %q (origin %q)",
				off, len(src), x.Anchor.Path, x.Origin())
		}
	case Delete:
		return checkSpanBounds("Delete", x.Span, len(files[x.Span.Path]), x.Origin())
	case Replace:
		return checkSpanBounds("Replace", x.Span, len(files[x.Span.Path]), x.Origin())
	case Move:
		if err := checkSpanBounds("Move source", x.Span, len(files[x.Span.Path]), x.Origin()); err != nil {
			return err
		}
		dstLen := len(files[x.Dest.Path])
		off := x.Dest.Offset
		if off == -1 {
			return nil
		}
		if off < 0 || off > dstLen {
			return fmt.Errorf("edit: Move destination offset %d out of range [0,%d] in %q (origin %q)",
				off, dstLen, x.Dest.Path, x.Origin())
		}
	}
	return nil
}

// classifyContainment returns, for each primitive, the index of the
// innermost Move that contains it, or -1 if none does. Two Moves that
// overlap without nesting are reported as ConflictError.
func classifyContainment(prims []Primitive, files map[string][]byte, bySource map[string][]int) ([]int, error) {
	parent := make([]int, len(prims))
	for i := range parent {
		parent[i] = -1
	}

	// Move-vs-Move: detect overlap-without-nesting as conflict; record
	// strict containment into parent.
	for i, prim := range prims {
		mi, ok := prim.(Move)
		if !ok {
			continue
		}
		for _, j := range bySource[mi.Span.Path] {
			if i == j {
				continue
			}
			mj := prims[j].(Move)
			switch spanRelation(mi.Span, mj.Span) {
			case relEqual:
				return nil, &ConflictError{A: prims[i], B: prims[j], Reason: "two Moves share the exact same source span"}
			case relOverlapping:
				return nil, &ConflictError{A: prims[i], B: prims[j], Reason: "Move spans overlap without nesting"}
			case relContained:
				// mi is inside mj; mj is a candidate parent.
				updateInnermost(parent, prims, i, j)
			}
		}
	}

	// Non-Move vs Move: classify containment; detect overlap as conflict.
	for i, prim := range prims {
		if _, isMove := prim.(Move); isMove {
			continue
		}
		for _, j := range bySource[pathOf(prim)] {
			mv := prims[j].(Move)
			rel, err := relateToMove(prim, mv, len(files[mv.Span.Path]))
			if err != nil {
				return nil, &ConflictError{A: prim, B: prims[j], Reason: err.Error()}
			}
			if rel == relContained {
				updateInnermost(parent, prims, i, j)
			}
		}
	}

	return parent, nil
}

// updateInnermost records j as the containing Move of i if j is strictly
// smaller than any previously recorded containing Move.
func updateInnermost(parent []int, prims []Primitive, i, j int) {
	if parent[i] == -1 {
		parent[i] = j
		return
	}
	prev := prims[parent[i]].(Move).Span
	next := prims[j].(Move).Span
	if spanArea(next) < spanArea(prev) {
		parent[i] = j
	}
}

func spanArea(s Span) int { return s.End - s.Start }

type spanRel int

const (
	relInvalid spanRel = iota
	relDisjoint
	relEqual
	relContained // a inside b (strict)
	relContains  // b inside a (strict)
	relOverlapping
)

// spanRelation classifies the geometric relationship between two spans.
// Spans in different files are treated as disjoint.
func spanRelation(a, b Span) spanRel {
	if a.Path != b.Path {
		return relDisjoint
	}
	if a == b {
		return relEqual
	}
	if a.End <= b.Start || b.End <= a.Start {
		return relDisjoint
	}
	if a.Start >= b.Start && a.End <= b.End {
		return relContained
	}
	if b.Start >= a.Start && b.End <= a.End {
		return relContains
	}
	return relOverlapping
}

// movesWholeFile reports whether mv moves its entire source file. Such a
// Move also carries anchors at the end of the file, so that text
// appended to the file follows it.
func movesWholeFile(mv Move, fileLen int) bool {
	return mv.Span.Start == 0 && mv.Span.End == fileLen
}

// relateToMove classifies a non-Move primitive's relationship to a Move.
// Returns relContained if the primitive is carried; relDisjoint otherwise.
// Partial overlap returns an error message describing the conflict.
func relateToMove(prim Primitive, mv Move, fileLen int) (spanRel, error) {
	switch x := insertOf(prim).(type) {
	case Insert:
		if x.Anchor.Path != mv.Span.Path {
			return relDisjoint, nil
		}
		off := x.Anchor.Offset
		if off == -1 {
			off = fileLen
		}
		if off == fileLen && movesWholeFile(mv, fileLen) {
			return relContained, nil
		}
		if off < mv.Span.Start || off >= mv.Span.End || (off == mv.Span.Start && x.Side != SideAfter) {
			return relDisjoint, nil
		}
		return relContained, nil
	case Delete:
		return classifySpanIntoMove(x.Span, mv)
	case Replace:
		return classifySpanIntoMove(x.Span, mv)
	}
	return relDisjoint, nil
}

func classifySpanIntoMove(sp Span, mv Move) (spanRel, error) {
	switch spanRelation(sp, mv.Span) {
	case relDisjoint:
		return relDisjoint, nil
	case relContained, relEqual:
		return relContained, nil
	case relContains:
		return relInvalid, fmt.Errorf("Delete/Replace span fully contains a Move span")
	case relOverlapping:
		return relInvalid, fmt.Errorf("Delete/Replace span partially overlaps a Move span")
	}
	return relDisjoint, nil
}

// lowerMoves turns each Move into a Delete of its source and an Insert
// at its destination. A Move carries the edits inside its source,
// including the destinations of other Moves, so it is lowered after
// every Move it carries. Index -1 denotes the file.
func (p *Plan) lowerMoves(parent []int, files map[string][]byte, bySource map[string][]int) ([]Primitive, error) {
	prims := p.prims
	edits := make(map[int][]Primitive)
	pending := make(map[int][]pendingInsert)
	var moves []int
	for i, prim := range prims {
		if mv, ok := prim.(Move); ok {
			moves = append(moves, i)
			prim = Delete{Span: mv.Span, origin: mv.origin, callers: mv.callers}
		}
		edits[parent[i]] = append(edits[parent[i]], prim)
	}

	owner := make(map[int]int, len(moves))
	waiting := make(map[int]int, len(moves))
	for _, i := range moves {
		owner[i] = destOwner(prims, parent, bySource[prims[i].(Move).Dest.Path], i, files)
		for _, o := range [2]int{parent[i], owner[i]} {
			if o >= 0 {
				waiting[o]++
			}
		}
	}
	var ready []int
	for _, i := range moves {
		if waiting[i] == 0 {
			ready = append(ready, i)
		}
	}
	for len(ready) > 0 {
		i := ready[0]
		ready = ready[1:]
		for _, o := range [2]int{parent[i], owner[i]} {
			if o >= 0 {
				waiting[o]--
				if waiting[o] == 0 {
					ready = append(ready, o)
				}
			}
		}

		mv := prims[i].(Move)
		carried := append(edits[i], mergeMoveInserts(pending[i], files)...)
		for j, prim := range carried {
			switch x := prim.(type) {
			case Insert:
				x.Anchor.Offset -= mv.Span.Start
				carried[j] = x
			case Delete:
				x.Span.Start -= mv.Span.Start
				x.Span.End -= mv.Span.Start
				carried[j] = x
			case Replace:
				x.Span.Start -= mv.Span.Start
				x.Span.End -= mv.Span.Start
				carried[j] = x
			}
		}
		src := files[mv.Span.Path]
		out, err := p.applyToFile(src[mv.Span.Start:mv.Span.End], carried)
		if err != nil {
			return nil, err
		}

		dest := mv.Dest
		if dest.Offset == -1 {
			dest.Offset = len(files[dest.Path])
		}
		pending[owner[i]] = append(pending[owner[i]], pendingInsert{
			dest: dest, eof: mv.Dest.Offset == -1,
			keyword: mv.Options.GroupKeyword,
			content: out,
			origin:  mv.origin, callers: mv.callers, sourceSpan: mv.Span,
			render: mv.Options.GroupRender, order: mv.Options.Order,
		})
	}
	// A Move left waiting carries a destination of a Move that it is
	// itself carried by.
	for _, i := range moves {
		if waiting[i] > 0 && owner[i] >= 0 && waiting[owner[i]] > 0 {
			return nil, &ConflictError{A: prims[i], B: prims[owner[i]], Reason: "Moves carry each other's destinations"}
		}
	}
	return append(edits[-1], mergeMoveInserts(pending[-1], files)...), nil
}

// destOwner returns the innermost Move, other than i, whose source
// contains the destination of Move i, or -1. A destination at the start
// of a Move belongs to it only when that Move also carries the source
// of i; otherwise it stays in front, like an Insert with SideBefore.
// A destination at the end belongs to it only when it moves the whole
// file.
func destOwner(prims []Primitive, parent, moves []int, i int, files map[string][]byte) int {
	dest := prims[i].(Move).Dest
	if dest.Offset == -1 {
		dest.Offset = len(files[dest.Path])
	}
	best := -1
	for _, j := range moves {
		span := prims[j].(Move).Span
		if j == i || dest.Path != span.Path || dest.Offset < span.Start || dest.Offset > span.End {
			continue
		}
		atEOF := dest.Offset == span.End && movesWholeFile(prims[j].(Move), len(files[dest.Path]))
		if !atEOF && (dest.Offset == span.End || dest.Offset == span.Start && !isAncestor(parent, j, i)) {
			continue
		}
		if best < 0 || spanArea(span) < spanArea(prims[best].(Move).Span) {
			best = j
		}
	}
	return best
}

// isAncestor reports whether Move j contains primitive i.
func isAncestor(parent []int, j, i int) bool {
	for k := parent[i]; k >= 0; k = parent[k] {
		if k == j {
			return true
		}
	}
	return false
}

// mergeMoveInserts consolidates pending Move-destination Inserts into one
// Insert per anchor. Items sharing an anchor are sorted by source span;
// consecutive items with the same non-empty GroupKeyword are wrapped in
// one `keyword (…)` block, while items with empty GroupKeyword (or that
// transition between keywords) emit their content directly. This lets
// callers append multiple Moves to the same destination — including
// interleaved const/var/type sections — without an artificial conflict.
func mergeMoveInserts(pending []pendingInsert, files map[string][]byte) []Primitive {
	type anchorKey struct {
		path   string
		offset int
	}
	byAnchor := make(map[anchorKey][]pendingInsert)
	for _, mi := range pending {
		ak := anchorKey{mi.dest.Path, mi.dest.Offset}
		byAnchor[ak] = append(byAnchor[ak], mi)
	}

	// Stable order for anchor iteration.
	aks := make([]anchorKey, 0, len(byAnchor))
	for ak := range byAnchor {
		aks = append(aks, ak)
	}
	sort.SliceStable(aks, func(i, j int) bool {
		if aks[i].path != aks[j].path {
			return aks[i].path < aks[j].path
		}
		return aks[i].offset < aks[j].offset
	})

	var out []Primitive
	for _, ak := range aks {
		items := byAnchor[ak]
		// Within an anchor, sort by explicit Order first, then by source
		// span for deterministic output independent of Plan insertion order.
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].order != items[j].order {
				return items[i].order < items[j].order
			}
			return sourceLess(items[i].sourceSpan, items[j].sourceSpan)
		})

		var content []byte
		i := 0
		for i < len(items) {
			kw := items[i].keyword
			render := items[i].render
			j := i + 1
			for j < len(items) && items[j].keyword == kw {
				if render == nil {
					render = items[j].render
				}
				j++
			}
			switch {
			case render != nil:
				bodies := make([][]byte, 0, j-i)
				for k := i; k < j; k++ {
					bodies = append(bodies, items[k].content)
				}
				content = append(content, render(bodies)...)
			case kw == "":
				for k := i; k < j; k++ {
					content = append(content, items[k].content...)
				}
			default:
				content = append(content, kw...)
				content = append(content, " (\n"...)
				for k := i; k < j; k++ {
					content = append(content, items[k].content...)
				}
				content = append(content, ")\n"...)
			}
			i = j
		}

		// A Move to end-of-file lands after an Insert{SideBefore} at the
		// file's end instead of conflicting with it.
		side := SideBefore
		for _, it := range items {
			if it.eof {
				side = SideAfter
			}
		}
		// Moved text takes the destination's line endings. A file with
		// no line yet follows the first item's source.
		eol := lineEnding(files[ak.path], files[items[0].sourceSpan.Path])
		out = append(out, Insert{
			Anchor:    Anchor{Path: ak.path, Offset: ak.offset},
			Text:      convertLineEndings(string(content), eol),
			Side:      side,
			move:      true,
			bothSides: side == SideAfter && slices.ContainsFunc(items, func(it pendingInsert) bool { return !it.eof }),
			origin:    items[0].origin, callers: items[0].callers,
		})
	}
	return out
}

// sourceLess orders spans by (Path, Start, End) for stable deterministic
// merging.
func sourceLess(a, b Span) bool {
	if a.Path != b.Path {
		return a.Path < b.Path
	}
	if a.Start != b.Start {
		return a.Start < b.Start
	}
	return a.End < b.End
}

// lineEnding returns the line ending of the first file in order that
// has a line: "\r\n" or "\n". It defaults to "\n".
func lineEnding(files ...[]byte) string {
	for _, b := range files {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			if i > 0 && b[i-1] == '\r' {
				return "\r\n"
			}
			return "\n"
		}
	}
	return "\n"
}

// convertLineEndings rewrites every line ending in s to eol.
func convertLineEndings(s, eol string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if eol != "\n" {
		s = strings.ReplaceAll(s, "\n", eol)
	}
	return s
}

// pendingInsert represents a Move destination Insert awaiting group
// merging. sourceSpan is the Move's original source range; it is used
// to order merged content deterministically regardless of the order in
// which primitives were added to the Plan. render, when non-nil for at
// least one item in a same-keyword run, formats the group; otherwise
// the built-in fallback wraps in `keyword (\n…)\n` (or concatenates
// when keyword is empty).
type pendingInsert struct {
	dest       Anchor
	eof        bool
	keyword    string
	content    []byte
	origin     string
	callers    callers
	sourceSpan Span
	render     GroupRenderer
	order      int
}

// applyToFile applies a batch of Insert/Delete/Replace primitives targeting
// a single file.
func (p *Plan) applyToFile(src []byte, prims []Primitive) ([]byte, error) {
	var discarded []Delete
	resolved := make([]Primitive, 0, len(prims))
	for _, prim := range prims {
		if ins, ok := prim.(Insert); ok && ins.Anchor.Offset == -1 {
			ins.Anchor.Offset = len(src)
			prim = ins
		}
		if d, ok := prim.(Delete); ok && d.discard {
			discarded = append(discarded, d)
		}
		resolved = append(resolved, prim)
	}

	var lost error
	for _, d := range discarded {
		span := d.Span
		resolved = slices.DeleteFunc(resolved, func(prim Primitive) bool {
			if ins, ok := insertOf(prim).(Insert); ok {
				off := ins.Anchor.Offset
				inside := off < span.End && (off > span.Start || off == span.Start && ins.Side == SideAfter)
				if inside && ins.move && lost == nil {
					lost = &ConflictError{A: d, B: ins, Reason: "Discard range contains a Move destination"}
				}
				return inside
			}
			if x, ok := prim.(Delete); ok && x.discard && x.Span == span {
				return false
			}
			rel := spanRelation(*spanOf(prim), span)
			return rel == relContained || rel == relEqual
		})
	}
	if lost != nil {
		return nil, lost
	}
	if err := p.checkConflicts(resolved); err != nil {
		return nil, err
	}

	resolved = dedupePrimitives(resolved)

	sort.SliceStable(resolved, func(i, j int) bool {
		ki, kj := primSortKey(resolved[i]), primSortKey(resolved[j])
		if ki.offset != kj.offset {
			return ki.offset < kj.offset
		}
		if ki.kind != kj.kind {
			return ki.kind < kj.kind
		}
		if ki.length != kj.length {
			return ki.length > kj.length
		}
		return ki.side < kj.side
	})

	var out []byte
	pos := 0
	for _, prim := range resolved {
		switch x := prim.(type) {
		case Insert:
			if x.Anchor.Offset < pos {
				continue
			}
			out = append(out, src[pos:x.Anchor.Offset]...)
			pos = x.Anchor.Offset
			out = append(out, x.Text...)
		case Delete:
			if x.Span.Start < pos {
				continue
			}
			out = append(out, src[pos:x.Span.Start]...)
			pos = x.Span.End
		case Replace:
			if x.Span.Start < pos {
				continue
			}
			out = append(out, src[pos:x.Span.Start]...)
			out = append(out, x.Text...)
			pos = x.Span.End
		}
	}
	out = append(out, src[pos:]...)
	return out, nil
}

// sortKey is the comparison key used to order primitives within a file
// during application. Inserts at a boundary come before the
// Delete/Replace at the same boundary (kind Insert < kind Span), and
// Side=Before comes before Side=After at the same boundary. Spans
// sharing a Start are ordered longest first, so the walk keeps the
// enclosing span and drops the contained one regardless of insertion
// order.
type sortKey struct {
	offset int
	kind   int
	length int
	side   Side
}

func primSortKey(prim Primitive) sortKey {
	switch x := prim.(type) {
	case Insert:
		return sortKey{offset: x.Anchor.Offset, kind: 0, side: x.Side}
	case Delete:
		return sortKey{offset: x.Span.Start, kind: 1, length: spanArea(x.Span)}
	case Replace:
		if x.Span.Start == x.Span.End {
			// A zero-width Replace is an insertion; order it with the
			// Inserts so a span starting at the same offset cannot skip it.
			return sortKey{offset: x.Span.Start, kind: 0}
		}
		return sortKey{offset: x.Span.Start, kind: 1, length: spanArea(x.Span)}
	}
	return sortKey{}
}

func checkSpanBounds(kind string, sp Span, fileLen int, origin string) error {
	if sp.Start < 0 || sp.End < sp.Start || sp.End > fileLen {
		return fmt.Errorf("edit: %s span [%d,%d) out of range [0,%d] in %q (origin %q)",
			kind, sp.Start, sp.End, fileLen, sp.Path, origin)
	}
	return nil
}

// checkConflicts reports any pair of primitives whose coordinates
// overlap in a way not permitted by the composition rules. O(n²) in
// the number of primitives per file — acceptable for today's plan
// sizes; revisit if that changes.
func (p *Plan) checkConflicts(prims []Primitive) error {
	for i := range len(prims) {
		for j := i + 1; j < len(prims); j++ {
			if err := p.checkPair(prims[i], prims[j]); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkPair returns a *ConflictError if a and b can't coexist. Identical
// duplicates (same coordinates and payload) are not conflicts — they are
// silently deduplicated during application.
func (p *Plan) checkPair(a, b Primitive) error {
	// A zero-width Replace inserts its Text, so it follows the Insert
	// rules. applyToFile orders it before any Insert at the same offset.
	na, nb := insertOf(a), insertOf(b)
	sa, sb := spanOf(na), spanOf(nb)

	// Insert vs Insert.
	if sa == nil && sb == nil {
		ia := na.(Insert)
		ib := nb.(Insert)
		if ia.Anchor.Offset != ib.Anchor.Offset || (ia.Side != ib.Side && !ia.bothSides && !ib.bothSides) {
			return nil
		}
		if ia.Text == ib.Text {
			return nil
		}
		if ia.move || ib.move {
			return &ConflictError{A: a, B: b, Reason: "Insert at a Move destination has the Move's Side; use the other Side to order it around the moved text"}
		}
		return &ConflictError{A: a, B: b, Reason: "two Inserts at the same anchor and Side but different Text"}
	}

	// Insert vs span-carrying primitive.
	if sa == nil || sb == nil {
		var ins Insert
		var sp Span
		if sa == nil {
			ins = na.(Insert)
			sp = *sb
		} else {
			ins = nb.(Insert)
			sp = *sa
		}
		if ins.Anchor.Path != sp.Path {
			return nil
		}
		if ins.Anchor.Offset > sp.Start && ins.Anchor.Offset < sp.End {
			return &ConflictError{A: a, B: b, Reason: "Insert falls inside a Delete/Replace range"}
		}
		return nil
	}

	// Span vs span.
	if sa.Path != sb.Path {
		return nil
	}
	if sa.End <= sb.Start || sb.End <= sa.Start {
		return nil
	}
	if *sa == *sb {
		ra, aIsReplace := a.(Replace)
		rb, bIsReplace := b.(Replace)
		switch {
		case aIsReplace && bIsReplace:
			if ra.Text == rb.Text {
				return nil
			}
			return &ConflictError{A: a, B: b, Reason: "two Replaces on the same span with different Text"}
		case !aIsReplace && !bIsReplace:
			return nil
		default:
			return &ConflictError{A: a, B: b, Reason: "Delete and Replace on the same span"}
		}
	}
	if !p.RejectNestedEdits && ((sa.Start >= sb.Start && sa.End <= sb.End) ||
		(sb.Start >= sa.Start && sb.End <= sa.End)) {
		return nil
	}
	return &ConflictError{A: a, B: b, Reason: "overlapping spans"}
}

// insertOf returns a zero-width Replace as the equivalent Insert, with
// SideInvalid so it orders before Inserts at the same offset, and any
// other primitive unchanged.
func insertOf(prim Primitive) Primitive {
	r, ok := prim.(Replace)
	if !ok || r.Span.Start != r.Span.End {
		return prim
	}
	return Insert{
		Anchor: Anchor{Path: r.Span.Path, Offset: r.Span.Start},
		Text:   r.Text,
		origin: r.origin,
	}
}

// spanOf returns a pointer to the Span of a Delete or Replace, or nil
// when the primitive is an Insert or Move.
func spanOf(prim Primitive) *Span {
	switch x := prim.(type) {
	case Delete:
		sp := x.Span
		return &sp
	case Replace:
		sp := x.Span
		return &sp
	}
	return nil
}

// dedupePrimitives drops repeated primitives with identical coordinates
// and payload. Preserves the first occurrence in input order.
func dedupePrimitives(prims []Primitive) []Primitive {
	// A merged move to both end anchors already supplies matching
	// text on either side, regardless of primitive order.
	var mixed map[Anchor]string
	for _, prim := range prims {
		if i, ok := prim.(Insert); ok && i.bothSides {
			if mixed == nil {
				mixed = make(map[Anchor]string)
			}
			mixed[i.Anchor] = i.Text
		}
	}
	seen := make(map[string]bool, len(prims))
	out := make([]Primitive, 0, len(prims))
	for _, prim := range prims {
		if i, ok := prim.(Insert); ok && !i.bothSides {
			if text, found := mixed[i.Anchor]; found && text == i.Text {
				continue
			}
		}
		key := primDedupeKey(prim)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, prim)
	}
	return out
}

func primDedupeKey(prim Primitive) string {
	switch x := prim.(type) {
	case Insert:
		return fmt.Sprintf("I\x00%s\x00%d\x00%d\x00%s",
			x.Anchor.Path, x.Anchor.Offset, x.Side, x.Text)
	case Delete:
		return fmt.Sprintf("D\x00%s\x00%d\x00%d",
			x.Span.Path, x.Span.Start, x.Span.End)
	case Replace:
		return fmt.Sprintf("R\x00%s\x00%d\x00%d\x00%s",
			x.Span.Path, x.Span.Start, x.Span.End, x.Text)
	}
	return ""
}
