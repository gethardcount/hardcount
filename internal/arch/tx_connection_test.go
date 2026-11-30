package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A function that is given a transaction makes no call that could take a
// second pool connection: it would wait for the pool while the transaction
// holds a connection and its locks. As many of them at once as the pool has
// connections never finish.
//
// The test sees a method call that passes a context and no transaction, in any
// function or closure with a *sql.Tx parameter. It does not see one a level
// further down, or in a function that opens its transaction itself. An entry
// says what its call is for; one the code no longer makes fails.
var txConnectionAllowed = map[string]string{
	"internal/billing/engine.go BillOnCreateTx e.buildOnCreateInvoice":                                              "prices the first invoice of a plan billed in advance, tax included, before tx writes it",
	"internal/creditnote/service.go create s.invoices.Get":                                                          "only when the caller has no transaction",
	"internal/creditnote/service.go create s.invoices.ListLineItems":                                                "only when the caller has no transaction",
	"internal/creditnote/service.go create s.store.CreateUnderInvoiceLockAudited":                                   "only when the caller has no transaction",
	"internal/creditnote/service_stripe_refund.go refundBlockedByStripeRefund s.refunds.ListStripeRefundsByInvoice": "only when the caller has no transaction",
	"internal/dunning/service.go retryPaymentFailedTx s.warningTx":                                                  "builds the callback that queues the email on tx",
	"internal/email/outbox_sender.go preparePayload s.suppression.IsSuppressed":                                     "only when the caller has no transaction",
	"internal/invoice/service.go RetryTax s.finalizeHook":                                                           "builds the finalize hook, which runs on tx",
	"internal/subscription/service.go refuseOtherCurrency s.profiles.GetBillingProfile":                             "only when the caller has no transaction",
	"internal/subscription/service.go refuseOtherCurrency s.store.CustomerSubPlanCurrencies":                        "only when the caller has no transaction",
}

func TestFunctionsWithATxTakeNoOtherConnection(t *testing.T) {
	root := repoRoot(t)
	found := map[string]bool{}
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
			for _, call := range callsBesideATx(f) {
				found[filepath.ToSlash(rel)+" "+call] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if txConnectionAllowed[key] == "" {
			t.Errorf("%s: called with a context and no transaction where one is open; pass the transaction, or call it after the transaction ends", key)
		}
	}
	for key := range txConnectionAllowed {
		if !found[key] {
			t.Errorf("%s: allowed, but the code no longer makes this call; remove the entry", key)
		}
	}
}

// callsBesideATx returns "Func receiver.Method" for each call the test refuses
// in the file.
func callsBesideATx(f *ast.File) []string {
	packages := map[string]bool{}
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		packages[name] = true
	}
	var out []string
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		var visit func(body ast.Node, txs map[string]bool)
		visit = func(body ast.Node, txs map[string]bool) {
			ast.Inspect(body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.FuncLit:
					inner := maps.Clone(txs)
					maps.Copy(inner, txParams(n.Type))
					visit(n.Body, inner)
					return false
				case *ast.CallExpr:
					if len(txs) > 0 && mayTakeAConnection(n, txs, packages) {
						sel := n.Fun.(*ast.SelectorExpr)
						out = append(out, fd.Name.Name+" "+dotted(sel.X)+"."+sel.Sel.Name)
					}
				}
				return true
			})
		}
		visit(fd.Body, txParams(fd.Type))
	}
	return out
}

// mayTakeAConnection reports whether the call is a method call that passes a
// context and none of the transactions txs.
func mayTakeAConnection(c *ast.CallExpr, txs, packages map[string]bool) bool {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || len(c.Args) == 0 {
		return false
	}
	if first, ok := c.Args[0].(*ast.Ident); !ok || !strings.HasSuffix(strings.ToLower(first.Name), "ctx") {
		return false
	}
	for _, a := range c.Args {
		if id, ok := a.(*ast.Ident); ok && txs[id.Name] {
			return false
		}
	}
	base := rootIdent(sel.X)
	last := dotted(sel.X)
	last = last[strings.LastIndex(last, ".")+1:]
	return base == "" || (!txs[base] && !packages[base] && last != "clock" && last != "logger")
}

func txParams(t *ast.FuncType) map[string]bool {
	out := map[string]bool{}
	for _, field := range t.Params.List {
		star, ok := field.Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		if sel, ok := star.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "Tx" && rootIdent(sel.X) == "sql" {
			for _, n := range field.Names {
				if n.Name != "_" {
					out[n.Name] = true
				}
			}
		}
	}
	return out
}

func rootIdent(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return rootIdent(e.X)
	case *ast.CallExpr:
		return rootIdent(e.Fun)
	}
	return ""
}

func dotted(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return dotted(e.X) + "." + e.Sel.Name
	}
	return "?"
}
