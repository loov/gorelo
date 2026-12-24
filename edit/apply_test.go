package edit

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// checkApply applies p against files under every ordering of p's
// primitives and asserts every permutation produces the same output.
// For each listed path in want, the post-Apply content must match
// exactly; paths not listed in want are not inspected.
//
// Order-independence is a design invariant of the package; this helper
// enforces it. For len(prims) ≤ 8 every permutation (up to 40320) is
// exercised; larger plans fall back to a fixed-seed sample of 2000
// shuffled orderings.
func checkApply(t *testing.T, p *Plan, files map[string][]byte, want map[string]string) {
	t.Helper()
	runAllOrders(t, p, files, func(got map[string][]byte, err error, label string) {
		if err != nil {
			t.Fatalf("%s: Apply error: %v", label, err)
		}
		for path, w := range want {
			if _, ok := got[path]; !ok {
				t.Fatalf("%s: missing file %q", label, path)
			}
			if string(got[path]) != w {
				t.Fatalf("%s file %q:\n  got  %q\n  want %q", label, path, got[path], w)
			}
		}
	})
}

// checkApplyConflict asserts that every ordering of p's primitives
// returns a *ConflictError from Apply.
func checkApplyConflict(t *testing.T, p *Plan, files map[string][]byte) {
	t.Helper()
	runAllOrders(t, p, files, func(_ map[string][]byte, err error, label string) {
		if _, ok := errors.AsType[*ConflictError](err); !ok {
			t.Fatalf("%s: want *ConflictError, got %v", label, err)
		}
	})
}

// checkApplyError asserts that every ordering of p's primitives returns
// a non-nil error that is not a *ConflictError (e.g., a bounds error).
func checkApplyError(t *testing.T, p *Plan, files map[string][]byte) {
	t.Helper()
	runAllOrders(t, p, files, func(_ map[string][]byte, err error, label string) {
		if err == nil {
			t.Fatalf("%s: want error, got nil", label)
		}
		if _, ok := errors.AsType[*ConflictError](err); ok {
			t.Fatalf("%s: want plain error, got *ConflictError: %v", label, err)
		}
	})
}

func runAllOrders(t *testing.T, p *Plan, files map[string][]byte, fn func(got map[string][]byte, err error, label string)) {
	t.Helper()
	prims := p.Primitives()
	if len(prims) <= 8 {
		n := 0
		permute(prims, func(perm []Primitive) {
			n++
			label := fmt.Sprintf("perm %d order %v", n, originsOf(perm))
			pp := *p
			pp.prims = perm
			got, err := pp.Apply(files)
			fn(got, err, label)
		})
		return
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	for k := range 2000 {
		perm := append([]Primitive(nil), prims...)
		rnd.Shuffle(len(perm), func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })
		label := fmt.Sprintf("sample %d order %v", k+1, originsOf(perm))
		pp := *p
		pp.prims = perm
		got, err := pp.Apply(files)
		fn(got, err, label)
	}
}

// permute calls fn for every permutation of items. An empty input
// results in a single call with an empty slice. Items are shuffled in
// place via Heap's algorithm; fn must not retain the slice across
// calls.
func permute(items []Primitive, fn func([]Primitive)) {
	work := make([]Primitive, len(items))
	copy(work, items)
	if len(work) == 0 {
		fn(work)
		return
	}
	permuteHelp(work, len(work), fn)
}

func permuteHelp(a []Primitive, k int, fn func([]Primitive)) {
	if k == 1 {
		fn(a)
		return
	}
	for i := range k {
		permuteHelp(a, k-1, fn)
		if k%2 == 0 {
			a[i], a[k-1] = a[k-1], a[i]
		} else {
			a[0], a[k-1] = a[k-1], a[0]
		}
	}
}

func originsOf(prims []Primitive) []string {
	out := make([]string, len(prims))
	for i, p := range prims {
		out[i] = p.Origin()
	}
	return out
}

// TestPermute verifies the Heap's algorithm implementation: for N items
// it must invoke the callback exactly N! times with every distinct
// ordering; zero items must still invoke once with an empty slice.
func TestPermute(t *testing.T) {
	t.Parallel()

	t.Run("four", func(t *testing.T) {
		items := []Primitive{
			Insert{origin: "a"},
			Insert{origin: "b"},
			Insert{origin: "c"},
			Insert{origin: "d"},
		}
		count := 0
		seen := map[string]bool{}
		permute(items, func(a []Primitive) {
			count++
			seen[strings.Join(originsOf(a), ",")] = true
		})
		if count != 24 || len(seen) != 24 {
			t.Errorf("count=%d unique=%d want 24/24", count, len(seen))
		}
	})
	t.Run("empty", func(t *testing.T) {
		count := 0
		permute(nil, func(a []Primitive) {
			count++
			if len(a) != 0 {
				t.Errorf("want empty slice, got %v", a)
			}
		})
		if count != 1 {
			t.Errorf("count=%d want 1", count)
		}
	})
}

func TestApply_EmptyPlan(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("hello")}
	var p Plan
	checkApply(t, &p, files, map[string]string{"a.go": "hello"})
}

func TestApply_Insert(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("hello")}
	var p Plan
	p.Insert(Anchor{Path: "a.go", Offset: 5}, " world", SideBefore, "greet")
	checkApply(t, &p, files, map[string]string{"a.go": "hello world"})
}

func TestApply_InsertAtStart(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("hello")}
	var p Plan
	p.Insert(Anchor{Path: "a.go", Offset: 0}, "> ", SideBefore, "prefix")
	checkApply(t, &p, files, map[string]string{"a.go": "> hello"})
}

func TestApply_InsertAtEndOfFileAnchor(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("hello")}
	var p Plan
	p.Insert(Anchor{Path: "a.go", Offset: -1}, " world", SideBefore, "eof")
	checkApply(t, &p, files, map[string]string{"a.go": "hello world"})
}

func TestApply_Delete(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("hello, world")}
	var p Plan
	p.Delete(Span{Path: "a.go", Start: 5, End: 7}, "comma")
	checkApply(t, &p, files, map[string]string{"a.go": "helloworld"})
}

func TestApply_Replace(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("hello, world")}
	var p Plan
	p.Replace(Span{Path: "a.go", Start: 7, End: 12}, "Go", "rename")
	checkApply(t, &p, files, map[string]string{"a.go": "hello, Go"})
}

func TestApply_MultipleDisjointEdits(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("0123456789")}
	var p Plan
	p.Replace(Span{Path: "a.go", Start: 0, End: 2}, "AA", "a")
	p.Delete(Span{Path: "a.go", Start: 4, End: 6}, "b")
	p.Insert(Anchor{Path: "a.go", Offset: 8}, "X", SideBefore, "c")
	checkApply(t, &p, files, map[string]string{"a.go": "AA2367X89"})
}

func TestApply_TwoInsertsSameAnchorDifferentSide(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("AB")}
	var p Plan
	p.Insert(Anchor{Path: "a.go", Offset: 1}, ">", SideBefore, "before")
	p.Insert(Anchor{Path: "a.go", Offset: 1}, "<", SideAfter, "after")
	checkApply(t, &p, files, map[string]string{"a.go": "A><B"})
}

func TestApply_InsertAtDeleteStart(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("AxxB")}
	var p Plan
	p.Delete(Span{Path: "a.go", Start: 1, End: 3}, "d")
	p.Insert(Anchor{Path: "a.go", Offset: 1}, "Y", SideBefore, "i")
	checkApply(t, &p, files, map[string]string{"a.go": "AYB"})
}

func TestApply_InsertAtDeleteEnd(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("AxxB")}
	var p Plan
	p.Delete(Span{Path: "a.go", Start: 1, End: 3}, "d")
	p.Insert(Anchor{Path: "a.go", Offset: 3}, "Y", SideAfter, "i")
	checkApply(t, &p, files, map[string]string{"a.go": "AYB"})
}

func TestApply_MultipleFiles(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("hello"),
		"b.go": []byte("world"),
	}
	var p Plan
	p.Replace(Span{Path: "a.go", Start: 0, End: 5}, "HI", "ra")
	p.Replace(Span{Path: "b.go", Start: 0, End: 5}, "THERE", "rb")
	checkApply(t, &p, files, map[string]string{
		"a.go": "HI",
		"b.go": "THERE",
	})
}

func TestApply_IdenticalReplaceDeduped(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("AxxB")}
	var p Plan
	p.Replace(Span{Path: "a.go", Start: 1, End: 3}, "YY", "one")
	p.Replace(Span{Path: "a.go", Start: 1, End: 3}, "YY", "two")
	checkApply(t, &p, files, map[string]string{"a.go": "AYYB"})
}

func TestApply_IdenticalDeleteDeduped(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("AxxB")}
	var p Plan
	p.Delete(Span{Path: "a.go", Start: 1, End: 3}, "one")
	p.Delete(Span{Path: "a.go", Start: 1, End: 3}, "two")
	checkApply(t, &p, files, map[string]string{"a.go": "AB"})
}

func TestApply_IdenticalInsertDeduped(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("AB")}
	var p Plan
	p.Insert(Anchor{Path: "a.go", Offset: 1}, "X", SideBefore, "one")
	p.Insert(Anchor{Path: "a.go", Offset: 1}, "X", SideBefore, "two")
	checkApply(t, &p, files, map[string]string{"a.go": "AXB"})
}

func TestApply_ConflictOverlappingReplace(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("abcdef")}
	var p Plan
	p.Replace(Span{Path: "a.go", Start: 1, End: 4}, "XX", "a")
	p.Replace(Span{Path: "a.go", Start: 2, End: 5}, "YY", "b")
	checkApplyConflict(t, &p, files)
}

func TestApply_ConflictSameSpanDifferentReplace(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("abcdef")}
	var p Plan
	p.Replace(Span{Path: "a.go", Start: 1, End: 4}, "XX", "a")
	p.Replace(Span{Path: "a.go", Start: 1, End: 4}, "YY", "b")
	checkApplyConflict(t, &p, files)
}

func TestApply_ConflictDeleteAndReplaceSameSpan(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("abcdef")}
	var p Plan
	p.Delete(Span{Path: "a.go", Start: 1, End: 4}, "d")
	p.Replace(Span{Path: "a.go", Start: 1, End: 4}, "Y", "r")
	checkApplyConflict(t, &p, files)
}

func TestApply_ConflictInsertInsideDelete(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("abcdef")}
	var p Plan
	p.Delete(Span{Path: "a.go", Start: 1, End: 4}, "d")
	p.Insert(Anchor{Path: "a.go", Offset: 2}, "X", SideBefore, "i")
	checkApplyConflict(t, &p, files)
}

func TestApply_ConflictTwoInsertsSameAnchorSameSideDifferentText(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("AB")}
	var p Plan
	p.Insert(Anchor{Path: "a.go", Offset: 1}, "X", SideBefore, "one")
	p.Insert(Anchor{Path: "a.go", Offset: 1}, "Y", SideBefore, "two")
	checkApplyConflict(t, &p, files)
}

func TestApply_OutOfBoundsDelete(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("hi")}
	var p Plan
	p.Delete(Span{Path: "a.go", Start: 0, End: 10}, "d")
	checkApplyError(t, &p, files)
}

func TestApply_MoveSameFile(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("Hello, world")}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 0, End: 5}, Anchor{Path: "a.go", Offset: 12}, MoveOptions{}, "m")
	checkApply(t, &p, files, map[string]string{"a.go": ", worldHello"})
}

func TestApply_MoveToOtherFile(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("Hello, world"),
		"b.go": []byte("<>"),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 0, End: 5}, Anchor{Path: "b.go", Offset: 1}, MoveOptions{}, "m")
	checkApply(t, &p, files, map[string]string{
		"a.go": ", world",
		"b.go": "<Hello>",
	})
}

func TestApply_MoveToNewFile(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("Hello, world")}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 0, End: 5}, Anchor{Path: "new.go", Offset: 0}, MoveOptions{}, "m")
	checkApply(t, &p, files, map[string]string{
		"a.go":   ", world",
		"new.go": "Hello",
	})
}

func TestApply_MoveToEndOfFile(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("ABCDE"),
		"b.go": []byte("xyz"),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 1, End: 3}, Anchor{Path: "b.go", Offset: -1}, MoveOptions{}, "m")
	checkApply(t, &p, files, map[string]string{
		"a.go": "ADE",
		"b.go": "xyzBC",
	})
}

func TestApply_MoveCarriesReplace(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("prefix[Foo bar]suffix"),
		"b.go": []byte(""),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 6, End: 15}, Anchor{Path: "b.go", Offset: 0}, MoveOptions{}, "m")
	p.Replace(Span{Path: "a.go", Start: 7, End: 10}, "Baz", "r")
	checkApply(t, &p, files, map[string]string{
		"a.go": "prefixsuffix",
		"b.go": "[Baz bar]",
	})
}

func TestApply_MoveCarriesInsert(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("prefix[x]suffix"),
		"b.go": []byte(""),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 6, End: 9}, Anchor{Path: "b.go", Offset: 0}, MoveOptions{}, "m")
	p.Insert(Anchor{Path: "a.go", Offset: 7}, "INS", SideBefore, "i")
	checkApply(t, &p, files, map[string]string{
		"a.go": "prefixsuffix",
		"b.go": "[INSx]",
	})
}

func TestApply_MoveCarriesDelete(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("prefix[AB]suffix"),
		"b.go": []byte(""),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 6, End: 10}, Anchor{Path: "b.go", Offset: 0}, MoveOptions{}, "m")
	p.Delete(Span{Path: "a.go", Start: 7, End: 8}, "d")
	checkApply(t, &p, files, map[string]string{
		"a.go": "prefixsuffix",
		"b.go": "[B]",
	})
}

func TestApply_NestedMoves(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("prefix[ABXYZCD]suffix"),
		"b.go": []byte(""),
		"c.go": []byte(""),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 6, End: 15}, Anchor{Path: "b.go", Offset: 0}, MoveOptions{}, "outer")
	p.Move(Span{Path: "a.go", Start: 9, End: 12}, Anchor{Path: "c.go", Offset: 0}, MoveOptions{}, "inner")
	checkApply(t, &p, files, map[string]string{
		"a.go": "prefixsuffix",
		"b.go": "[ABCD]",
		"c.go": "XYZ",
	})
}

func TestApply_MoveGroupKeywordMerges(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("<Foo\nBar\n>"),
		"b.go": []byte(""),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 1, End: 5}, Anchor{Path: "b.go", Offset: 0}, MoveOptions{GroupKeyword: "const"}, "m1")
	p.Move(Span{Path: "a.go", Start: 5, End: 9}, Anchor{Path: "b.go", Offset: 0}, MoveOptions{GroupKeyword: "const"}, "m2")
	checkApply(t, &p, files, map[string]string{
		"a.go": "<>",
		"b.go": "const (\nFoo\nBar\n)\n",
	})
}

func TestApply_MoveGroupRenderer(t *testing.T) {
	t.Parallel()

	// Custom renderer wraps a same-keyword group as `kw {[items]}` with
	// each item indented by two spaces. Demonstrates the renderer
	// extension point that lets callers control block formatting
	// without baking syntax knowledge into the edit package.
	render := func(items [][]byte) []byte {
		var b []byte
		b = append(b, []byte("set {\n")...)
		for _, item := range items {
			b = append(b, []byte("  ")...)
			b = append(b, item...)
			b = append(b, '\n')
		}
		b = append(b, '}', '\n')
		return b
	}
	files := map[string][]byte{
		"a.go": []byte("<Foo Bar>"),
		"b.go": []byte(""),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 1, End: 4}, Anchor{Path: "b.go", Offset: 0},
		MoveOptions{GroupKeyword: "set", GroupRender: render}, "m1")
	p.Move(Span{Path: "a.go", Start: 5, End: 8}, Anchor{Path: "b.go", Offset: 0},
		MoveOptions{GroupKeyword: "set", GroupRender: render}, "m2")
	checkApply(t, &p, files, map[string]string{
		"a.go": "< >",
		"b.go": "set {\n  Foo\n  Bar\n}\n",
	})
}

func TestApply_MoveGroupKeywordMixedAtSameAnchor(t *testing.T) {
	t.Parallel()

	// Two Moves to the same destination anchor with different keywords
	// emit two separate `keyword (…)` blocks in source-span order. This
	// supports interleaved const/var/type sections at one anchor.
	files := map[string][]byte{
		"a.go": []byte("<Foo\nBar\n>"),
		"b.go": []byte(""),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 1, End: 5}, Anchor{Path: "b.go", Offset: 0},
		MoveOptions{GroupKeyword: "const"}, "m1")
	p.Move(Span{Path: "a.go", Start: 5, End: 9}, Anchor{Path: "b.go", Offset: 0},
		MoveOptions{GroupKeyword: "var"}, "m2")
	checkApply(t, &p, files, map[string]string{
		"a.go": "<>",
		"b.go": "const (\nFoo\n)\nvar (\nBar\n)\n",
	})
}

func TestApply_MoveOverlapConflict(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("0123456789")}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 1, End: 5}, Anchor{Path: "a.go", Offset: 10}, MoveOptions{}, "m1")
	p.Move(Span{Path: "a.go", Start: 3, End: 8}, Anchor{Path: "a.go", Offset: 10}, MoveOptions{}, "m2")
	checkApplyConflict(t, &p, files)
}

func TestApply_MoveEqualSpanConflict(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("0123456789")}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 1, End: 5}, Anchor{Path: "a.go", Offset: 10}, MoveOptions{}, "m1")
	p.Move(Span{Path: "a.go", Start: 1, End: 5}, Anchor{Path: "b.go", Offset: 0}, MoveOptions{}, "m2")
	checkApplyConflict(t, &p, files)
}

func TestApply_StressMoveRenameDetach(t *testing.T) {
	t.Parallel()

	// Simultaneous composition of four operations on the same method:
	//   1. Move the type decl to a new file
	//   2. Rename the type (Server → Host) inside the moved type decl
	//   3. Rename the method (Handle → Serve)
	//   4. Detach the method (receiver → first parameter, qualified as *Host)
	//   5. Move the method to the same new file
	//
	// Offsets are computed explicitly; comments show the span each primitive
	// targets in the input.
	input := "package src\n" + // [0, 12)
		"type Server struct{ x int }\n" + // [12, 40)
		"func (s *Server) Handle(n int) error { return nil }\n" // [40, 92)

	files := map[string][]byte{
		"a.go": []byte(input),
		"b.go": []byte(""),
	}

	const (
		typeDeclStart = 12
		typeDeclEnd   = 40
		typeNameStart = 17 // "Server" inside the type decl
		typeNameEnd   = 23

		funcDeclStart = 40
		funcDeclEnd   = 92
		recvStart     = 45 // "(s *Server) " — paren through trailing space
		recvEnd       = 57
		methodStart   = 57 // "Handle"
		methodEnd     = 63
		paramInsertAt = 64 // position of 'n' in "(n int)"
	)

	var p Plan

	// Outer Move #1: type decl → b.go:0
	p.Move(Span{Path: "a.go", Start: typeDeclStart, End: typeDeclEnd},
		Anchor{Path: "b.go", Offset: 0}, MoveOptions{}, "move-type")
	// Carried: Server → Host inside the type decl.
	p.Replace(Span{Path: "a.go", Start: typeNameStart, End: typeNameEnd},
		"Host", "rename-type")

	// Outer Move #2: func decl → b.go:0 (merges with Move #1 at same anchor
	// with matching empty GroupKeyword; realized bytes concatenate in plan
	// order).
	p.Move(Span{Path: "a.go", Start: funcDeclStart, End: funcDeclEnd},
		Anchor{Path: "b.go", Offset: 0}, MoveOptions{}, "move-func")
	// Carried: delete "(s *Server) " — the whole receiver + paren + trailing space.
	p.Delete(Span{Path: "a.go", Start: recvStart, End: recvEnd}, "detach-strip-recv")
	// Carried: rename Handle → Serve.
	p.Replace(Span{Path: "a.go", Start: methodStart, End: methodEnd},
		"Serve", "rename-method")
	// Carried: insert the renamed receiver as first parameter.
	p.Insert(Anchor{Path: "a.go", Offset: paramInsertAt},
		"s *Host, ", SideBefore, "detach-add-recv-param")

	wantA := "package src\n"
	wantB := "type Host struct{ x int }\n" +
		"func Serve(s *Host, n int) error { return nil }\n"

	checkApply(t, &p, files, map[string]string{
		"a.go": wantA,
		"b.go": wantB,
	})
}

func TestApply_DetachMethodExample(t *testing.T) {
	t.Parallel()

	// The user's driving example:
	//   func (server *Server) ServeHTTP(w int) {}
	// ↓ four primitives ↓
	//   func ServeHTTP(server *Server, w int) {}
	src := "func (server *Server) ServeHTTP(w int) {}"
	files := map[string][]byte{"a.go": []byte(src)}

	var p Plan
	// 1. Move "server *Server" (bytes [6, 20)) to just after '(' of ServeHTTP (offset 32).
	p.Move(Span{Path: "a.go", Start: 6, End: 20}, Anchor{Path: "a.go", Offset: 32}, MoveOptions{}, "detach-recv")
	// 2. Insert ", " right after the Move's destination (Side=After so it follows the Move's Before-Insert).
	p.Insert(Anchor{Path: "a.go", Offset: 32}, ", ", SideAfter, "detach-sep")
	// 3. Delete " (" preceding the receiver (bytes [4, 6)).
	p.Delete(Span{Path: "a.go", Start: 4, End: 6}, "detach-openparen")
	// 4. Delete ")" after the receiver (byte [20, 21)).
	p.Delete(Span{Path: "a.go", Start: 20, End: 21}, "detach-closeparen")

	want := "func ServeHTTP(server *Server, w int) {}"
	checkApply(t, &p, files, map[string]string{"a.go": want})
}

func TestApply_CreateNewFileAndMoveFuncsIn(t *testing.T) {
	t.Parallel()

	// Move the two funcs from src/a.go into a brand-new dst/b.go, inserting
	// a fresh "package dst" header. The header is added by an Insert whose
	// anchor falls strictly inside the first Move's span, so it is carried
	// with the moved bytes into the new file rather than landing in the
	// source. SideAfter makes the Insert at the Move's start travel with it.
	//
	// Demonstrates:
	//   - creating a destination file absent from the input
	//   - a carried Insert that seeds the destination's package header
	//   - two Moves merging at a shared destination anchor, ordered by
	//     source span for deterministic output under any primitive ordering
	src := "package src\n\nfunc Alpha() int { return 1 }\n\nfunc Beta() int { return 2 }\n"
	files := map[string][]byte{"src/a.go": []byte(src)}

	const (
		alphaStart = 13
		alphaEnd   = 43
		fileEnd    = 73
	)

	var p Plan
	// Carried Insert: the new package header for dst/b.go.
	p.Insert(Anchor{Path: "src/a.go", Offset: alphaStart},
		"package dst\n\n", SideAfter, "insert-header")

	// Move #1: Alpha's decl, carrying the inserted header.
	p.Move(Span{Path: "src/a.go", Start: alphaStart, End: alphaEnd},
		Anchor{Path: "dst/b.go", Offset: 0}, MoveOptions{}, "move-alpha")

	// Move #2: Beta's decl with its preceding blank, preserving canonical
	// spacing between the two funcs in the output.
	p.Move(Span{Path: "src/a.go", Start: alphaEnd, End: fileEnd},
		Anchor{Path: "dst/b.go", Offset: 0}, MoveOptions{}, "move-beta")

	wantSrc := "package src\n\n"
	wantDst := "package dst\n\n" +
		"func Alpha() int { return 1 }\n\n" +
		"func Beta() int { return 2 }\n"

	checkApply(t, &p, files, map[string]string{
		"src/a.go": wantSrc,
		"dst/b.go": wantDst,
	})
}

func TestApply_UnknownFileTreatedAsEmpty(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{}
	var p Plan
	p.Insert(Anchor{Path: "new.go", Offset: 0}, "hello", SideBefore, "seed")
	checkApply(t, &p, files, map[string]string{"new.go": "hello"})
}

func TestApply_NoOpOnUnknownFileCreatesNothing(t *testing.T) {
	t.Parallel()

	var p Plan
	p.Delete(Span{Path: "missing.go", Start: 0, End: 0}, "noop")
	got, err := p.Apply(map[string][]byte{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["missing.go"]; ok {
		t.Errorf("Apply returned an entry for missing.go: %q", got)
	}
}

func TestApply_DecomposedDetachRenameAtCallSite(t *testing.T) {
	t.Parallel()

	// Decomposed detach+rename at a call site: three independent edits
	// targeting non-overlapping regions compose without coordination.
	//
	//   Input:  "recv.Method(arg)"
	//   Want:   "Func(recv, arg)"
	//
	// The three regions:
	//   [0,5)  qualifier  "recv." → deleted
	//   [5,11) ident      "Method" → "Func" (rename)
	//   [12,12) structural insert "recv, " after '('
	src := "recv.Method(arg)"
	files := map[string][]byte{"a.go": []byte(src)}

	var p Plan
	p.Delete(Span{Path: "a.go", Start: 0, End: 5}, "detach-strip-recv")
	p.Replace(Span{Path: "a.go", Start: 5, End: 11}, "Func", "rename")
	p.Insert(Anchor{Path: "a.go", Offset: 12}, "recv, ", SideBefore, "detach-insert-recv-arg")

	checkApply(t, &p, files, map[string]string{"a.go": "Func(recv, arg)"})
}

func TestApply_DecomposedDetachCrossPkgRenameAtCallSite(t *testing.T) {
	t.Parallel()

	// Decomposed detach + cross-package qualifier + rename at a call site.
	// The qualifier region changes from "recv." to "pkg.", the ident region
	// is renamed, and the receiver is inserted as an argument.
	//
	//   Input:  "recv.Method(arg)"
	//   Want:   "pkg.Func(recv, arg)"
	//
	// Three non-overlapping regions:
	//   [0,5)    qualifier  "recv." → "pkg." (replace)
	//   [5,11)   ident      "Method" → "Func" (rename)
	//   (12,12)  structural insert "recv, " after '('
	src := "recv.Method(arg)"
	files := map[string][]byte{"a.go": []byte(src)}

	var p Plan
	p.Replace(Span{Path: "a.go", Start: 0, End: 5}, "pkg.", "qualifier-change")
	p.Replace(Span{Path: "a.go", Start: 5, End: 11}, "Func", "rename")
	p.Insert(Anchor{Path: "a.go", Offset: 12}, "recv, ", SideBefore, "detach-insert-recv-arg")

	checkApply(t, &p, files, map[string]string{"a.go": "pkg.Func(recv, arg)"})
}

func TestApply_DecomposedQualifierInsertAndRename(t *testing.T) {
	t.Parallel()

	// Decomposed cross-package qualifier addition + rename for a bare
	// (unqualified) reference. The qualifier insert lands just before the
	// ident's Replace, so both must compose at the same offset.
	//
	//   Input:  "Foo(x)"
	//   Want:   "newpkg.Bar(x)"
	//
	// Two edits at the ident boundary:
	//   (0,0) insert "newpkg." before ident
	//   [0,3) replace "Foo" → "Bar"
	src := "Foo(x)"
	files := map[string][]byte{"a.go": []byte(src)}

	var p Plan
	p.Insert(Anchor{Path: "a.go", Offset: 0}, "newpkg.", SideBefore, "qualifier-add")
	p.Replace(Span{Path: "a.go", Start: 0, End: 3}, "Bar", "rename")

	checkApply(t, &p, files, map[string]string{"a.go": "newpkg.Bar(x)"})
}

func TestApply_DecomposedQualifierStripAndRename(t *testing.T) {
	t.Parallel()

	// Decomposed qualifier removal + rename: a qualified reference
	// becoming local in the target package.
	//
	//   Input:  "pkg.Foo(x)"
	//   Want:   "Bar(x)"
	//
	//   [0,4) qualifier "pkg." → deleted
	//   [4,7) ident     "Foo" → "Bar"
	src := "pkg.Foo(x)"
	files := map[string][]byte{"a.go": []byte(src)}

	var p Plan
	p.Delete(Span{Path: "a.go", Start: 0, End: 4}, "qualifier-strip")
	p.Replace(Span{Path: "a.go", Start: 4, End: 7}, "Bar", "rename")

	checkApply(t, &p, files, map[string]string{"a.go": "Bar(x)"})
}

func TestApply_DoesNotMutateInput(t *testing.T) {
	t.Parallel()

	orig := []byte("hello")
	files := map[string][]byte{"a.go": orig}
	var p Plan
	p.Replace(Span{Path: "a.go", Start: 0, End: 5}, "HI", "r")
	checkApply(t, &p, files, map[string]string{"a.go": "HI"})
	if string(orig) != "hello" {
		t.Errorf("input slice mutated: %q", orig)
	}
}

func TestApply_ConflictZeroWidthReplaceInsideDelete(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("abcdefghij")}
	var p Plan
	p.Delete(Span{Path: "a.go", Start: 2, End: 8}, "d")
	p.Replace(Span{Path: "a.go", Start: 5, End: 5}, "X", "r")
	checkApplyConflict(t, &p, files)
}

func TestApply_ConflictTwoZeroWidthReplacesSameOffset(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{"a.go": []byte("AB")}
	var p Plan
	p.Replace(Span{Path: "a.go", Start: 1, End: 1}, "X", "one")
	p.Replace(Span{Path: "a.go", Start: 1, End: 1}, "Y", "two")
	checkApplyConflict(t, &p, files)
}

func TestApply_MoveToEndOfFileAfterInsertAtEnd(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{
		"a.go": []byte("ABCDE"),
		"b.go": []byte("xyz"),
	}
	var p Plan
	p.Move(Span{Path: "a.go", Start: 1, End: 3}, Anchor{Path: "b.go", Offset: -1}, MoveOptions{}, "m")
	p.Insert(Anchor{Path: "b.go", Offset: 3}, "!", SideBefore, "i")
	checkApply(t, &p, files, map[string]string{
		"a.go": "ADE",
		"b.go": "xyz!BC",
	})
}

func TestApply_MoveWithinMovedSpan(t *testing.T) {
	t.Parallel()
	var p Plan
	p.Move(Span{"a", 1, 5}, Anchor{"b", 0}, MoveOptions{}, "outer")
	p.Move(Span{"a", 3, 4}, Anchor{"a", 1}, MoveOptions{}, "inner")
	p.Replace(Span{"a", 3, 4}, "y", "rename")
	p.Insert(Anchor{"a", 3}, "pkg.", SideAfter, "qualify")
	checkApply(t, &p, map[string][]byte{"a": []byte("[F(x)]")}, map[string]string{"a": "[]", "b": "pkg.yF()"})
}

func TestApply_RejectDiscardedRename(t *testing.T) {
	t.Parallel()
	p := Plan{RejectNestedEdits: true}
	p.Delete(Span{"a", 0, 3}, "remove argument")
	p.Replace(Span{"a", 0, 1}, "y", "rename")
	checkApplyConflict(t, &p, map[string][]byte{"a": []byte("x, n")})
}

func TestApply_DiscardMethodExpressionType(t *testing.T) {
	t.Parallel()
	p := Plan{RejectNestedEdits: true}
	p.Discard(Span{"a", 0, 2}, "remove type")
	p.Replace(Span{"a", 0, 1}, "U", "rename type")
	p.Insert(Anchor{"a", 0}, "pkg.", SideAfter, "qualify type")
	p.Replace(Span{"a", 2, 3}, "F", "rename method")
	checkApply(t, &p, map[string][]byte{"a": []byte("T.M")}, map[string]string{"a": "F"})
}

func TestApplyMixedEndAnchors(t *testing.T) {
	t.Parallel()
	var p Plan
	p.Move(Span{"a", 0, 1}, Anchor{"b", 3}, MoveOptions{}, "explicit")
	p.Move(Span{"a", 1, 2}, Anchor{"b", -1}, MoveOptions{}, "append")
	p.Insert(Anchor{"b", 3}, "!", SideBefore, "before")
	if _, err := p.Apply(map[string][]byte{"a": []byte("ab"), "b": []byte("xyz")}); err == nil {
		t.Fatal("append hid a conflict at the explicit offset")
	}
}

func TestWholeFileCarriesEmptyReplace(t *testing.T) {
	t.Parallel()
	var p Plan
	p.Move(Span{"a", 0, 3}, Anchor{"b", -1}, MoveOptions{}, "move")
	p.Replace(Span{"a", 3, 3}, "!", "suffix")
	checkApply(t, &p, map[string][]byte{"a": []byte("abc")}, map[string]string{"a": "", "b": "abc!"})
}

func TestMixedEndAnchorDuplicates(t *testing.T) {
	t.Parallel()
	var p Plan
	p.Move(Span{"a", 0, 1}, Anchor{"b", 3}, MoveOptions{}, "explicit")
	p.Move(Span{"a", 1, 2}, Anchor{"b", -1}, MoveOptions{}, "append")
	p.Insert(Anchor{"b", 3}, "ab", SideBefore, "before")
	p.Insert(Anchor{"b", 3}, "ab", SideAfter, "after")
	checkApply(t, &p, map[string][]byte{"a": []byte("ab"), "b": []byte("xyz")}, map[string]string{"a": "", "b": "xyzab"})
}

func TestApplyEmptyExistingFile(t *testing.T) {
	t.Parallel()
	var p Plan
	p.Delete(Span{"a", 0, 1}, "empty")
	checkApply(t, &p, map[string][]byte{"a": []byte("a")}, map[string]string{"a": ""})
}

func TestGroupRendererOrder(t *testing.T) {
	t.Parallel()
	var p Plan
	for i, order := range []int{1, 0, 0} {
		p.Move(Span{"a", i, i + 1}, Anchor{"b", -1}, MoveOptions{Order: order, GroupKeyword: "group", GroupRender: func(items [][]byte) []byte { return bytes.Join(items, []byte("-")) }}, "item")
	}
	checkApply(t, &p, map[string][]byte{"a": []byte("abc")}, map[string]string{"a": "", "b": "b-c-a"})
}

func BenchmarkIndependentMoves(b *testing.B) {
	for _, n := range []int{1000, 2000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			var p Plan
			files := make(map[string][]byte)
			for i := range n {
				path := fmt.Sprint(i)
				files[path] = []byte("x")
				p.Move(Span{path, 0, 1}, Anchor{path + "-new", -1}, MoveOptions{}, "move")
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := p.Apply(files); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
