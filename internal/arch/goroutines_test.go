package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// goroutines are the functions that start a goroutine, with how many, and who
// waits for each or which job repeats its work.
var goroutines = map[string]struct {
	n     int
	owner string
}{
	"cmd/hardcount-docs-run/shell.go startShell":                               {2, "the docs runner ends its shell"},
	"cmd/hardcount/main.go serve":                                              {6, "the process: shutdown waits 30 seconds for the workers"},
	"internal/api/middleware/audit_detector.go AuditUncoveredMutationsByRoute": {1, "its caller drains it"},
	"internal/billing/scheduler.go Scheduler.Start":                            {2, "Start waits for both"},
	"internal/platform/leader/manager.go Manager.startHeartbeat":               {1, "heartbeat.stop waits for it"},
	"internal/tenantstripe/service.go Service.startPostConnectRetry":           {1, "nobody: the tax retry sweep lists the same invoices"},
	"internal/webhook/service.go Service.RetryPendingDeliveries":               {1, "the pass waits for its rows"},
	"internal/webhook/service.go Service.spawnAttempts":                        {1, "nobody: the retry worker takes the row when its birth lease ends"},
}

func TestGoroutines_EachHasAnOwner(t *testing.T) {
	found := map[string]int{}
	walkGo(t, func(rel string, f *ast.File) {
		eachFunc(f, func(name string, decl ast.Decl) {
			ast.Inspect(decl, func(n ast.Node) bool {
				if _, ok := n.(*ast.GoStmt); ok {
					found[rel+" "+name]++
				}
				return true
			})
		})
	})
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if goroutines[key].n != found[key] {
			t.Errorf("%s: starts %d goroutines, %d listed in goroutines; list each with who waits for it, or which job repeats its work", key, found[key], goroutines[key].n)
		}
	}
	for key := range goroutines {
		if found[key] == 0 {
			t.Errorf("%s: listed in goroutines but starts none; remove it", key)
		}
	}
}

// eachFunc calls fn with every declaration of the file and its name: "Func",
// "Type.Method", or "" for one that is not a function.
func eachFunc(f *ast.File, fn func(name string, decl ast.Decl)) {
	for _, decl := range f.Decls {
		name := ""
		if fd, ok := decl.(*ast.FuncDecl); ok {
			name = fd.Name.Name
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				recv := fd.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				name = dotted(recv) + "." + name
			}
		}
		fn(name, decl)
	}
}

// walkGo calls fn with every production Go file of internal and cmd.
func walkGo(t *testing.T, fn func(rel string, f *ast.File)) {
	t.Helper()
	root := repoRoot(t)
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") || strings.Contains(p, "/testutil/") {
				return err
			}
			f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			fn(filepath.ToSlash(rel), f)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
