package cluster

import (
	"fmt"
	"maps"
	"slices"
)

// Modularity computes the generalized (Reichardt-Bornholdt) modularity Q
// for the given partition. gamma=1 gives Newman-Girvan modularity.
// communities[u] is the community of node u and must have NumNodes() entries.
//
// Uses the per-community form:
//
//	Q = sum_C [ L_C/m - gamma * (d_C / (2m))^2 ]
//
// where m = total edge weight, L_C = internal edge weight of community C
// (including self-loops), and d_C = sum of degrees of nodes in C.
func Modularity(g *Graph, communities []int, gamma float64) float64 {
	checkPartition(g, communities)
	if g.TotalWeight == 0 {
		return 0
	}
	g = g.boundedWeights()
	m := g.TotalWeight

	// Compute per-community internal weight and degree sum.
	type commInfo struct {
		internal  float64
		degreeSum float64
	}
	comms := map[int]*commInfo{}

	for u := range g.Nodes {
		c := communities[u]
		ci, ok := comms[c]
		if !ok {
			ci = &commInfo{}
			comms[c] = ci
		}
		ci.degreeSum += g.Degree(u)
		// A self-loop has both endpoints at u, so count it twice like
		// the other internal edges, which are seen from both sides.
		ci.internal += 2 * g.SelfLoops[u]
		for _, e := range g.Adj[u] {
			if communities[e.Target] == c {
				ci.internal += e.Weight
			}
		}
	}

	// Sum in community order so the result does not depend on map order.
	var q float64
	for _, c := range slices.Sorted(maps.Keys(comms)) {
		ci := comms[c]
		lc := ci.internal / 2
		dc := ci.degreeSum
		q += lc/m - gamma*(dc/(2*m))*(dc/(2*m))
	}
	return q
}

// CommunityStat describes a single community in a partition.
type CommunityStat struct {
	ID       int
	Size     int     // number of nodes
	Cohesion float64 // fraction of weighted degree staying inside (internal edges count twice)
	Nodes    []int   // node IDs
}

// CommunityStats computes per-community statistics for a partition,
// sorted by community ID. communities must have NumNodes() entries.
func CommunityStats(g *Graph, communities []int) []CommunityStat {
	checkPartition(g, communities)
	members := map[int][]int{}
	for node, comm := range communities {
		members[comm] = append(members[comm], node)
	}

	var stats []CommunityStat
	for _, commID := range slices.Sorted(maps.Keys(members)) {
		nodes := members[commID]
		nodeSet := make(map[int]bool, len(nodes))
		for _, n := range nodes {
			nodeSet[n] = true
		}

		// Normalize per community so even a tiny disconnected component
		// retains its cohesion in a graph with large weights.
		var scale float64
		for _, n := range nodes {
			scale = max(scale, g.SelfLoops[n])
			for _, e := range g.Adj[n] {
				scale = max(scale, e.Weight)
			}
		}
		if scale == 0 {
			scale = 1
		}
		var internal, total float64
		for _, n := range nodes {
			loop := 2 * (g.SelfLoops[n] / scale)
			total += loop
			internal += loop
			for _, e := range g.Adj[n] {
				total += e.Weight / scale
				if nodeSet[e.Target] {
					internal += e.Weight / scale
				}
			}
		}

		var cohesion float64
		if total > 0 {
			cohesion = internal / total
		}

		stats = append(stats, CommunityStat{
			ID:       commID,
			Size:     len(nodes),
			Cohesion: cohesion,
			Nodes:    nodes,
		})
	}

	return stats
}

func checkPartition(g *Graph, communities []int) {
	if len(communities) != g.NumNodes() {
		panic(fmt.Sprintf("cluster: partition has %d entries for %d nodes", len(communities), g.NumNodes()))
	}
}
