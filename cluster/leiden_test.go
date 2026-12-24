package cluster

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestLeiden_Deterministic(t *testing.T) {
	// A ring has many equal-gain moves, so any map-order dependence in
	// tie-breaking or iteration shows up as differing partitions.
	const n = 12
	g := NewGraph(n)
	for i := range n {
		g.AddEdge(i, (i+1)%n, 1)
	}

	want := Leiden(g, 1.0, 0)
	for range 200 {
		got := Leiden(g, 1.0, 0)
		if !slices.Equal(got, want) {
			t.Fatalf("partition changed between runs with the same seed:\n got %v\nwant %v", got, want)
		}
	}
}

func TestLeiden_KeepsLocalMovePartition(t *testing.T) {
	// Leiden used to return the refined partition when aggregation made
	// no progress, which here gives [0 1 1 1 2 0] with Q=0.04.
	g := NewGraph(6)
	for _, e := range [][2]int{{0, 5}, {4, 0}, {5, 0}, {4, 0}, {0, 2}, {4, 2}, {1, 2}, {1, 3}, {4, 1}, {5, 1}} {
		g.AddEdge(e[0], e[1], 1)
	}
	got := Leiden(g, 1, 0)
	if q := Modularity(g, got, 1); !(q >= 0.08-1e-9) || math.IsInf(q, 0) {
		t.Errorf("Q=%v < 0.08 for %v", q, got)
	}
}

func TestLeiden_LargeSparse(t *testing.T) {
	// The previous implementation recursed inside its pass loop and did
	// not finish within minutes on graphs of this size.
	const n = 5000
	rng := rand.New(rand.NewPCG(3, 4))
	g := NewGraph(n)
	for u := range n {
		for range 3 {
			g.AddEdge(u, rng.IntN(n), 1)
		}
	}
	Leiden(g, 1, 0)
}

func TestLeiden_TwoCliques(t *testing.T) {
	// Two 3-cliques connected by a single edge.
	//   0--1--2  ---  3--4--5
	g := NewGraph(6)
	// Clique A: 0-1, 0-2, 1-2
	g.AddEdge(0, 1, 1)
	g.AddEdge(0, 2, 1)
	g.AddEdge(1, 2, 1)
	// Clique B: 3-4, 3-5, 4-5
	g.AddEdge(3, 4, 1)
	g.AddEdge(3, 5, 1)
	g.AddEdge(4, 5, 1)
	// Bridge: 2-3
	g.AddEdge(2, 3, 1)

	communities := Leiden(g, 1.0, 42)

	// Nodes 0,1,2 should be in the same community.
	if communities[0] != communities[1] || communities[1] != communities[2] {
		t.Errorf("clique A not together: %v", communities)
	}
	// Nodes 3,4,5 should be in the same community.
	if communities[3] != communities[4] || communities[4] != communities[5] {
		t.Errorf("clique B not together: %v", communities)
	}
	// The two cliques should be in different communities.
	if communities[0] == communities[3] {
		t.Errorf("cliques not separated: %v", communities)
	}
}

func TestLeiden_SingleClique(t *testing.T) {
	// Complete graph K4 -> should be one community.
	g := NewGraph(4)
	g.AddEdge(0, 1, 1)
	g.AddEdge(0, 2, 1)
	g.AddEdge(0, 3, 1)
	g.AddEdge(1, 2, 1)
	g.AddEdge(1, 3, 1)
	g.AddEdge(2, 3, 1)

	communities := Leiden(g, 1.0, 42)

	for i := 1; i < 4; i++ {
		if communities[i] != communities[0] {
			t.Errorf("K4 split into multiple communities: %v", communities)
			break
		}
	}
}

func TestLeiden_Disconnected(t *testing.T) {
	// Two disconnected pairs: {0,1} and {2,3}.
	g := NewGraph(4)
	g.AddEdge(0, 1, 1)
	g.AddEdge(2, 3, 1)

	communities := Leiden(g, 1.0, 42)

	if communities[0] != communities[1] {
		t.Errorf("pair {0,1} split: %v", communities)
	}
	if communities[2] != communities[3] {
		t.Errorf("pair {2,3} split: %v", communities)
	}
	if communities[0] == communities[2] {
		t.Errorf("disconnected components merged: %v", communities)
	}
}

func TestLeiden_SingleNode(t *testing.T) {
	g := NewGraph(1)
	communities := Leiden(g, 1.0, 42)
	if len(communities) != 1 || communities[0] != 0 {
		t.Errorf("unexpected: %v", communities)
	}
}

func TestLeiden_Empty(t *testing.T) {
	g := NewGraph(0)
	communities := Leiden(g, 1.0, 42)
	if communities != nil {
		t.Errorf("expected nil for empty graph, got %v", communities)
	}
}

func TestLeiden_GammaSensitivity(t *testing.T) {
	// Ring of 6 nodes with three pairs more strongly connected.
	// 0=1  2=3  4=5  (strong), 1-2, 3-4, 5-0 (weak).
	// The best partition is one community for gamma < 0.25, the three
	// pairs for 0.25 < gamma < 5, and singletons for gamma > 5.
	g := NewGraph(6)
	g.AddEdge(0, 1, 5)
	g.AddEdge(2, 3, 5)
	g.AddEdge(4, 5, 5)
	g.AddEdge(1, 2, 1)
	g.AddEdge(3, 4, 1)
	g.AddEdge(5, 0, 1)

	for _, tc := range []struct {
		gamma float64
		want  []int
	}{
		{0.1, []int{0, 0, 0, 0, 0, 0}},
		{1, []int{0, 0, 1, 1, 2, 2}},
		{10, []int{0, 1, 2, 3, 4, 5}},
	} {
		got := Leiden(g, tc.gamma, 42)
		if !samePartition(got, tc.want) {
			t.Errorf("gamma=%v: got %v, want %v", tc.gamma, got, tc.want)
		}
	}
}

// samePartition reports whether a and b group nodes the same way,
// ignoring community IDs.
func samePartition(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		for j := range a {
			if (a[i] == a[j]) != (b[i] == b[j]) {
				return false
			}
		}
	}
	return true
}

func TestLeidenWeightScale(t *testing.T) {
	t.Parallel()
	for _, w := range []float64{1e200, 1, 1e-200} {
		g := NewGraph(2)
		g.AddEdge(0, 1, w)
		if got := Leiden(g, 1, 1); !samePartition(got, []int{0, 0}) {
			t.Errorf("weight %g split pair: %v", w, got)
		}
	}
}

func TestRejectInvalidWeight(t *testing.T) {
	t.Parallel()
	for _, w := range []float64{-1, math.Inf(1), math.NaN()} {
		g := NewGraph(2)
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("accepted weight %g", w)
				}
			}()
			g.AddEdge(0, 0, w)
		}()
		if g.TotalWeight != 0 || g.SelfLoops[0] != 0 {
			t.Errorf("mutated graph for weight %g", w)
		}
	}
}

func TestLargeWeights(t *testing.T) {
	t.Parallel()
	g := NewGraph(2)
	g.AddEdge(0, 1, 1e308)
	together := []int{0, 0}
	if q := Modularity(g, together, 1); q != 0 {
		t.Errorf("Q=%v, want 0", q)
	}
	if c := CommunityStats(g, together)[0].Cohesion; c != 1 {
		t.Errorf("cohesion=%v, want 1", c)
	}
	if got := Leiden(g, 1, 1); !samePartition(got, together) {
		t.Errorf("split pair: %v", got)
	}
	h := NewGraph(3)
	h.AddEdge(0, 0, 9e307)
	h.AddEdge(1, 2, 1e307)
	if got := Leiden(h, 1, 1); !samePartition(got, []int{0, 1, 1}) {
		t.Errorf("partition: %v", got)
	}
}
