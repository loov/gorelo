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
	for _, rr := range rrs {
		if rr.Group.Kind == mast.ObjectVar {
			continue
		}
		entry := importEntry{Path: targetPath}
		shadowed := stubParams(rrs)
		if shadowed[pkgQualifier] {
			entry.Alias = "_" + pkgQualifier
		}
		name := addImportEntryAt(cc.imports, cc.ix, rr.File.Path, entry, shadowed)
		if shadowed[pkgQualifier] {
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
			result.Stubs = append(result.Stubs, generateFuncAlias(rr, pkgQualifier, fset))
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

// stubParams lists names in scope at a stub's forwarding call.
func stubParams(rrs []*resolvedRelo) map[string]bool {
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
	return names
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

func generateFuncAlias(rr *resolvedRelo, targetPkgName string, fset *token.FileSet) string {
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
	buf.WriteString(formatFieldList(fd.Type.Params, fset, true))
	buf.WriteString(")")

	hasResults := fd.Type.Results != nil && len(fd.Type.Results.List) > 0
	if hasResults {
		results := formatFieldList(fd.Type.Results, fset, false)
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
	buf.WriteString(paramNames(fd.Type.Params))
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

// formatFieldList formats an ast.FieldList as a comma-separated
// string. When nameUnnamed is true, unnamed or underscore parameters
// get synthetic names (p0, p1, …) so the output is valid in a
// function signature that needs to forward arguments by name.
func formatFieldList(fl *ast.FieldList, fset *token.FileSet, nameUnnamed bool) string {
	if fl == nil || len(fl.List) == 0 {
		return ""
	}
	var parts []string
	paramIdx := 0
	for _, field := range fl.List {
		typeStr := nodeString(field.Type, fset)
		if len(field.Names) == 0 {
			if nameUnnamed {
				name := fmt.Sprintf("p%d", paramIdx)
				parts = append(parts, name+" "+typeStr)
			} else {
				parts = append(parts, typeStr)
			}
			paramIdx++
		} else {
			names := make([]string, len(field.Names))
			for i, n := range field.Names {
				if nameUnnamed && n.Name == "_" {
					names[i] = fmt.Sprintf("p%d", paramIdx)
				} else {
					names[i] = n.Name
				}
				paramIdx++
			}
			parts = append(parts, strings.Join(names, ", ")+" "+typeStr)
		}
	}
	return strings.Join(parts, ", ")
}

func paramNames(fl *ast.FieldList) string {
	if fl == nil || len(fl.List) == 0 {
		return ""
	}
	var names []string
	paramIdx := 0
	for _, field := range fl.List {
		isVariadic := false
		if _, ok := field.Type.(*ast.Ellipsis); ok {
			isVariadic = true
		}
		if len(field.Names) == 0 {
			name := fmt.Sprintf("p%d", paramIdx)
			paramIdx++
			if isVariadic {
				names = append(names, name+"...")
			} else {
				names = append(names, name)
			}
		} else {
			for _, n := range field.Names {
				name := n.Name
				if name == "_" {
					name = fmt.Sprintf("p%d", paramIdx)
				}
				if isVariadic {
					names = append(names, name+"...")
				} else {
					names = append(names, name)
				}
				paramIdx++
			}
		}
	}
	return strings.Join(names, ", ")
}

func nodeString(node ast.Node, fset *token.FileSet) string {
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, node); err != nil {
		return "<error>"
	}
	return buf.String()
}
