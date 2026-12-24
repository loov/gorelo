package cluster

import (
	"cmp"
	"maps"
	"math/rand/v2"
	"slices"
)

// Leiden runs the Leiden community detection algorithm on g.
//
// gamma controls resolution: higher values produce more, smaller communities.
// Standard modularity uses gamma=1.0. For Go packages, 1.0-2.0 is typical.
//
// seed controls deterministic node ordering for reproducibility.
//
// Every returned community induces a connected subgraph of g.
func Leiden(g *Graph, gamma float64, seed uint64) []int {
	if g.NumNodes() == 0 {
		return nil
	}
	rng := rand.New(rand.NewPCG(seed, 0))

	// membership maps each original node to its node in the current level.
	membership := make([]int, g.NumNodes())
	communities := make([]int, g.NumNodes())
	for i := range communities {
		membership[i] = i
		communities[i] = i
	}

	for {
		localMove(g, communities, gamma, rng)
		if countDistinct(communities) == g.NumNodes() {
			break
		}

		refined := refine(g, communities, gamma, rng)
		agg, mapping := aggregate(g, refined)
		if agg.NumNodes() == g.NumNodes() {
			break
		}

		// The aggregate starts from the unrefined partition, so the
		// next level keeps the modularity reached so far.
		aggCommunities := make([]int, agg.NumNodes())
		for u, a := range mapping {
			aggCommunities[a] = communities[u]
		}
		for i, u := range membership {
			membership[i] = mapping[u]
		}
		g, communities = agg, compact(aggCommunities)
	}

	result := make([]int, len(membership))
	for i, u := range membership {
		result[i] = communities[u]
	}
	return compact(result)
}

// gainEpsilon is the minimum modularity gain for a move. It keeps
// rounding noise from counting as an improvement.
const gainEpsilon = 1e-12

// localMove visits nodes in random order and greedily moves each to the
// neighboring community, or to an empty one, that maximizes modularity gain.
// Repeats until no move improves. Community IDs must be in [0, NumNodes()).
func localMove(g *Graph, communities []int, gamma float64, rng *rand.Rand) bool {
	n := g.NumNodes()
	m := g.TotalWeight
	if m == 0 {
		return false
	}

	commDegree := make([]float64, n)
	commSize := make([]int, n)
	for u := range n {
		commDegree[communities[u]] += g.Degree(u)
		commSize[communities[u]]++
	}
	var empty []int
	for c := range n {
		if commSize[c] == 0 {
			empty = append(empty, c)
		}
	}

	weightTo := make([]float64, n)
	var touched []int

	// gain of placing u (detached, degree ku) into community c, up to a
	// term that is the same for every c.
	gain := func(c int, ku float64) float64 {
		return moveGain(weightTo[c], ku, commDegree[c], m, gamma)
	}

	order := rng.Perm(n)
	anyImproved := false

	for changed := true; changed; {
		changed = false
		for _, u := range order {
			ku := g.Degree(u)
			oldComm := communities[u]
			commDegree[oldComm] -= ku
			commSize[oldComm]--

			for _, e := range g.Adj[u] {
				c := communities[e.Target]
				if weightTo[c] == 0 {
					touched = append(touched, c)
				}
				weightTo[c] += e.Weight
			}

			bestComm := oldComm
			bestGain := gain(oldComm, ku)
			for _, c := range touched {
				if gc := gain(c, ku); gc > bestGain+gainEpsilon {
					bestGain, bestComm = gc, c
				}
			}
			// An empty community has gain 0. There is always one when
			// u shares its community, otherwise staying already gives 0.
			if 0 > bestGain+gainEpsilon {
				bestComm = empty[len(empty)-1]
				empty = empty[:len(empty)-1]
			}

			for _, c := range touched {
				weightTo[c] = 0
			}
			touched = touched[:0]

			communities[u] = bestComm
			commDegree[bestComm] += ku
			commSize[bestComm]++
			if bestComm != oldComm {
				if commSize[oldComm] == 0 {
					commDegree[oldComm] = 0
					empty = append(empty, oldComm)
				}
				changed = true
				anyImproved = true
			}
		}
	}

	return anyImproved
}

// refine splits each community into subcommunities. Nodes start as
// singletons, and a node that is still a singleton joins the subcommunity
// within its community that gives the largest positive modularity gain.
// A node only joins a subcommunity it has an edge to, so every
// subcommunity is connected. Unlike the paper, there is no
// gamma-connectivity check and moves are greedy rather than randomized.
func refine(g *Graph, communities []int, gamma float64, rng *rand.Rand) []int {
	n := g.NumNodes()
	m := g.TotalWeight

	sub := make([]int, n)
	subDegree := make([]float64, n)
	subSize := make([]int, n)
	for u := range n {
		sub[u] = u
		subDegree[u] = g.Degree(u)
		subSize[u] = 1
	}
	if m == 0 {
		return sub
	}

	weightTo := make([]float64, n)
	var touched []int

	for _, u := range rng.Perm(n) {
		if subSize[sub[u]] != 1 {
			continue
		}
		ku := g.Degree(u)
		for _, e := range g.Adj[u] {
			if communities[e.Target] != communities[u] {
				continue
			}
			c := sub[e.Target]
			if weightTo[c] == 0 {
				touched = append(touched, c)
			}
			weightTo[c] += e.Weight
		}

		// Staying alone has gain 0.
		best, bestGain := sub[u], 0.0
		for _, c := range touched {
			gc := moveGain(weightTo[c], ku, subDegree[c], m, gamma)
			if gc > bestGain+gainEpsilon {
				best, bestGain = c, gc
			}
			weightTo[c] = 0
		}
		touched = touched[:0]

		if best != sub[u] {
			subSize[sub[u]] = 0
			subDegree[sub[u]] = 0
			sub[u] = best
			subSize[best]++
			subDegree[best] += ku
		}
	}

	return compact(sub)
}

// aggregate builds a coarsened graph where each community becomes a single node.
// Internal edges within a community become self-loops in the aggregated graph.
// Returns the aggregated graph and a mapping from original node -> aggregated node.
func aggregate(g *Graph, communities []int) (*Graph, []int) {
	// Map community IDs to dense aggregated node IDs.
	commToAgg := make(map[int]int)
	for _, c := range communities {
		if _, ok := commToAgg[c]; !ok {
			commToAgg[c] = len(commToAgg)
		}
	}

	numAgg := len(commToAgg)
	agg := NewGraph(numAgg)

	mapping := make([]int, len(communities))
	for u, c := range communities {
		mapping[u] = commToAgg[c]
	}

	// Accumulate edge weights. Each edge u-v appears in Adj[u] and Adj[v],
	// so we see it twice when iterating all nodes.
	type edgeKey struct{ u, v int }
	interWeights := make(map[edgeKey]float64)
	selfWeights := make([]float64, numAgg)

	for u := range g.Nodes {
		au := mapping[u]
		// Carry over self-loops from the original graph, doubled to
		// match the internal edges that are seen from both endpoints.
		selfWeights[au] += 2 * g.SelfLoops[u]
		for _, e := range g.Adj[u] {
			av := mapping[e.Target]
			if au == av {
				// Internal edge becomes self-loop (seen twice, halve later).
				selfWeights[au] += e.Weight
			} else {
				k := edgeKey{min(au, av), max(au, av)}
				interWeights[k] += e.Weight
			}
		}
	}

	// Add self-loops (internal edges seen twice from both endpoints, halve).
	for i, w := range selfWeights {
		if w > 0 {
			agg.AddEdge(i, i, w/2)
		}
	}

	// Add inter-community edges (seen twice from both endpoints, halve).
	// Sorted so the aggregated adjacency order does not depend on map order.
	keys := slices.SortedFunc(maps.Keys(interWeights), func(a, b edgeKey) int {
		return cmp.Or(cmp.Compare(a.u, b.u), cmp.Compare(a.v, b.v))
	})
	for _, k := range keys {
		agg.AddEdge(k.u, k.v, interWeights[k]/2)
	}

	return agg, mapping
}

// countDistinct returns the number of distinct values in communities.
func countDistinct(communities []int) int {
	seen := make(map[int]struct{}, len(communities))
	for _, c := range communities {
		seen[c] = struct{}{}
	}
	return len(seen)
}

// compact renumbers community IDs to be dense and 0-based.
func compact(communities []int) []int {
	remap := make(map[int]int)
	for _, c := range communities {
		if _, ok := remap[c]; !ok {
			remap[c] = len(remap)
		}
	}
	result := make([]int, len(communities))
	for i, c := range communities {
		result[i] = remap[c]
	}
	return result
}

// Normalize before multiplying so scaling the graph cannot overflow or
// underflow a squared weight in the modularity gain.
func moveGain(weight, degree, community, total, gamma float64) float64 {
	return weight/total - gamma*(degree/total)*(community/total)/2
}
