package subscription

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// repoRoot is the module root, two levels above this package.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// domainStringConsts returns name → value for every string constant in the
// domain package.
func domainStringConsts(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	paths, err := filepath.Glob(filepath.Join(repoRoot(t), "internal", "domain", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						v, _ := strconv.Unquote(lit.Value)
						out[name.Name] = v
					}
				}
			}
		}
	}
	return out
}

// writerScan is what the subscription audit writers emit, read from the code.
type writerScan struct {
	actions    map[string][]string // action value → writer positions
	subActions map[string][]string // metadata "action" value → writer positions
	literals   []string            // writers whose action is not a domain constant
}

// scanSubscriptionAuditWriters walks every non-test Go file under internal/
// and finds each subscription audit write: a Log(ctx, tenant, action,
// "subscription", ...) call or an audit.Entry{ResourceType: "subscription"}.
// In a function holding one, every metadata "action" key is a sub-action.
func scanSubscriptionAuditWriters(t *testing.T) writerScan {
	t.Helper()
	consts := domainStringConsts(t)
	w := writerScan{actions: map[string][]string{}, subActions: map[string][]string{}}
	fset := token.NewFileSet()
	resolve := func(e ast.Expr, into map[string][]string, what string) {
		pos := fset.Position(e.Pos()).String()
		switch v := e.(type) {
		case *ast.SelectorExpr:
			if x, ok := v.X.(*ast.Ident); ok && x.Name == "domain" {
				if val, ok := consts[v.Sel.Name]; ok {
					into[val] = append(into[val], pos)
					return
				}
			}
		case *ast.BasicLit:
			w.literals = append(w.literals, pos+": "+what+" "+v.Value)
			return
		}
		w.literals = append(w.literals, pos+": "+what+" is not a domain constant")
	}
	isSubscriptionLit := func(e ast.Expr) bool {
		lit, ok := e.(*ast.BasicLit)
		return ok && lit.Value == `"subscription"`
	}
	root := filepath.Join(repoRoot(t), "internal")
	err := filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, string(filepath.Separator)+"generated"+string(filepath.Separator)) {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			var actionExprs []ast.Expr
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch v := n.(type) {
				case *ast.CallExpr:
					if sel, ok := v.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Log" && len(v.Args) == 7 && isSubscriptionLit(v.Args[3]) {
						actionExprs = append(actionExprs, v.Args[2])
					}
				case *ast.CompositeLit:
					sel, ok := v.Type.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Entry" {
						return true
					}
					if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "audit" {
						return true
					}
					var action ast.Expr
					sub := false
					for _, el := range v.Elts {
						kv, ok := el.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						switch k, _ := kv.Key.(*ast.Ident); {
						case k != nil && k.Name == "ResourceType":
							sub = isSubscriptionLit(kv.Value)
						case k != nil && k.Name == "Action":
							action = kv.Value
						}
					}
					if sub && action != nil {
						actionExprs = append(actionExprs, action)
					}
				}
				return true
			})
			if len(actionExprs) == 0 {
				continue
			}
			for _, e := range actionExprs {
				resolve(e, w.actions, "audit action")
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch v := n.(type) {
				case *ast.KeyValueExpr:
					if k, ok := v.Key.(*ast.BasicLit); ok && k.Value == `"action"` {
						resolve(v.Value, w.subActions, "metadata action")
					}
				case *ast.AssignStmt:
					for i, lhs := range v.Lhs {
						if ix, ok := lhs.(*ast.IndexExpr); ok {
							if k, ok := ix.Index.(*ast.BasicLit); ok && k.Value == `"action"` && i < len(v.Rhs) {
								resolve(v.Rhs[i], w.subActions, "metadata action")
							}
						}
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.actions) == 0 || len(w.subActions) == 0 {
		t.Fatal("found no subscription audit writers; the scan no longer matches how they are written")
	}
	return w
}

// earlierReleaseSet reads one set of tokens the Audit log page labels
// "Recorded in an earlier release", EARLIER_RELEASE_SUBSCRIPTION_<name> in
// web-v2/src/lib/auditVocabulary.ts.
func earlierReleaseSet(t *testing.T, name string) map[string]bool {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "web-v2", "src", "lib", "auditVocabulary.ts"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)export const EARLIER_RELEASE_SUBSCRIPTION_` + name + ` = new Set\(\[(.*?)\]\)`).FindSubmatch(src)
	if m == nil {
		t.Fatalf("auditVocabulary.ts has no EARLIER_RELEASE_SUBSCRIPTION_%s set", name)
	}
	out := map[string]bool{}
	for _, tok := range regexp.MustCompile(`'([^']+)'`).FindAllSubmatch(m[1], -1) {
		out[string(tok[1])] = true
	}
	if len(out) == 0 {
		t.Fatalf("EARLIER_RELEASE_SUBSCRIPTION_%s in auditVocabulary.ts is empty", name)
	}
	return out
}

// TestSubscriptionAuditWriters_UseDomainConstants proves every subscription
// audit row in the code is written with a domain constant, never a literal,
// and with no token the Audit log page labels "Recorded in an earlier
// release": the rows' tokens are frozen once written, and the page labels
// them by token.
func TestSubscriptionAuditWriters_UseDomainConstants(t *testing.T) {
	w := scanSubscriptionAuditWriters(t)
	for _, l := range w.literals {
		t.Errorf("a subscription audit writer does not use a domain constant: %s", l)
	}
	check := func(what string, written map[string][]string, old map[string]bool) {
		for v, at := range written {
			if old[v] {
				t.Errorf("%s %q is written (%s), but the Audit log page labels it a row only an earlier release wrote", what, v, strings.Join(at, ", "))
			}
		}
	}
	check("audit action", w.actions, earlierReleaseSet(t, "ACTIONS"))
	check("metadata action", w.subActions, earlierReleaseSet(t, "UPDATES"))
}
