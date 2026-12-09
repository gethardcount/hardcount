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

// goroutines are the statements that start one, by function in the order of its
// text, with who waits for it, which job repeats its work, or who has to.
var goroutines = map[string][]string{
	"cmd/hardcount-docs-run/shell.go startShell": {
		"startShell's reader: it ends with the shell",
		"close waits for it",
	},
	"cmd/hardcount/main.go serve": {
		"the billing job: shutdown waits for workers",
		"the webhook retry worker: shutdown waits for workers",
		"the credit warning job: shutdown waits for workers",
		"the webhook dispatcher: shutdown waits for workers",
		"the email dispatcher: shutdown waits for workers",
		"the listener: the HTTP shutdown ends it",
		"the shutdown's own wait for workers, with a limit",
	},
	"internal/api/middleware/audit_detector.go AuditUncoveredMutationsByRoute": {"the function drains it"},
	"internal/gate/gate.go Service.startRead":                                  {"it only reads; the next ask reads again"},
	"internal/gate/warning.go Warner.runAccount":                               {"runAccount waits for it"},
	"internal/platform/leader/manager.go Manager.startHeartbeat":               {"heartbeat.stop waits for it"},
	"internal/tenantstripe/service.go Service.startPostConnectRetry": {
		"the tax retry sweep repeats provider_not_configured; provider_auth waits for Retry tax or the next connect",
	},
	"internal/webhook/service.go Service.RetryPendingDeliveries": {"the pass waits for its rows"},
	"internal/webhook/service.go Service.spawnAttempts":          {"the retry worker takes the row when its birth lease ends"},
}

// A statement that starts a goroutine is a go statement, a WaitGroup's or a
// group's Go, or an AfterFunc of time or context.
func TestGoroutines_EachHasAnOwner(t *testing.T) {
	found := map[string]int{}
	walkGo(t, func(rel string, f *ast.File) {
		eachFunc(f, func(name string, decl ast.Decl) {
			ast.Inspect(decl, func(n ast.Node) bool {
				if startsGoroutine(n) {
					found[rel+" "+name]++
				}
				return true
			})
		})
	})
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if len(goroutines[key]) != found[key] {
			t.Errorf("%s: starts %d goroutines, %d listed in goroutines; list each with who waits for it, or which job repeats its work", key, found[key], len(goroutines[key]))
		}
	}
	for key, owners := range goroutines {
		if found[key] == 0 {
			t.Errorf("%s: listed in goroutines but starts none; remove it", key)
		}
		if slices.Contains(owners, "") {
			t.Errorf("%s: a goroutine is listed with no owner", key)
		}
	}
}

func startsGoroutine(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.GoStmt:
		return true
	case *ast.CallExpr:
		sel, ok := n.Fun.(*ast.SelectorExpr)
		return ok && (sel.Sel.Name == "AfterFunc" || sel.Sel.Name == "Go" && len(n.Args) == 1)
	}
	return false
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
