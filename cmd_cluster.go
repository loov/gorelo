package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"io"
	"math"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/zeebo/clingy"

	"github.com/loov/gorelo/cluster"
	"github.com/loov/gorelo/mast"
)

// cmdCluster suggests declaration groupings using community detection.

type cmdCluster struct {
	jsonOutput bool
	rulesOut   bool
	gamma      float64
	args       []string
}

func (c *cmdCluster) Setup(params clingy.Parameters) {
	c.jsonOutput = params.Flag("json", "emit JSON output", false,
		clingy.Transform(strconv.ParseBool), clingy.Boolean).(bool)
	c.rulesOut = params.Flag("rules", "output gorelo move rules", false,
		clingy.Transform(strconv.ParseBool), clingy.Boolean).(bool)
	c.gamma = params.Flag("gamma", "resolution parameter (higher = more clusters)", float64(1.0),
		clingy.Transform(func(s string) (float64, error) { return strconv.ParseFloat(s, 64) }),
		clingy.Short('g')).(float64)
	c.args = params.Arg("specifier", "package path filter (e.g. ./relo, default: all packages)",
		clingy.Repeated, clingy.Optional).([]string)
}

func (c *cmdCluster) Execute(ctx context.Context) error {
	if !(c.gamma > 0) || math.IsInf(c.gamma, 1) { // !(x > 0) also rejects NaN
		return fmt.Errorf("--gamma must be a positive number, got %v", c.gamma)
	}
	ix, absDir, err := loadIndex()
	if err != nil {
		return err
	}
	warnLoadErrors(ctx, ix)

	// Determine which packages to analyze.
	pkgs, err := filterPackages(ix, absDir, c.args)
	if err != nil {
		return err
	}
	w := clingy.Stdout(ctx)

	// --json emits a single array holding one object per package.
	jsonResults := []any{}
	first := true
	for _, pkg := range pkgs {
		g, nodeGroups := buildGraph(ix, absDir, pkg)
		if g.NumNodes() < 2 {
			if c.jsonOutput {
				jsonResults = append(jsonResults, c.jsonResult(pkg, g, nil, 0))
			}
			continue
		}

		communities := cluster.Leiden(g, c.gamma, 0)
		modularity := cluster.Modularity(g, communities, c.gamma)
		stats := cluster.CommunityStats(g, communities)

		// Largest first; communities are disjoint, so the smallest node ID
		// breaks ties and makes the order total.
		minNode := make(map[int]int, len(stats))
		for _, st := range stats {
			minNode[st.ID] = slices.Min(st.Nodes)
		}
		sort.Slice(stats, func(i, j int) bool {
			if stats[i].Size != stats[j].Size {
				return stats[i].Size > stats[j].Size
			}
			return minNode[stats[i].ID] < minNode[stats[j].ID]
		})

		// Check if there's a meaningful split (at least 2 clusters with 2+ nodes).
		bigClusters := 0
		for _, st := range stats {
			if st.Size >= 2 {
				bigClusters++
			}
		}
		multiCluster := bigClusters >= 2

		if c.jsonOutput {
			jsonResults = append(jsonResults, c.jsonResult(pkg, g, stats, modularity))
			continue
		}

		if c.rulesOut {
			if !multiCluster {
				continue
			}
			if !first {
				fmt.Fprintln(w)
			}
			first = false
			// Bare names are ambiguous once another package in the module
			// declares the same name, so qualify them with the package.
			qualifier := ""
			if len(ix.Pkgs) > 1 {
				rel := relPath(absDir, packageDir(pkg))
				qualifier = "./" + rel + "."
				// "." and ".." need a "/" before the name's "." so
				// rules do not read "./..." or "./...Store".
				if rel == "." || strings.HasSuffix(rel, "..") {
					qualifier = rel + "/."
				}
			}
			c.writeRules(w, qualifier, g, stats)
			continue
		}

		if !first {
			fmt.Fprintln(w)
		}
		first = false

		if !multiCluster {
			pkgLabel := relPath(absDir, packageDir(pkg))
			fmt.Fprintf(w, "package %s  (%d declarations) — no split found at gamma=%g, try higher gamma\n",
				pkgLabel, g.NumNodes(), c.gamma)
			continue
		}

		c.writeText(w, ix, pkg, g, nodeGroups, stats, modularity, absDir)
	}

	if c.jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(jsonResults)
	}
	return nil
}

func (c *cmdCluster) writeText(w io.Writer, ix *mast.Index, pkg *mast.Package, g *cluster.Graph, nodeGroups map[int]*mast.Group, stats []cluster.CommunityStat, modularity float64, absDir string) {
	totalEdges := 0
	for _, adj := range g.Adj {
		totalEdges += len(adj)
	}

	pkgLabel := relPath(absDir, packageDir(pkg))
	fmt.Fprintf(w, "package %s  (%d declarations, %d dependencies)\n\n",
		pkgLabel, g.NumNodes(), totalEdges/2)

	clusterNum := 0
	for _, st := range stats {
		if st.Size < 2 {
			continue
		}
		clusterNum++
		fmt.Fprintf(w, "  Cluster %d  (cohesion: %.2f)\n", clusterNum, st.Cohesion)

		entries := sortedEntries(g, st.Nodes)
		for _, e := range entries {
			fmt.Fprintf(w, "    %-7s %-30s %s:%d\n", e.kind, e.label, e.file, e.line)
		}

		// Show methods under their type. Only same-file methods are merged
		// into the type's node; the others are listed as their own nodes.
		for _, nodeID := range st.Nodes {
			grp := nodeGroups[nodeID]
			if grp == nil || grp.Kind != mast.ObjectTypeName {
				continue
			}
			methods := collectMethods(ix, grp, absDir)
			for _, m := range methods {
				fmt.Fprintf(w, "    %-7s %-30s %s:%d\n", "method", grp.Name+"."+m.name, m.file, m.line)
			}
		}
		fmt.Fprintln(w)
	}

	// Show unclustered (singleton) declarations.
	var singletons []nodeEntry
	for _, st := range stats {
		if st.Size >= 2 {
			continue
		}
		for _, nodeID := range st.Nodes {
			n := g.Nodes[nodeID]
			singletons = append(singletons, nodeEntry{
				label: n.Label, kind: n.Kind, file: n.File, line: n.Line,
			})
		}
	}

	if len(singletons) > 0 {
		fmt.Fprintf(w, "  Unclustered (%d)\n", len(singletons))
		for _, e := range singletons {
			fmt.Fprintf(w, "    %-7s %-30s %s:%d\n", e.kind, e.label, e.file, e.line)
		}
		fmt.Fprintln(w)
	}

	fmt.Fprintf(w, "  Modularity: %.2f\n", modularity)
}

// filterPackages selects packages to analyze based on args.
// With no args, returns all packages. Each arg is a directory or an
// import path, optionally ending in "/...", and also selects the packages
// below it. An arg that selects nothing is an error.
func filterPackages(ix *mast.Index, absDir string, args []string) ([]*mast.Package, error) {
	if len(args) == 0 {
		return ix.Pkgs, nil
	}
	selected := make(map[*mast.Package]bool)
	for _, arg := range args {
		prefix := strings.TrimSuffix(arg, "/...")
		dirPrefix := prefix
		if !filepath.IsAbs(dirPrefix) {
			dirPrefix = filepath.Join(absDir, dirPrefix)
		}
		matched := false
		for _, pkg := range ix.Pkgs {
			dir := packageDir(pkg)
			if dir == dirPrefix || strings.HasPrefix(dir, dirPrefix+string(filepath.Separator)) ||
				pkg.Path == prefix || strings.HasPrefix(pkg.Path, prefix+"/") {
				selected[pkg] = true
				matched = true
			}
		}
		if !matched {
			return nil, fmt.Errorf("no packages match %q", arg)
		}
	}
	var result []*mast.Package
	for _, pkg := range ix.Pkgs {
		if selected[pkg] {
			result = append(result, pkg)
		}
	}
	return result, nil
}

func packageDir(pkg *mast.Package) string {
	if len(pkg.Files) == 0 {
		return ""
	}
	return filepath.Dir(pkg.Files[0].Path)
}

type nodeEntry struct {
	label string
	kind  string
	file  string
	line  int
}

func sortedEntries(g *cluster.Graph, nodeIDs []int) []nodeEntry {
	entries := make([]nodeEntry, len(nodeIDs))
	for i, id := range nodeIDs {
		n := g.Nodes[id]
		entries[i] = nodeEntry{label: n.Label, kind: n.Kind, file: n.File, line: n.Line}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].file != entries[j].file {
			return entries[i].file < entries[j].file
		}
		return entries[i].line < entries[j].line
	})
	return entries
}

type methodInfo struct {
	name string
	file string
	line int
}

// Merge a method only when each production variant is declared beside
// its receiver. The group's first definition can be on another platform.
func methodWithType(typ, method *mast.Group) bool {
	for _, def := range method.Idents {
		if def.Kind != mast.IdentDef || def.File == nil || isTestFile(def.File.Path) {
			continue
		}
		if !slices.ContainsFunc(typ.Idents, func(id *mast.Ident) bool {
			return id.Kind == mast.IdentDef && id.File == def.File
		}) {
			return false
		}
	}
	return true
}

func collectMethods(ix *mast.Index, typeGrp *mast.Group, absDir string) []methodInfo {
	var methods []methodInfo
	for _, pkg := range ix.Pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Syntax.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Recv == nil {
					continue
				}
				if mast.ReceiverTypeName(fd.Recv) != typeGrp.Name {
					continue
				}
				methodGrp := ix.Group(fd.Name)
				if methodGrp == nil || methodGrp.Pkg != typeGrp.Pkg || isTestFile(file.Path) || !methodWithType(typeGrp, methodGrp) {
					continue
				}
				pos := physicalLocation(ix, absDir, fd.Name)
				methods = append(methods, methodInfo{
					name: fd.Name.Name,
					file: pos.File,
					line: pos.Line,
				})
			}
		}
	}
	sort.SliceStable(methods, func(i, j int) bool {
		if methods[i].file != methods[j].file {
			return methods[i].file < methods[j].file
		}
		return methods[i].line < methods[j].line
	})
	return methods
}

// buildGraph creates a weighted intra-package dependency graph.
// Only declarations within pkg become nodes. References to other packages
// are ignored, keeping the analysis focused on internal structure.
func buildGraph(ix *mast.Index, absDir string, pkg *mast.Package) (*cluster.Graph, map[int]*mast.Group) {
	type nodeInfo struct {
		id    int
		group *mast.Group
		label string
		kind  string
		file  string
		line  int
		// For types, collect AST decl nodes for methods too.
		declNodes []ast.Node
	}

	groupToNode := make(map[*mast.Group]int)
	var nodes []nodeInfo

	// Keep one node per group but count references from every build variant.
	add := func(name *ast.Ident, kind string, decl ast.Node) {
		grp := ix.Group(name)
		if grp == nil || !grp.IsPackageScope() {
			return
		}
		id, ok := groupToNode[grp]
		if !ok {
			id = len(nodes)
			groupToNode[grp] = id
			pos := physicalLocation(ix, absDir, name)
			nodes = append(nodes, nodeInfo{
				id: id, group: grp, label: name.Name, kind: kind,
				file: pos.File, line: pos.Line,
			})
		}
		nodes[id].declNodes = append(nodes[id].declNodes, decl)
	}
	for _, file := range pkg.Files {
		if isTestFile(file.Path) {
			continue
		}
		for _, decl := range file.Syntax.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.Name != "init" {
					add(d.Name, "func", d)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						add(s.Name, "type", s)
					case *ast.ValueSpec:
						for _, name := range s.Names {
							add(name, genDeclKind(d.Tok), s)
						}
					}
				}
			}
		}
	}

	// Second pass: handle methods.
	// Same-file methods merge into their receiver type's node (they're part
	// of the same concern). Cross-file methods become separate nodes with
	// a weighted edge to their type — this lets the algorithm detect when
	// a method like Plan.Apply belongs to a different concern than Plan itself.
	type deferredEdge struct{ from, to int }
	var methodEdges []deferredEdge

	for _, file := range pkg.Files {
		if isTestFile(file.Path) {
			continue
		}
		for _, decl := range file.Syntax.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv == nil {
				continue
			}
			methodGrp := ix.Group(fd.Name)
			if methodGrp == nil {
				continue
			}

			if id, ok := groupToNode[methodGrp]; ok {
				nodes[id].declNodes = append(nodes[id].declNodes, fd)
				continue
			}
			recvName := mast.ReceiverTypeName(fd.Recv)
			for _, ni := range nodes {
				if ni.kind != "type" || ni.label != recvName || ni.group.Pkg != methodGrp.Pkg {
					continue
				}
				if methodWithType(ni.group, methodGrp) {
					// Same file: merge into the type's node.
					groupToNode[methodGrp] = ni.id
					nodes[ni.id].declNodes = append(nodes[ni.id].declNodes, fd)
				} else {
					// Cross-file: create a separate node, link later.
					id := len(nodes)
					groupToNode[methodGrp] = id
					pos := physicalLocation(ix, absDir, fd.Name)
					nodes = append(nodes, nodeInfo{
						id:        id,
						group:     methodGrp,
						label:     recvName + "." + fd.Name.Name,
						kind:      "method",
						file:      pos.File,
						line:      pos.Line,
						declNodes: []ast.Node{fd},
					})
					methodEdges = append(methodEdges, deferredEdge{from: id, to: ni.id})
				}
				break
			}
		}
	}

	// Build the graph.
	g := cluster.NewGraph(len(nodes))
	for _, ni := range nodes {
		g.Nodes[ni.id] = cluster.Node{
			ID:    ni.id,
			Label: ni.label,
			Kind:  ni.kind,
			File:  ni.file,
			Line:  ni.line,
		}
	}

	// Add strong edges between cross-file methods and their receiver type.
	for _, me := range methodEdges {
		g.AddEdge(me.from, me.to, 2)
	}

	// Build edges by walking AST. Only intra-package references
	// (those that map to a node in groupToNode) become edges.
	// Each reference contributes weight 1, so heavily-used connections
	// are stronger than one-time references.
	for _, ni := range nodes {
		for _, declNode := range ni.declNodes {
			ast.Inspect(declNode, func(n ast.Node) bool {
				ident, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				ref := packageReference(ix, ident)
				if ref == nil {
					return true
				}
				targetNode, ok := groupToNode[ref]
				if !ok || targetNode == ni.id {
					return true
				}
				g.AddEdge(ni.id, targetNode, 1)
				return true
			})
		}
	}

	nodeGroups := make(map[int]*mast.Group, len(nodes))
	for _, ni := range nodes {
		nodeGroups[ni.id] = ni.group
	}

	return g, nodeGroups
}

func isTestFile(path string) bool {
	return strings.HasSuffix(filepath.Base(path), "_test.go")
}

// jsonResult describes the clusters of one package for --json output.
func (c *cmdCluster) jsonResult(pkg *mast.Package, g *cluster.Graph, stats []cluster.CommunityStat, modularity float64) any {
	type jsonDecl struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
		File string `json:"file"`
		Line int    `json:"line"`
	}
	type jsonCluster struct {
		ID       int        `json:"id"`
		Cohesion float64    `json:"cohesion"`
		Decls    []jsonDecl `json:"decls"`
	}
	type jsonResult struct {
		Package           string        `json:"package"`
		TotalDeclarations int           `json:"total_declarations"`
		TotalDependencies int           `json:"total_dependencies"`
		Modularity        float64       `json:"modularity"`
		Gamma             float64       `json:"gamma"`
		Clusters          []jsonCluster `json:"clusters"`
		Unclustered       []jsonDecl    `json:"unclustered"`
	}

	totalEdges := 0
	for _, adj := range g.Adj {
		totalEdges += len(adj)
	}

	result := jsonResult{
		Package:           pkg.Path,
		TotalDeclarations: g.NumNodes(),
		TotalDependencies: totalEdges / 2,
		Modularity:        modularity,
		Gamma:             c.gamma,
		// non-nil slices emit [] rather than null
		Clusters:    []jsonCluster{},
		Unclustered: []jsonDecl{},
	}

	decls := func(nodes []int) []jsonDecl {
		var ds []jsonDecl
		for _, e := range sortedEntries(g, nodes) {
			ds = append(ds, jsonDecl{Name: e.label, Kind: e.kind, File: e.file, Line: e.line})
		}
		return ds
	}
	// Number clusters like the text output: only those with two or more
	// declarations count, and the rest are unclustered.
	var singles []int
	for _, st := range stats {
		if st.Size < 2 {
			singles = append(singles, st.Nodes...)
			continue
		}
		result.Clusters = append(result.Clusters, jsonCluster{
			ID:       len(result.Clusters) + 1,
			Cohesion: st.Cohesion,
			Decls:    decls(st.Nodes),
		})
	}
	if stats == nil { // too small to cluster
		for i := range g.Nodes {
			singles = append(singles, i)
		}
	}
	result.Unclustered = append(result.Unclustered, decls(singles)...)
	return result
}

// writeRules emits gorelo move rule syntax, prefixing each name with
// qualifier.
func (c *cmdCluster) writeRules(w io.Writer, qualifier string, g *cluster.Graph, stats []cluster.CommunityStat) {
	clusterNum := 0
	used := make(map[string]bool)
	for _, st := range stats {
		if st.Size < 2 {
			continue
		}
		clusterNum++

		entries := sortedEntries(g, st.Nodes)

		// Name the target after the cluster's first type (or first
		// declaration), so each cluster gets a file of its own.
		main := entries[0]
		for _, e := range entries {
			if e.kind == "type" {
				main = e
				break
			}
		}
		name, _, _ := strings.Cut(main.label, ".")
		base := strings.ToLower(name)
		targetFile := path.Join(path.Dir(main.file), base+".go")
		if used[targetFile] { // Store and store lower to the same name
			targetFile = path.Join(path.Dir(main.file), base+"_"+strconv.Itoa(clusterNum)+".go")
		}
		used[targetFile] = true

		fmt.Fprintf(w, "# Cluster %d (cohesion: %.2f)\n", clusterNum, st.Cohesion)
		fmt.Fprintf(w, "%s <-\n", targetFile)
		for _, e := range entries {
			// Cross-file method nodes are labeled Type.Method, which is
			// also how rules spell them.
			fmt.Fprintf(w, "    %s%s\n", qualifier, e.label)
		}
		fmt.Fprintln(w)
	}
}
