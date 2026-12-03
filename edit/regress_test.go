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
