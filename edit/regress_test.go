package edit

import (
	"strings"
	"testing"
)

func TestApply_NestedSpansSameStart(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("0123456789ABC")}

	var p Plan
	p.Replace(Span{Path: "a.go", Start: 0, End: 4}, "X", "inner")
	p.Delete(Span{Path: "a.go", Start: 0, End: 10}, "outer")
	checkApply(t, &p, files, map[string]string{"a.go": "ABC"})

	var q Plan
	q.Delete(Span{Path: "a.go", Start: 0, End: 4}, "inner")
	q.Replace(Span{Path: "a.go", Start: 0, End: 10}, "Y", "outer")
	checkApply(t, &q, files, map[string]string{"a.go": "YABC"})
}

func TestApply_ZeroWidthReplaceAtDeleteStart(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("0123456789ABC")}
	var p Plan
	p.Delete(Span{Path: "a.go", Start: 5, End: 10}, "del")
	p.Replace(Span{Path: "a.go", Start: 5, End: 5}, "X", "ins")
	checkApply(t, &p, files, map[string]string{"a.go": "01234XABC"})
}

func TestApply_MovesToEOFAnchorAndExplicitEndMerge(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("AAABBB"),
		"b.go": []byte("xyz"),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 0, End: 3}, Anchor{Path: "b.go", Offset: -1}, MoveOptions{}, "m1")
	p.Move(Span{Path: "a.go", Start: 3, End: 6}, Anchor{Path: "b.go", Offset: 3}, MoveOptions{}, "m2")
	checkApply(t, &p, files, map[string]string{"a.go": "", "b.go": "xyzAAABBB"})

	var q Plan
	q.Move(Span{Path: "a.go", Start: 0, End: 3}, Anchor{Path: "new.go", Offset: -1}, MoveOptions{}, "m1")
	q.Move(Span{Path: "a.go", Start: 3, End: 6}, Anchor{Path: "new.go", Offset: 0}, MoveOptions{}, "m2")
	checkApply(t, &q, files, map[string]string{"a.go": "", "new.go": "AAABBB"})
}

func TestApply_MoveTakesDestinationLineEndings(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("foo\nbar\n"),
		"b.go": []byte("x\r\n"),
		"c.go": []byte("y\n"),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 0, End: 8}, Anchor{Path: "b.go", Offset: -1}, MoveOptions{}, "m")
	checkApply(t, &p, files, map[string]string{"a.go": "", "b.go": "x\r\nfoo\r\nbar\r\n", "c.go": "y\n"})

	files["a.go"] = []byte("foo\r\nbar\r\n")
	var q Plan
	q.Move(Span{Path: "a.go", Start: 0, End: 10}, Anchor{Path: "c.go", Offset: -1}, MoveOptions{}, "m")
	checkApply(t, &q, files, map[string]string{"a.go": "", "b.go": "x\r\n", "c.go": "y\nfoo\nbar\n"})
}

func TestApply_RejectInvalidSide(t *testing.T) {
	t.Parallel()
	var p Plan
	p.Insert(Anchor{"a", 0}, "x", SideInvalid, "i")
	checkApplyError(t, &p, map[string][]byte{"a": []byte("abc")})
}

func TestApply_DiscardRejectsMoveDestination(t *testing.T) {
	t.Parallel()
	var p Plan
	p.Move(Span{"a", 0, 2}, Anchor{"b", 3}, MoveOptions{}, "move")
	p.Discard(Span{"b", 1, 5}, "discard")
	checkApplyConflict(t, &p, map[string][]byte{"a": []byte("XY"), "b": []byte("abcdefg")})
}

func TestApply_DiscardDropsEqualSpanEdits(t *testing.T) {
	t.Parallel()
	var p Plan
	p.Discard(Span{"a", 1, 3}, "discard")
	p.Replace(Span{"a", 1, 3}, "X", "rename")
	p.Delete(Span{"a", 1, 3}, "delete")
	p.Discard(Span{"a", 1, 2}, "inner discard")
	checkApply(t, &p, map[string][]byte{"a": []byte("abcd")}, map[string]string{"a": "ad"})
}

func TestApply_MoveDestinationCollidesWithInsert(t *testing.T) {
	t.Parallel()
	files := map[string][]byte{"a": []byte("abcd")}

	var p Plan
	p.Move(Span{"a", 3, 4}, Anchor{"a", 0}, MoveOptions{}, "move")
	p.Insert(Anchor{"a", 0}, "!", SideBefore, "insert")
	checkApplyConflict(t, &p, files)
	_, err := p.Apply(files)
	if !strings.Contains(err.Error(), "Move destination") {
		t.Errorf("want a Move-specific reason, got %v", err)
	}

	var q Plan
	q.Move(Span{"a", 3, 4}, Anchor{"a", 0}, MoveOptions{}, "move")
	q.Insert(Anchor{"a", 0}, "!", SideAfter, "insert")
	checkApply(t, &q, files, map[string]string{"a": "d!abc"})
}

func TestApply_MoveIntoOtherMovedSpan(t *testing.T) {
	t.Parallel()
	files := map[string][]byte{"a": []byte("0abcd5xyz9")}

	var p Plan
	p.Move(Span{"a", 1, 5}, Anchor{"b", 0}, MoveOptions{}, "A")
	p.Move(Span{"a", 6, 9}, Anchor{"a", 3}, MoveOptions{}, "B")
	checkApply(t, &p, files, map[string]string{"a": "059", "b": "abxyzcd"})

	// The larger Move lands inside the smaller one.
	var q Plan
	q.Move(Span{"a", 1, 3}, Anchor{"b", 0}, MoveOptions{}, "A")
	q.Move(Span{"a", 5, 10}, Anchor{"a", 2}, MoveOptions{}, "B")
	checkApply(t, &q, files, map[string]string{"a": "0cd", "b": "a5xyz9b"})

	// A destination at the start of an unrelated Move stays behind.
	var r Plan
	r.Move(Span{"a", 1, 5}, Anchor{"b", 0}, MoveOptions{}, "A")
	r.Move(Span{"a", 6, 9}, Anchor{"a", 1}, MoveOptions{}, "B")
	checkApply(t, &r, files, map[string]string{"a": "0xyz59", "b": "abcd"})
}

func TestApply_MovesIntoEachOther(t *testing.T) {
	t.Parallel()
	var p Plan
	p.Move(Span{"a", 1, 5}, Anchor{"a", 7}, MoveOptions{}, "A")
	p.Move(Span{"a", 6, 9}, Anchor{"a", 3}, MoveOptions{}, "B")
	checkApplyConflict(t, &p, map[string][]byte{"a": []byte("0abcd5xyz9")})
}

func TestApply_WholeFileMoveCarriesEOF(t *testing.T) {
	t.Parallel()
	files := map[string][]byte{"a": []byte("abc"), "c": []byte("XY")}

	var p Plan
	p.Move(Span{"a", 0, 3}, Anchor{"b", -1}, MoveOptions{}, "file")
	p.Move(Span{"c", 0, 1}, Anchor{"a", -1}, MoveOptions{}, "decl")
	p.Insert(Anchor{"a", 3}, "!", SideBefore, "eof")
	checkApply(t, &p, files, map[string]string{"a": "", "b": "abc!X", "c": "Y"})

	// A Move that does not cover the whole file leaves its end behind.
	var q Plan
	q.Move(Span{"a", 1, 3}, Anchor{"b", -1}, MoveOptions{}, "tail")
	q.Insert(Anchor{"a", 3}, "!", SideBefore, "eof")
	checkApply(t, &q, files, map[string]string{"a": "a!", "b": "bc"})
}
