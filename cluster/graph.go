package cluster

import (
	"encoding/json"
	"math"
)

// Graph is an undirected weighted graph for community detection.
// Nodes are identified by dense integer IDs (0-based).
// Self-loops are tracked separately and represent internal edge weight
// in aggregated graphs. Callers may reorder adjacency lists. Use AddEdge
// for changes to weights and endpoints.
type Graph struct {
	Nodes       []Node
	Adj         Adjacency // Adj[i] = edges from node i (excludes self-loops)
	SelfLoops   []float64 // self-loop weight per node
	TotalWeight float64   // sum of all edge weights including self-loops (each counted once)

	indexed   *[]Edge        // first row of the adjacency table indexed below
	edgeIndex map[[2]int]int // (from, to) -> index in Adj[from], built by AddEdge
}

// Node is a graph vertex with display metadata.
type Node struct {
	// Deprecated: use the node index in Graph.Nodes.
	ID    int
	Label string // declaration name, e.g. "Server"
	Kind  string // "type", "func", "var", "const"
	File  string // relative file path of definition
	Line  int    // definition line number
}

// Edge is a weighted directed edge (graphs store both directions for undirected).
type Edge struct {
	Target int
	Weight float64
}

// NewGraph creates a graph with n nodes. Caller fills in Node metadata
// and adds edges via AddEdge.
func NewGraph(n int) *Graph {
	g := &Graph{
		Nodes:     make([]Node, n),
		Adj:       make([][]Edge, n),
		SelfLoops: make([]float64, n),
	}
	for i := range g.Nodes {
		g.Nodes[i].ID = i
	}
	return g
}

// AddEdge adds an undirected weighted edge between u and v.
// If an edge already exists, the weight is accumulated.
// AddEdge panics if weight is negative or nonfinite, or the sum overflows.
func (g *Graph) AddEdge(u, v int, weight float64) {
	if !(weight >= 0) || math.IsInf(g.TotalWeight+weight, 1) {
		panic("cluster: edge weights must be nonnegative and their sum finite")
	}
	if u == v {
		g.SelfLoops[u] += weight
		g.TotalWeight += weight
		return
	}
	g.addDirected(u, v, weight)
	g.addDirected(v, u, weight)
	g.TotalWeight += weight
}

func (g *Graph) addDirected(from, to int, weight float64) {
	key := [2]int{from, to}
	i, found := g.edgeIndex[key]
	if g.indexed != &g.Adj[0] || (found && (i >= len(g.Adj[from]) || g.Adj[from][i].Target != to)) {
		// Rebuild after deserialization or an external adjacency sort.
		g.indexed = &g.Adj[0]
		g.edgeIndex = make(map[[2]int]int)
		for u, edges := range g.Adj {
			for j, e := range edges {
				g.edgeIndex[[2]int{u, e.Target}] = j
			}
		}
	}
	if i, ok := g.edgeIndex[key]; ok {
		g.Adj[from][i].Weight += weight
		return
	}
	g.edgeIndex[key] = len(g.Adj[from])
	g.Adj[from] = append(g.Adj[from], Edge{Target: to, Weight: weight})
}

// Degree returns the weighted degree of node u.
// Self-loops contribute twice to degree (both endpoints are u).
func (g *Graph) Degree(u int) float64 {
	var d float64
	for _, e := range g.Adj[u] {
		d += e.Weight
	}
	d += 2 * g.SelfLoops[u]
	return d
}

// NumNodes returns the number of nodes.
func (g *Graph) NumNodes() int { return len(g.Nodes) }

// Degree sums can reach twice the total weight. Leave room for both
// endpoints and rounding without changing the caller's edge weights.
func (g *Graph) boundedWeights() *Graph {
	if g.TotalWeight <= math.MaxFloat64/4 {
		return g
	}
	scaled := NewGraph(g.NumNodes())
	scaled.TotalWeight = g.TotalWeight / 4
	for u, edges := range g.Adj {
		scaled.SelfLoops[u] = g.SelfLoops[u] / 4
		scaled.Adj[u] = make([]Edge, len(edges))
		for i, e := range edges {
			scaled.Adj[u][i] = Edge{Target: e.Target, Weight: e.Weight / 4}
		}
	}
	return scaled
}

// Adjacency holds the outgoing edges for each node.
type Adjacency [][]Edge

// UnmarshalJSON replaces the table so AddEdge can detect stale offsets.
// A decoder on Graph itself would hijack decoding of embedding structs.
func (a *Adjacency) UnmarshalJSON(data []byte) error {
	var rows [][]Edge
	if err := json.Unmarshal(data, &rows); err != nil {
		return err
	}
	*a = rows
	return nil
}
