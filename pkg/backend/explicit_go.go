package backend

import (
	"context"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	gotoken "go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/tools/go/gcexportdata"
)

type goImports struct {
	checked  map[string]*types.Package
	standard types.Importer
	local    map[string]bool
	gc       types.Importer
	exports  map[string]GoExport
}

func (g goImports) Import(name string) (*types.Package, error) {
	if p := g.checked[name]; p != nil {
		return p, nil
	}
	if name == "unsafe" {
		return types.Unsafe, nil
	}
	if g.gc != nil {
		if _, ok := g.exports[name]; !ok {
			return nil, fmt.Errorf("missing Go export for %s, re-export the model", name)
		}
		return g.gc.Import(name)
	}
	if !fs.ValidPath(name) || g.local[name] || strings.Contains(strings.Split(name, "/")[0], ".") || name == "C" {
		return nil, fmt.Errorf("missing Go dependency %s in compiler model", name)
	}
	// Never fall back to a workspace or another module in the user's GOPATH.
	if d, e := os.Stat(filepath.Join(runtime.GOROOT(), "src", name)); e != nil || !d.IsDir() {
		return nil, fmt.Errorf("not a standard library package: %s", name)
	}
	return g.standard.Import(name)
}

// A serial compilation pass shares only standard library types. Keep local
// package visibility isolated to the current target's declared dependencies.
type goStandard struct {
	packages map[string]*types.Package
	fset     *gotoken.FileSet
	standard types.Importer
	gc       types.Importer
}

func (m *ExplicitCompiler) goCalls(ctx context.Context, tasks []CompileTarget, files map[string]string) ([]CompilerCall, error) {
	if m.std == nil {
		fs := gotoken.NewFileSet()
		m.std = &goStandard{fset: fs, standard: importer.ForCompiler(fs, "source", nil), packages: map[string]*types.Package{}}
		m.std.gc = archiveImporter{m}
	}
	fset := m.std.fset
	imports := goImports{checked: map[string]*types.Package{}, standard: m.std.standard, local: map[string]bool{}}
	for _, t := range tasks {
		imports.local[t.Package] = true
	}
	var calls []CompilerCall
	for i, t := range tasks {
		if pkg := m.std.packages[t.Package]; i != len(tasks)-1 && pkg != nil && pkg.Complete() {
			imports.checked[t.Package] = pkg
			continue
		}
		imports.gc = nil
		if t.GoPlatform != "" {
			imports.gc = m.std.gc
			imports.exports = t.Exports
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var trees []*ast.File
		for _, f := range t.Files {
			tree, err := parser.ParseFile(fset, f, files[f], parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			trees = append(trees, tree)
		}
		config := types.Config{Importer: imports, Sizes: types.SizesFor("gc", runtime.GOARCH)}
		info := &types.Info{Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
		pkg, err := config.Check(t.Package, fset, trees, info)
		if err != nil {
			return nil, err
		}
		imports.checked[t.Package] = pkg
		m.std.packages[t.Package] = pkg
		if i != len(tasks)-1 {
			continue
		}
		location := func(name string, p gotoken.Pos) CallLocation {
			at := fset.PositionFor(p, false)
			return CallLocation{File: at.Filename, Name: name, Line: at.Line}
		}
		for _, tree := range trees {
			for _, decl := range tree.Decls {
				owner, ok := decl.(*ast.FuncDecl)
				if !ok || owner.Body == nil {
					continue
				}
				from := location(owner.Name.Name, owner.Name.Pos())
				ast.Inspect(owner.Body, func(n ast.Node) bool {
					if _, nested := n.(*ast.FuncLit); nested {
						return false
					}
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					expr := ast.Unparen(call.Fun)
					switch q := expr.(type) {
					case *ast.IndexExpr:
						expr = q.X
					case *ast.IndexListExpr:
						expr = q.X
					}
					var id *ast.Ident
					switch q := expr.(type) {
					case *ast.Ident:
						id = q
					case *ast.SelectorExpr:
						id = q.Sel
						if sel := info.Selections[q]; sel != nil {
							if _, iface := sel.Recv().Underlying().(*types.Interface); iface {
								return true
							}
						}
					default:
						return true
					}
					target, ok := info.Uses[id].(*types.Func)
					if !ok || target.Pkg() == nil || imports.checked[target.Pkg().Path()] != target.Pkg() {
						return true
					}
					at := fset.PositionFor(id.Pos(), false)
					calls = append(calls, CompilerCall{from, location(target.Name(), target.Pos()), fmt.Sprintf("%d:%d", at.Line, at.Column)})
					return true
				})
			}
		}
	}
	return calls, nil
}

type archiveImporter struct{ model *ExplicitCompiler }

func (a archiveImporter) Import(name string) (*types.Package, error) {
	s := a.model.std
	if p := s.packages[name]; p != nil && p.Complete() {
		return p, nil
	}
	f, err := a.model.OpenArchive(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader, err := gcexportdata.NewReader(f)
	if err != nil {
		return nil, err
	}
	return gcexportdata.Read(reader, s.fset, s.packages, name)
}
