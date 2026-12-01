package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The cancel of every run.Detach, run.Limit and run.Record is called, deferred or handed
// on: without it the context and its timer stay until the limit, 11 minutes for
// a request. go vet checks this for package context only.
func TestRunCancels_AreUsed(t *testing.T) {
	root := repoRoot(t)
	dirs := map[string][]*ast.File{}
	names := map[*ast.File]string{}
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			names[f], err = filepath.Rel(root, p)
			dirs[filepath.Dir(p)] = append(dirs[filepath.Dir(p)], f)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sites := 0
	for _, files := range dirs {
		// makers are the package's functions that hand such a context on.
		makers := map[string]bool{}
		for _, f := range files {
			for _, fd := range funcs(f) {
				ast.Inspect(fd, func(n ast.Node) bool {
					if r, ok := n.(*ast.ReturnStmt); ok && len(r.Results) == 1 && runCall(f, r.Results[0], nil) {
						makers[fd.Name.Name] = true
					}
					return true
				})
			}
		}
		for _, f := range files {
			for _, fd := range funcs(f) {
				uses := map[string]int{}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok {
						uses[id.Name]++
					}
					return true
				})
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					a, ok := n.(*ast.AssignStmt)
					if !ok || len(a.Rhs) != 1 || !runCall(f, a.Rhs[0], makers) {
						return true
					}
					sites++
					if id, ok := a.Lhs[len(a.Lhs)-1].(*ast.Ident); !ok || len(a.Lhs) != 2 || id.Name == "_" || uses[id.Name] < 2 {
						t.Errorf("%s %s: the cancel of a run is not used; defer it", names[f], fd.Name.Name)
					}
					return true
				})
			}
		}
	}
	if sites < 20 {
		t.Errorf("found %d runs, want the 20 or more there are: the test no longer sees them", sites)
	}
}

func funcs(f *ast.File) []*ast.FuncDecl {
	var out []*ast.FuncDecl
	for _, decl := range f.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Body != nil {
			out = append(out, fd)
		}
	}
	return out
}

// runCall reports whether e calls the run package, under any import name, or
// one of makers.
func runCall(f *ast.File, e ast.Expr, makers map[string]bool) bool {
	c, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	switch fn := c.Fun.(type) {
	case *ast.Ident:
		return makers[fn.Name]
	case *ast.SelectorExpr:
		if makers[fn.Sel.Name] {
			return true
		}
		x, ok := fn.X.(*ast.Ident)
		if !ok || (fn.Sel.Name != "Detach" && fn.Sel.Name != "Record" && fn.Sel.Name != "Limit") {
			return false
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if !strings.HasSuffix(path, "internal/platform/run") {
				continue
			}
			name := "run"
			if imp.Name != nil {
				name = imp.Name.Name
			}
			return x.Name == name
		}
	}
	return false
}
