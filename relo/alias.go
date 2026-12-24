package relo

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"go/version"
	"slices"
	"strings"

	"github.com/loov/gorelo/mast"
)

// aliasResult holds generated stubs and warnings.
type aliasResult struct {
	Stubs    []string
	Warnings Warnings
}

// Only moves that leave a source file and keep the calling convention
// can have stubs. Include vars here so generation can warn about them.
func (cc *compileCtx) stubCandidate(rr *resolvedRelo) bool {
	return cc.opts.stubsEnabled() && rr.isCrossPackageMove() && !cc.fileMoveSourcePaths[rr.File.Path] &&
		!rr.Relo.Detach && rr.Relo.MethodOf == "" && rr.Group.Kind.HasStub()
}

func (cc *compileCtx) hasStub(rr *resolvedRelo) bool {
	return cc.stubCandidate(rr) && rr.Group.Kind != mast.ObjectVar
}

// checkGenericStubs returns an error when @stubs would leave a generic
// type alias in a module whose go directive is older than 1.24, the
// first release that accepts them by default.
func checkGenericStubs(cc *compileCtx) error {
	if !cc.opts.stubsEnabled() {
		return nil
	}
	for _, rr := range cc.resolved {
		if rr.Group.Kind != mast.ObjectTypeName || !cc.hasStub(rr) || rr.File.Pkg == nil || rr.File.Pkg.GoVersion == "" {
			continue
		}
		v := rr.File.Pkg.GoVersion
		if version.Compare("go"+v, "go1.24") >= 0 {
			continue
		}
		gd, ok := rr.enclosingDecl().(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name == rr.DefIdent.Ident && ts.TypeParams != nil {
				return fmt.Errorf("cannot leave a stub for generic type %q: generic type aliases need go 1.24, the module has go %s; raise the go directive or move without @stubs",
					rr.Group.Name, v)
			}
		}
	}
	return nil
}

// generateAliases generates //go:fix inline stubs for cross-package moves.
func (cc *compileCtx) generateAliases(rrs []*resolvedRelo, targetPath string) aliasResult {
	var result aliasResult
	pkgQualifier := packageNameForImport(cc.ix, targetPath)
	params, shadowed := stubParams(rrs)
	for _, rr := range rrs {
		if rr.Group.Kind == mast.ObjectVar {
			continue
		}
		// Reuse an import of the target under a name no parameter
		// shadows before adding one under an alias.
		entry := importEntry{Path: targetPath}
		ic := cc.imports.ensureFile(rr.File.Path)
		loadExistingImports(ic, cc.ix, rr.File.Path)
		_, reuse := ic.localNameOf(targetPath, shadowed)
		forced := shadowed[pkgQualifier] && !reuse
		if forced {
			entry.Alias = "_" + pkgQualifier
		}
		name := addImportEntryAt(cc.imports, cc.ix, rr.File.Path, entry, shadowed)
		if forced {
			result.Warnings.Addf("parameter name %q shadows target package; using import alias %q in stubs",
				pkgQualifier, name)
		}
		pkgQualifier = name
		break
	}

	for _, rr := range rrs {
		switch rr.Group.Kind {
		case mast.ObjectTypeName:
			result.Stubs = append(result.Stubs, cc.generateTypeAlias(rr, pkgQualifier))
		case mast.ObjectFunc:
			result.Stubs = append(result.Stubs, cc.generateFuncAlias(rr, pkgQualifier, params[rr]))
		case mast.ObjectConst:
			result.Stubs = append(result.Stubs, fmt.Sprintf("//go:fix inline\nconst %s = %s.%s",
				rr.Group.Name, pkgQualifier, rr.TargetName))
		case mast.ObjectVar:
			// A var stub would be a copy, not an alias: code using the
			// old name would read and write separate state. Consumers
			// are rewritten to the new location instead.
			result.Warnings.Addf("no stub for var %q: Go cannot alias a var, so its uses now refer to %s.%s",
				rr.Group.Name, pkgQualifier, rr.TargetName)
		}
	}

	return result
}

// Choose forwarding names before allocating the import they could
// shadow. A generated name avoids the names of its own function; the
// returned set holds the names of every stub.
func stubParams(rrs []*resolvedRelo) (map[*resolvedRelo][]string, map[string]bool) {
	params := make(map[*resolvedRelo][]string)
	all := make(map[string]bool)
	for _, rr := range rrs {
		if gd, ok := rr.enclosingDecl().(*ast.GenDecl); ok && rr.Group.Kind == mast.ObjectTypeName {
			if ts, ok := findSpecForIdent(gd, rr.DefIdent.Ident).(*ast.TypeSpec); ok {
				for _, name := range fieldNames(ts.TypeParams) {
					all[name] = true
				}
			}
			continue
		}
		fd, ok := rr.enclosingDecl().(*ast.FuncDecl)
		if !ok {
			continue
		}
		names := make(map[string]bool)
		for _, fields := range []*ast.FieldList{fd.Type.TypeParams, fd.Type.Params, fd.Type.Results} {
			for _, name := range fieldNames(fields) {
				names[name] = true
			}
		}
		if fd.Type.Params != nil {
			for _, field := range fd.Type.Params.List {
				for i := range max(1, len(field.Names)) {
					name := "_"
					if len(field.Names) != 0 {
						name = field.Names[i].Name
					}
					if name == "_" {
						name = fmt.Sprintf("p%d", len(params[rr]))
						for names[name] {
							name = "_" + name
						}
						names[name] = true
					}
					params[rr] = append(params[rr], name)
				}
			}
		}
		for name := range names {
			all[name] = true
		}
	}
	return params, all
}

// A blank parameter still needs a name in the forwarding instantiation.
// Avoid shadowing names used anywhere in the signature or the import.
func stubTypeNames(fl *ast.FieldList, signature ast.Node, qualifier string) []string {
	names := fieldNames(fl)
	if !slices.Contains(names, "_") {
		return names
	}
	used := map[string]bool{qualifier: true}
	for node := range ast.Preorder(signature) {
		if id, ok := node.(*ast.Ident); ok {
			used[id.Name] = true
		}
	}
	for i, name := range names {
		if name != "_" {
			continue
		}
		candidate := fmt.Sprintf("T%d", i)
		for used[candidate] {
			candidate = "_" + candidate
		}
		names[i] = candidate
		used[candidate] = true
	}
	return names
}

func (cc *compileCtx) generateTypeAlias(rr *resolvedRelo, targetPkgName string) string {
	// Check for type parameters.
	if gd, ok := rr.enclosingDecl().(*ast.GenDecl); ok {
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name != rr.DefIdent.Ident {
				continue
			}
			if ts.TypeParams != nil && len(ts.TypeParams.List) > 0 {
				names := stubTypeNames(ts.TypeParams, ts, targetPkgName)
				paramsDef := cc.formatFieldList(rr.File, ts.TypeParams, names)
				// A lone parameter can look like an array length,
				// e.g. [P *Q]. Let gofmt remove redundant commas.
				if len(names) == 1 {
					switch ts.TypeParams.List[0].Type.(type) {
					case *ast.StarExpr, *ast.BinaryExpr, *ast.ParenExpr:
						paramsDef += ","
					}
				}
				paramsUse := strings.Join(names, ", ")
				return fmt.Sprintf("//go:fix inline\ntype %s[%s] = %s.%s[%s]",
					rr.Group.Name, paramsDef, targetPkgName, rr.TargetName, paramsUse)
			}
		}
	}
	return fmt.Sprintf("//go:fix inline\ntype %s = %s.%s",
		rr.Group.Name, targetPkgName, rr.TargetName)
}

func (cc *compileCtx) generateFuncAlias(rr *resolvedRelo, targetPkgName string, params []string) string {
	// A func is always declared by a FuncDecl.
	fd := rr.enclosingDecl().(*ast.FuncDecl)

	var buf bytes.Buffer
	buf.WriteString("//go:fix inline\nfunc ")
	buf.WriteString(rr.Group.Name)
	typeNames := stubTypeNames(fd.Type.TypeParams, fd.Type, targetPkgName)

	if fd.Type.TypeParams != nil && len(fd.Type.TypeParams.List) > 0 {
		buf.WriteString("[")
		buf.WriteString(cc.formatFieldList(rr.File, fd.Type.TypeParams, typeNames))
		buf.WriteString("]")
	}

	buf.WriteString("(")
	buf.WriteString(cc.formatFieldList(rr.File, fd.Type.Params, params))
	buf.WriteString(")")

	hasResults := fd.Type.Results != nil && len(fd.Type.Results.List) > 0
	if hasResults {
		results := cc.formatFieldList(rr.File, fd.Type.Results, nil)
		if len(fd.Type.Results.List) > 1 || (len(fd.Type.Results.List) == 1 && len(fd.Type.Results.List[0].Names) > 0) {
			buf.WriteString(" (")
			buf.WriteString(results)
			buf.WriteString(")")
		} else {
			buf.WriteString(" ")
			buf.WriteString(results)
		}
	}

	buf.WriteString(" { ")
	if hasResults {
		buf.WriteString("return ")
	}
	buf.WriteString(targetPkgName)
	buf.WriteString(".")
	buf.WriteString(rr.TargetName)

	if fd.Type.TypeParams != nil && len(fd.Type.TypeParams.List) > 0 {
		buf.WriteString("[")
		buf.WriteString(strings.Join(typeNames, ", "))
		buf.WriteString("]")
	}

	buf.WriteString("(")
	buf.WriteString(strings.Join(params, ", "))
	if len(params) > 0 {
		fields := fd.Type.Params.List
		if _, ok := fields[len(fields)-1].Type.(*ast.Ellipsis); ok {
			buf.WriteString("...")
		}
	}
	buf.WriteString(") }")

	return buf.String()
}

// fieldNames returns the declared names of fl in order, or nil for a
// nil list.
func fieldNames(fl *ast.FieldList) []string {
	if fl == nil {
		return nil
	}
	var names []string
	for _, field := range fl.List {
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	return names
}

func (cc *compileCtx) formatFieldList(file *mast.File, fl *ast.FieldList, params []string) string {
	var parts []string
	for _, field := range fl.List {
		text := cc.stubType(file, field.Type)
		if len(params) > 0 {
			n := max(1, len(field.Names))
			text = strings.Join(params[:n], ", ") + " " + text
			params = params[n:]
		} else if len(field.Names) > 0 {
			var names []string
			for _, name := range field.Names {
				names = append(names, name.Name)
			}
			text = strings.Join(names, ", ") + " " + text
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, ", ")
}

// stubType applies renames and consumer qualifier changes to
// a copy of the signature. A moved type with its own stub is still
// available under its original name.
func (cc *compileCtx) stubType(file *mast.File, expr ast.Expr) string {
	tf := cc.ix.Fset.File(expr.Pos())
	src := fileContent(file)
	var buf strings.Builder
	start := tf.Offset(expr.Pos())
	for n := range ast.Preorder(expr) {
		id, ok := n.(*ast.Ident)
		if !ok {
			continue
		}
		g := cc.ix.Group(id)
		name := cc.targetNames[g]
		if name == "" {
			continue
		}
		from := tf.Offset(id.Pos())
		if rr := cc.relocationFor(g, file); rr != nil && rr.isCrossPackageMove() {
			if use := g.FindIdent(id, mast.IdentUse); use != nil {
				qualifier, rewrite := cc.consumerQualifier(rr, use)
				if !rewrite {
					continue
				}
				if use.Qualifier != nil {
					from = tf.Offset(use.Qualifier.Pos())
				}
				if qualifier != "" {
					name = qualifier + "." + name
				}
			}
		} else if name == id.Name {
			continue
		}
		buf.Write(src[start:from])
		buf.WriteString(name)
		start = tf.Offset(id.End())
	}
	if buf.Len() == 0 {
		return nodeString(expr, cc.ix.Fset)
	}
	buf.Write(src[start:tf.Offset(expr.End())])
	return buf.String()
}

// nodeString prints a node of a parsed file. Such a node always
// prints, so an error means a bug in the caller.
func nodeString(node ast.Node, fset *token.FileSet) string {
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, node); err != nil {
		panic(fmt.Sprintf("printing %T: %v", node, err))
	}
	return buf.String()
}
