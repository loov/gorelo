package cluster

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
)

// randomGraph builds a small graph with random density and weights.
func randomGraph(rng *rand.Rand) *Graph {
	n := 2 + rng.IntN(60)
	// Average degree between 1 and 8, so sparse graphs are common.
	p := (1 + 7*rng.Float64()) / float64(n)
	g := NewGraph(n)
	for u := range n {
		for v := u + 1; v < n; v++ {
			if rng.Float64() < p {
				g.AddEdge(u, v, float64(1+rng.IntN(3)))
			}
		}
	}
	return g
}

func forRandomGraphs(t *testing.T, fn func(t *testing.T, g *Graph, gamma float64, seed uint64)) {
	rng := rand.New(rand.NewPCG(7, 11))
	gammas := []float64{0.5, 1, 2}
	for i := range 1000 {
		g := randomGraph(rng)
		gamma := gammas[rng.IntN(len(gammas))]
		seed := rng.Uint64()
		t.Run(fmt.Sprint(i), func(t *testing.T) { fn(t, g, gamma, seed) })
	}
}

func TestLeiden_NotWorseThanLocalMove(t *testing.T) {
	forRandomGraphs(t, func(t *testing.T, g *Graph, gamma float64, seed uint64) {
		base := make([]int, g.NumNodes())
		for i := range base {
			base[i] = i
		}
		localMove(g, base, gamma, rand.New(rand.NewPCG(seed, 0)))

		got := Leiden(g, gamma, seed)
		qGot, qBase := Modularity(g, got, gamma), Modularity(g, base, gamma)
		if !(qGot >= qBase-1e-9) || math.IsInf(qGot, 0) || math.IsInf(qBase, 0) {
			t.Fatalf("Leiden Q=%v < local move Q=%v\nleiden %v\nlocal  %v", qGot, qBase, got, base)
		}
	})
}

func TestLeiden_CommunitiesConnected(t *testing.T) {
	forRandomGraphs(t, func(t *testing.T, g *Graph, gamma float64, seed uint64) {
		communities := Leiden(g, gamma, seed)
		members := map[int][]int{}
		for u, c := range communities {
			members[c] = append(members[c], u)
		}
		for c, nodes := range members {
			seen := map[int]bool{nodes[0]: true}
			stack := []int{nodes[0]}
			for len(stack) > 0 {
				u := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				for _, e := range g.Adj[u] {
					if communities[e.Target] == c && !seen[e.Target] {
						seen[e.Target] = true
						stack = append(stack, e.Target)
					}
				}
			}
			if len(seen) != len(nodes) {
				t.Fatalf("community %d %v is disconnected: %v", c, nodes, communities)
			}
		}
	})
}

// A bridge leaves two disconnected stars behind. The gain from
// separating them is smaller than the local move tolerance.
func TestLeidenDisconnectedStars(t *testing.T) {
	t.Parallel()
	p := rand.New(rand.NewPCG(1, 0)).Perm(10)
	g := NewGraph(10)
	for _, e := range [][3]int{{0, 8, 3}, {1, 8, 3}, {0, 2, 2}, {0, 4, 2}, {1, 3, 2}, {1, 5, 2}, {8, 6, 8}, {8, 7, 8}, {6, 7, 40}, {6, 6, 40000000}, {9, 9, 60000000}} {
		g.AddEdge(p[e[0]], p[e[1]], float64(e[2]))
	}
	c := Leiden(g, 1, 1)
	if c[p[0]] == c[p[1]] && c[p[8]] != c[p[0]] {
		t.Fatalf("disconnected stars: %v", c)
	}
}
