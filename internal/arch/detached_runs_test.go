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

// Work that goes on after its request or tick has one deadline, which
// internal/platform/run sets. A context made without a cancel anywhere else
// has none.

// backgroundRoots are the functions that may start a context of their own, and
// why each is not a run some request or tick left behind.
var backgroundRoots = map[string]string{
	"cmd/hardcount-bench-seed/main.go main":                             "a command",
	"cmd/hardcount-bootstrap/main.go main":                              "a command",
	"cmd/hardcount-doctor/main.go main":                                 "a command, 5 minutes",
	"cmd/hardcount/main.go serve":                                       "the process: start-up reads, its own context, the shutdown",
	"cmd/hardcount/metrics.go registerMetrics":                          "a metrics scrape, which has no context: 3 seconds",
	"cmd/hardcount/restore.go restoreBegin":                             "a command",
	"cmd/hardcount/restore.go restoreCatchUp":                           "a command",
	"cmd/hardcount/restore.go restoreStatus":                            "a command",
	"internal/config/config.go OpenPostgres":                            "start-up: the first ping, under PingTimeout",
	"internal/platform/leader/leadertest/token.go one":                  "a test helper",
	"internal/platform/leader/manager.go Manager.release":               "the lease's own statement, 2 seconds: it must run when the tick's context has ended",
	"internal/platform/leader/manager.go Manager.startHeartbeat":        "the lease's own statement, 2 seconds",
	"internal/platform/leader/manager.go Manager.whyLost":               "the lease's own statement, 2 seconds",
	"internal/platform/leader/metrics.go leaderStatusCollector.Collect": "a metrics scrape, which has no context: 2 seconds",
	"internal/platform/migrate/migrate.go Up":                           "a command or start-up",
	"internal/platform/migrate/migrate.go UpReport":                     "a command or start-up",
	"internal/platform/migrate/migrate.go openPool":                     "a command or start-up: the first ping, 10 seconds",
	"internal/platform/migrate/plan.go ReadPlan":                        "a command",
	"internal/platform/migrate/ready.go CheckSchemaReady":               "start-up",
	"internal/platform/migrate/rollback.go Down":                        "a command",
	"internal/webhook/service.go dialControl":                           "a log line in a dial hook, which is given no context",
}

func TestDetachedRuns_OnlyTheRunPackageDropsACancel(t *testing.T) {
	for _, c := range contextCalls(t) {
		if c.call == "WithoutCancel" && c.file != "internal/platform/run/run.go" {
			t.Errorf("%s: context.WithoutCancel drops the deadline too; use run.Detach for work that goes on, or run.Record for one write that saves what happened", c.key)
		}
	}
}

func TestDetachedRuns_ContextsStartOnlyAtTheirRoots(t *testing.T) {
	found := map[string]bool{}
	for _, c := range contextCalls(t) {
		if c.call == "Background" || c.call == "TODO" {
			found[c.key] = true
		}
	}
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if backgroundRoots[key] == "" {
			t.Errorf("%s: starts a context of its own, which has no deadline and none of the caller's values; pass the caller's, or use run.Detach", key)
		}
	}
	for key := range backgroundRoots {
		if !found[key] {
			t.Errorf("%s: listed in backgroundRoots but starts no context; remove it", key)
		}
	}
}

// A database call without a context waits for a lock or a connection for good.
func TestDetachedRuns_EveryDatabaseCallHasAContext(t *testing.T) {
	without := map[string]bool{"Query": true, "QueryRow": true, "Exec": true, "Begin": true, "Ping": true, "Prepare": true}
	walkGo(t, func(rel string, f *ast.File) {
		if !strings.HasPrefix(rel, "internal/") || !importsSQL(f) {
			return
		}
		ast.Inspect(f, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := c.Fun.(*ast.SelectorExpr)
			if !ok || !without[sel.Sel.Name] {
				return true
			}
			last := dotted(sel.X)
			last = strings.ToLower(last[strings.LastIndex(last, ".")+1:])
			if strings.HasSuffix(last, "tx") || strings.HasSuffix(last, "db") || strings.HasSuffix(last, "pool") || strings.HasSuffix(last, "conn") {
				t.Errorf("%s: %s.%s without a context; use %sContext", rel, dotted(sel.X), sel.Sel.Name, sel.Sel.Name)
			}
			return true
		})
	})
}

type contextCall struct{ file, key, call string }

// contextCalls lists the calls of package context in production code, each
// with the function that makes it ("file Func" or "file Type.Method").
func contextCalls(t *testing.T) []contextCall {
	t.Helper()
	var out []contextCall
	walkGo(t, func(rel string, f *ast.File) {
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
			ast.Inspect(decl, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok {
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == "context" {
						out = append(out, contextCall{rel, rel + " " + name, sel.Sel.Name})
					}
				}
				return true
			})
		}
	})
	return out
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

func importsSQL(f *ast.File) bool {
	for _, imp := range f.Imports {
		if imp.Path.Value == `"database/sql"` || strings.HasSuffix(imp.Path.Value, `internal/platform/postgres"`) {
			return true
		}
	}
	return false
}
