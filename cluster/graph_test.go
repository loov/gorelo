package cluster

import (
	"encoding/json"
	"testing"
)

func TestAddEdgeAfterReorder(t *testing.T) {
	t.Parallel()
	for _, roundTrip := range []bool{false, true} {
		g := NewGraph(3)
		g.AddEdge(0, 2, 1)
		g.AddEdge(0, 1, 1)
		if roundTrip {
			data, err := json.Marshal(g)
			if err != nil {
				t.Fatal(err)
			}
			g = new(Graph)
			if err := json.Unmarshal(data, g); err != nil {
				t.Fatal(err)
			}
		} else {
			g.Adj[0][0], g.Adj[0][1] = g.Adj[0][1], g.Adj[0][0]
		}
		g.AddEdge(0, 2, 3)
		if len(g.Adj[0]) != 2 || g.Adj[2][0].Weight != 4 {
			t.Errorf("round trip %t: %v", roundTrip, g.Adj)
		}
		for _, e := range g.Adj[0] {
			if e.Weight != g.Adj[e.Target][0].Weight {
				t.Errorf("asymmetric edges: %v", g.Adj)
			}
		}
	}
}

func TestNodeID(t *testing.T) {
	t.Parallel()
	for id, node := range NewGraph(3).Nodes {
		if node.ID != id {
			t.Errorf("node %d has ID %d", id, node.ID)
		}
	}
}

func TestDecodeOverPopulatedGraph(t *testing.T) {
	t.Parallel()
	g := NewGraph(3)
	g.AddEdge(0, 1, 1)
	next := NewGraph(3)
	next.AddEdge(0, 2, 2)
	data, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, g); err != nil {
		t.Fatal(err)
	}
	g.AddEdge(0, 2, 3)
	for _, n := range []int{0, 2} {
		if len(g.Adj[n]) != 1 || g.Adj[n][0].Weight != 5 {
			t.Fatalf("stale index: %v", g.Adj)
		}
	}
}

func TestEmbeddedGraphJSON(t *testing.T) {
	t.Parallel()
	type saved struct {
		Graph
		Name string
	}
	src := saved{*NewGraph(3), "example"}
	src.AddEdge(0, 2, 2)
	data, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := saved{Graph: *NewGraph(3)}
	dst.AddEdge(0, 1, 1)
	if err := json.Unmarshal(data, &dst); err != nil {
		t.Fatal(err)
	}
	if dst.Name != src.Name {
		t.Errorf("name = %q, want %q", dst.Name, src.Name)
	}
	dst.AddEdge(0, 2, 3)
	if len(dst.Adj[0]) != 1 || dst.Adj[0][0].Weight != 5 {
		t.Errorf("stale adjacency index: %v", dst.Adj)
	}
}
