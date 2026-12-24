package cluster

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestModularity_Deterministic(t *testing.T) {
	// Many communities with uneven weights, so the float sum depends on
	// the order the per-community terms are added in.
	const n = 200
	rng := rand.New(rand.NewPCG(1, 2))
	g := NewGraph(n)
	communities := make([]int, n)
	for u := range n {
		communities[u] = u / 2
		g.AddEdge(u, rng.IntN(n), rng.Float64()*1e6)
	}

	want := Modularity(g, communities, 1.0)
	for range 100 {
		if got := Modularity(g, communities, 1.0); math.Float64bits(got) != math.Float64bits(want) {
			t.Fatalf("modularity changed between runs: %v != %v", got, want)
		}
	}
}

func TestModularity_PerfectPartition(t *testing.T) {
	// Two disconnected pairs — perfect partition should have positive modularity.
	g := NewGraph(4)
	g.AddEdge(0, 1, 1)
	g.AddEdge(2, 3, 1)

	good := Modularity(g, []int{0, 0, 1, 1}, 1.0)
	bad := Modularity(g, []int{0, 1, 0, 1}, 1.0)

	if !(good > 0) || math.IsInf(good, 0) {
		t.Errorf("perfect partition modularity should be positive, got %f", good)
	}
	if !(good > bad) || math.IsInf(bad, 0) {
		t.Errorf("perfect partition (%f) should beat bad partition (%f)", good, bad)
	}
}

func TestModularity_SingleCommunity(t *testing.T) {
	// All nodes in one community -> modularity = 0.
	g := NewGraph(3)
	g.AddEdge(0, 1, 1)
	g.AddEdge(1, 2, 1)

	q := Modularity(g, []int{0, 0, 0}, 1.0)
	if !(math.Abs(q) <= 1e-10) {
		t.Errorf("single community modularity should be ~0, got %f", q)
	}
}

func TestModularity_InvariantUnderAggregation(t *testing.T) {
	// Path 0-1-2-3 with a self-loop on 0, partitioned {0,1}{2,3}.
	g := NewGraph(4)
	g.AddEdge(0, 0, 1)
	g.AddEdge(0, 1, 1)
	g.AddEdge(1, 2, 1)
	g.AddEdge(2, 3, 1)
	communities := []int{0, 0, 1, 1}

	agg, mapping := aggregate(g, communities)
	if agg.TotalWeight != g.TotalWeight {
		t.Errorf("aggregated total weight %v, want %v", agg.TotalWeight, g.TotalWeight)
	}

	aggComms := make([]int, agg.NumNodes())
	for u, a := range mapping {
		aggComms[a] = communities[u]
	}

	want := Modularity(g, communities, 1.0)
	got := Modularity(agg, aggComms, 1.0)
	if !(math.Abs(got-want) <= 1e-12) {
		t.Errorf("aggregated modularity %v, want %v", got, want)
	}
}

func TestModularity_EmptyGraph(t *testing.T) {
	g := NewGraph(2)
	q := Modularity(g, []int{0, 1}, 1.0)
	if q != 0 {
		t.Errorf("empty graph modularity should be 0, got %f", q)
	}
}

func TestCommunityStats_SortedByID(t *testing.T) {
	const n = 16
	g := NewGraph(n)
	communities := make([]int, n)
	for i := range communities {
		communities[i] = n - 1 - i
	}

	stats := CommunityStats(g, communities)
	if len(stats) != n {
		t.Fatalf("got %d communities, want %d", len(stats), n)
	}
	for i, st := range stats {
		if st.ID != i {
			t.Fatalf("stats[%d].ID = %d, want %d", i, st.ID, i)
		}
	}
}

func TestCommunityStats(t *testing.T) {
	g := NewGraph(4)
	g.AddEdge(0, 1, 3)
	g.AddEdge(2, 3, 2)
	g.AddEdge(1, 2, 1) // cross-community edge

	stats := CommunityStats(g, []int{0, 0, 1, 1})

	if len(stats) != 2 {
		t.Fatalf("expected 2 communities, got %d", len(stats))
	}

	for _, st := range stats {
		if st.Size != 2 {
			t.Errorf("community %d: expected size 2, got %d", st.ID, st.Size)
		}
		if want := []float64{6.0 / 7, 4.0 / 5}[st.ID]; math.Abs(st.Cohesion-want) > 1e-14 || math.IsNaN(st.Cohesion) {
			t.Errorf("community %d: cohesion %f, want %f", st.ID, st.Cohesion, want)
		}
	}
}

func TestModularity_PartitionLengthMismatch(t *testing.T) {
	g := NewGraph(3)
	g.AddEdge(0, 1, 1)
	for name, fn := range map[string]func(){
		"Modularity":     func() { Modularity(g, []int{0, 0}, 1) },
		"CommunityStats": func() { CommunityStats(g, []int{0, 0}) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic for short partition", name)
				}
			}()
			fn()
		}()
	}
}

func BenchmarkCommunityStats(b *testing.B) {
	g := NewGraph(10000)
	comm := make([]int, g.NumNodes())
	for i := 1; i < len(comm); i++ {
		comm[i] = i / 10
		g.AddEdge(i-1, i, 1)
	}
	b.ReportAllocs()
	for b.Loop() {
		CommunityStats(g, comm)
	}
}
