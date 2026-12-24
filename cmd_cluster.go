package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"io"
	"math"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/zeebo/clingy"

	"github.com/loov/gorelo/cluster"
	"github.com/loov/gorelo/mast"
	"github.com/loov/gorelo/rules"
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

	var generated strings.Builder
	// --json emits a single array holding one object per package.
	jsonResults := []any{}
	used := make(map[string]bool)
	if c.rulesOut {
		for file := range ix.FilesByPath {
			used[strings.ToLower(relPath(absDir, file))] = true
		}
	}
	first := true
	for _, pkg := range pkgs {
		g, methods := buildGraph(ix, absDir, pkg)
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
				fmt.Fprintln(&generated)
			}
			first = false
			// Bare names are ambiguous once another package in the module
			// declares the same name, so qualify them with the package.
			qualifier := ""
			if len(ix.Pkgs) > 1 {
				rel := relPath(absDir, packageDir(pkg))
				// A colon keeps dots in the last directory component literal.
				qualifier = "./" + rel + ":"
			}
			if err := c.writeRules(&generated, qualifier, g, stats, used, pkg, absDir); err != nil {
				return err
			}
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

		c.writeText(w, pkg, g, methods, stats, modularity, absDir)
	}

	if c.jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(jsonResults)
	}
	if c.rulesOut {
		if _, err := rules.Parse("cluster --rules", []byte(generated.String())); err != nil {
			return fmt.Errorf("cannot write cluster rules: %w", err)
		}
		_, err := io.WriteString(w, generated.String())
		return err
	}
	return nil
}

func (c *cmdCluster) writeText(w io.Writer, pkg *mast.Package, g *cluster.Graph, methods map[int][]methodInfo, stats []cluster.CommunityStat, modularity float64, absDir string) {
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
			for _, m := range methods[nodeID] {
				fmt.Fprintf(w, "    %-7s %-30s %s:%d\n", "method", g.Nodes[nodeID].Label+"."+m.name, m.file, m.line)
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
		dirPrefix = filepath.Clean(dirPrefix)
		if real, err := filepath.EvalSymlinks(dirPrefix); err == nil {
			dirPrefix = real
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

// buildGraph creates a weighted intra-package dependency graph.
// Only declarations within pkg become nodes. References to other packages
// are ignored, keeping the analysis focused on internal structure.
func buildGraph(ix *mast.Index, absDir string, pkg *mast.Package) (*cluster.Graph, map[int][]methodInfo) {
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
				for name, spec := range namedSpecs(d) {
					add(name, genDeclKind(d.Tok), spec)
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
		node := &g.Nodes[ni.id]
		node.Label, node.Kind = ni.label, ni.kind
		node.File, node.Line = ni.file, ni.line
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

	// The type node already holds every method merged into it.
	methods := make(map[int][]methodInfo)
	for _, ni := range nodes {
		if ni.kind != "type" {
			continue
		}
		for _, decl := range ni.declNodes {
			if fd, ok := decl.(*ast.FuncDecl); ok {
				pos := physicalLocation(ix, absDir, fd.Name)
				methods[ni.id] = append(methods[ni.id], methodInfo{name: fd.Name.Name, file: pos.File, line: pos.Line})
			}
		}
		ms := methods[ni.id]
		sort.SliceStable(ms, func(i, j int) bool {
			if ms[i].file != ms[j].file {
				return ms[i].file < ms[j].file
			}
			return ms[i].line < ms[j].line
		})
	}
	return g, methods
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

// A graph node spans build variants, while each variant moves separately.
// Conversely, all names in a value spec must move together. Assign such
// specs to the first cluster that mentions any of their names.
type moveUnit struct {
	file   *mast.File
	labels []string
}

func moveUnits(pkg *mast.Package) map[string][]*moveUnit {
	units := make(map[string][]*moveUnit)
	add := func(u *moveUnit, label string) {
		if label == "_" {
			return
		}
		u.labels = append(u.labels, label)
		units[label] = append(units[label], u)
	}
	for _, file := range pkg.Files {
		if isTestFile(file.Path) {
			continue
		}
		for _, decl := range file.Syntax.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				label := d.Name.Name
				if d.Recv != nil {
					label = mast.ReceiverTypeName(d.Recv) + "." + label
				}
				add(&moveUnit{file: file}, label)
			case *ast.GenDecl:
				// A blank-only spec cannot be named by a rule. Moving
				// the other specs can change iota or implicit values.
				if d.Tok == token.CONST && slices.ContainsFunc(d.Specs, func(spec ast.Spec) bool {
					v := spec.(*ast.ValueSpec)
					return !slices.ContainsFunc(v.Names, func(id *ast.Ident) bool { return id.Name != "_" })
				}) {
					continue
				}
				// Keep const blocks intact for implicit values and iota.
				var u *moveUnit
				for _, spec := range d.Specs {
					if u == nil || d.Tok != token.CONST {
						u = &moveUnit{file: file}
					}
					switch s := spec.(type) {
					case *ast.TypeSpec:
						add(u, s.Name.Name)
					case *ast.ValueSpec:
						for _, n := range s.Names {
							add(u, n.Name)
						}
					}
				}
			}
		}
	}
	return units
}

// writeRules emits gorelo move rule syntax, prefixing each name with
// qualifier.
func (c *cmdCluster) writeRules(w io.Writer, qualifier string, g *cluster.Graph, stats []cluster.CommunityStat, used map[string]bool, pkg *mast.Package, absDir string) error {
	units := moveUnits(pkg)
	emitted := make(map[*moveUnit]bool)
	clusterNum := 0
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
		// A declaration name must not make a file ignored, test-only
		// or restricted to one platform.
		if strings.HasPrefix(base, "_") {
			base = "cluster" + base
		}
		if isTestFile(base+".go") || mast.BuildTag(base+".go", nil) != "" || !filepath.IsLocal(base+".go") {
			base += "_cluster"
		}
		var tags []string
		byTag := make(map[string][]string)
		for _, e := range entries {
			for _, u := range units[e.label] {
				if emitted[u] {
					continue
				}
				emitted[u] = true
				tag := u.file.BuildTag
				if _, ok := byTag[tag]; !ok {
					tags = append(tags, tag)
				}
				prefix := qualifier
				if tag != "" {
					prefix = "./" + relPath(absDir, u.file.Path) + ":"
				}
				if strings.IndexFunc(prefix, unicode.IsSpace) >= 0 {
					return fmt.Errorf("cannot write a rule with whitespace in source %q", prefix)
				}
				for _, label := range u.labels {
					byTag[tag] = append(byTag[tag], prefix+label)
				}
			}
		}
		if len(tags) == 0 {
			continue
		}
		fmt.Fprintf(w, "# Cluster %d (cohesion: %.2f)\n", clusterNum, st.Cohesion)
		for _, tag := range tags {
			dir := path.Dir(main.file)
			targetFile := path.Join(dir, base+".go")
			for n := clusterNum; used[strings.ToLower(targetFile)]; n++ {
				targetFile = path.Join(dir, base+"_"+strconv.Itoa(n)+".go")
			}
			if strings.IndexFunc(targetFile, unicode.IsSpace) >= 0 {
				return fmt.Errorf("cannot write a rule with whitespace in destination %q", targetFile)
			}
			used[strings.ToLower(targetFile)] = true

			fmt.Fprintf(w, "%s <-\n", targetFile)
			for _, label := range byTag[tag] {
				fmt.Fprintf(w, "    %s\n", label)
			}
			fmt.Fprintln(w)
		}
	}
	return nil
}
