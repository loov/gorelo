package edit

import "testing"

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

func TestApply_MoveOptionsCRLF(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("\r\n\r\nfoo\r\nbar")}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 0, End: 12}, Anchor{Path: "b.go", Offset: 0},
		MoveOptions{TrimLeadingBlank: true, AppendNewline: true}, "m")
	checkApply(t, &p, files, map[string]string{"a.go": "", "b.go": "foo\r\nbar\r\n"})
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

func TestDedent_CommonPrefix(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ in, want string }{
		{"\tA\n    B\n", "\tA\n    B\n"},
		{"\t\tA\n\t B\n", "\tA\n B\n"},
		{"  A\n\n    B\n", "A\n\n  B\n"},
		{"\tA\r\n\t\tB\r\n", "A\r\n\tB\r\n"},
	} {
		if got := dedent(tc.in); got != tc.want {
			t.Errorf("dedent(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
