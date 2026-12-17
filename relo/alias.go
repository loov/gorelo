package relo

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"go/version"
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
	fset := cc.ix.Fset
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
			result.Stubs = append(result.Stubs, generateTypeAlias(rr, pkgQualifier, fset))
		case mast.ObjectFunc:
			result.Stubs = append(result.Stubs, generateFuncAlias(rr, pkgQualifier, fset, params[rr]))
		case mast.ObjectConst:
			result.Stubs = append(result.Stubs, fmt.Sprintf("//go:fix inline\nconst %s = %s.%s",
				rr.Group.Name, pkgQualifier, rr.TargetName))
		case mast.ObjectVar:
			// A var stub would be a copy, not an alias: code using the
			// old name would read and write separate state. Consumers
			// are rewritten to the new location instead.
			result.Warnings.Addf("no stub for var %q: Go cannot alias a var, so its uses now refer to %s.%s",
				rr.Group.Name, pkgQualifier, rr.TargetName)
		case mast.ObjectMethod:
			// Methods follow receiver type alias; no separate stub.
		}
	}

	return result
}

// Choose forwarding names before allocating the import they could shadow.
func stubParams(rrs []*resolvedRelo) (map[*resolvedRelo][]string, map[string]bool) {
	params := make(map[*resolvedRelo][]string)
	names := make(map[string]bool)
	for _, rr := range rrs {
		fd, ok := rr.enclosingDecl().(*ast.FuncDecl)
		if !ok {
			continue
		}
		for _, fields := range []*ast.FieldList{fd.Type.TypeParams, fd.Type.Params, fd.Type.Results} {
			if fields != nil {
				for _, field := range fields.List {
					for _, name := range field.Names {
						names[name.Name] = true
					}
				}
			}
		}
	}
	for _, rr := range rrs {
		fd, ok := rr.enclosingDecl().(*ast.FuncDecl)
		if !ok || fd.Type.Params == nil {
			continue
		}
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
	return params, names
}

func generateTypeAlias(rr *resolvedRelo, targetPkgName string, fset *token.FileSet) string {
	// Check for type parameters.
	if gd, ok := rr.enclosingDecl().(*ast.GenDecl); ok {
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name != rr.DefIdent.Ident {
				continue
			}
			if ts.TypeParams != nil && len(ts.TypeParams.List) > 0 {
				paramsDef := formatTypeParams(ts.TypeParams, fset)
				var names []string
				for _, field := range ts.TypeParams.List {
					for _, name := range field.Names {
						names = append(names, name.Name)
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

func generateFuncAlias(rr *resolvedRelo, targetPkgName string, fset *token.FileSet, params []string) string {
	fd, ok := rr.enclosingDecl().(*ast.FuncDecl)
	if !ok {
		return fmt.Sprintf("// TODO: alias for %s", rr.Group.Name)
	}

	var buf bytes.Buffer
	buf.WriteString("//go:fix inline\nfunc ")
	buf.WriteString(rr.Group.Name)

	// B2: Handle type parameters for generic functions.
	if fd.Type.TypeParams != nil && len(fd.Type.TypeParams.List) > 0 {
		buf.WriteString("[")
		buf.WriteString(formatTypeParams(fd.Type.TypeParams, fset))
		buf.WriteString("]")
	}

	buf.WriteString("(")
	buf.WriteString(formatFieldList(fd.Type.Params, fset, params))
	buf.WriteString(")")

	hasResults := fd.Type.Results != nil && len(fd.Type.Results.List) > 0
	if hasResults {
		results := formatFieldList(fd.Type.Results, fset, nil)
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

	// B2: Include type arguments in the forwarding call.
	if fd.Type.TypeParams != nil && len(fd.Type.TypeParams.List) > 0 {
		buf.WriteString("[")
		buf.WriteString(typeParamNames(fd.Type.TypeParams))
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

// typeParamNames extracts just the names (no constraints) from a type parameter list.
func typeParamNames(fl *ast.FieldList) string {
	var names []string
	for _, field := range fl.List {
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	return strings.Join(names, ", ")
}

func formatTypeParams(fl *ast.FieldList, fset *token.FileSet) string {
	var parts []string
	for _, field := range fl.List {
		typeStr := nodeString(field.Type, fset)
		names := make([]string, len(field.Names))
		for i, n := range field.Names {
			names[i] = n.Name
		}
		parts = append(parts, strings.Join(names, ", ")+" "+typeStr)
	}
	return strings.Join(parts, ", ")
}

func formatFieldList(fl *ast.FieldList, fset *token.FileSet, params []string) string {
	var parts []string
	for _, field := range fl.List {
		text := nodeString(field.Type, fset)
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

func nodeString(node ast.Node, fset *token.FileSet) string {
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, node); err != nil {
		return "<error>"
	}
	return buf.String()
}
