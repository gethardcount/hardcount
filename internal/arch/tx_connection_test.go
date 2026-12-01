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

// pricesTheCreate is the reason of the calls that BillOnCreateTx makes to price
// the first invoice, tax included, before its transaction writes it.
const pricesTheCreate = "prices the first invoice of a plan billed in advance"

// A function that is given a transaction makes no call that could take a
// second pool connection: it would wait for the pool while the transaction
// holds a connection and its locks. As many of them at once as the pool has
// connections never finish.
//
// The test sees a method call that passes a context and no transaction, in any
// function or closure with a *sql.Tx parameter, and in the methods of the same
// receiver that such a call reaches. An entry names the function and the call
// in it, with the reason; one the code no longer makes fails.
//
// A function that opens its transaction itself is outside it: the pool tests
// hold those (TestE2E_PoolConnections_*, TestPoolConnections_*).
var txConnectionAllowed = map[string]string{
	"internal/billing/engine.go BillOnCreateTx e.buildOnCreateInvoice":                                              pricesTheCreate,
	"internal/billing/engine.go ApplyTaxToLineItems e.applyTax":                                                     pricesTheCreate,
	"internal/billing/engine.go ApplyTaxToLineItems e.loadTaxSettings":                                              pricesTheCreate,
	"internal/billing/engine.go applyTax e.profiles.GetBillingProfile":                                              pricesTheCreate,
	"internal/billing/engine.go applyTax e.taxCalcStore.Record":                                                     pricesTheCreate,
	"internal/billing/engine.go applyTax e.taxProviders.Resolve":                                                    pricesTheCreate,
	"internal/billing/engine.go applyTax provider.Calculate":                                                        pricesTheCreate,
	"internal/billing/engine.go buildOnCreateInvoice e.ApplyTaxToLineItems":                                         pricesTheCreate,
	"internal/billing/engine.go buildOnCreateInvoice e.invoiceCurrency":                                             pricesTheCreate,
	"internal/billing/engine.go buildOnCreateInvoice e.netPaymentTermDays":                                          pricesTheCreate,
	"internal/billing/engine.go buildOnCreateInvoice e.tenantLocation":                                              pricesTheCreate,
	"internal/billing/engine.go invoiceCurrency e.profiles.GetBillingProfile":                                       pricesTheCreate,
	"internal/billing/engine.go invoiceCurrency e.settings.Get":                                                     pricesTheCreate,
	"internal/billing/engine.go loadTaxSettings e.settings.Get":                                                     pricesTheCreate,
	"internal/billing/engine.go netPaymentTermDays e.settings.Get":                                                  pricesTheCreate,
	"internal/billing/engine.go tenantLocation e.settings.Get":                                                      pricesTheCreate,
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
		// The files of one package together: a call is followed into them.
		byPackage := map[string]map[string]*ast.File{}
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
			dir := filepath.Dir(p)
			if byPackage[dir] == nil {
				byPackage[dir] = map[string]*ast.File{}
			}
			byPackage[dir][filepath.ToSlash(rel)] = f
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, files := range byPackage {
			maps.Copy(found, callsBesideATx(files))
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

// callsBesideATx returns "file Func receiver.Method" for each call the test
// refuses in one package. Such a call to a method of the caller's own receiver
// is followed: the transaction is open in that method too.
func callsBesideATx(files map[string]*ast.File) map[string]bool {
	type method struct {
		file string
		decl *ast.FuncDecl
	}
	methods := map[string]method{}
	for rel, f := range files {
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv != nil && len(fd.Recv.List) == 1 {
				methods[recvType(fd)+"."+fd.Name.Name] = method{rel, fd}
			}
		}
	}
	out := map[string]bool{}
	followed := map[string]bool{}
	var check func(rel string, fd *ast.FuncDecl, open bool)
	check = func(rel string, fd *ast.FuncDecl, open bool) {
		packages := packageNames(files[rel])
		var visit func(body ast.Node, txs map[string]bool, open bool)
		visit = func(body ast.Node, txs map[string]bool, open bool) {
			ast.Inspect(body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.FuncLit:
					inner := maps.Clone(txs)
					maps.Copy(inner, txParams(n.Type))
					visit(n.Body, inner, open)
					return false
				case *ast.CallExpr:
					if (open || len(txs) > 0) && mayTakeAConnection(n, txs, packages) {
						sel := n.Fun.(*ast.SelectorExpr)
						out[rel+" "+fd.Name.Name+" "+dotted(sel.X)+"."+sel.Sel.Name] = true
						key := recvType(fd) + "." + sel.Sel.Name
						if m, ok := methods[key]; ok && recvName(fd) == dotted(sel.X) && !followed[key] {
							followed[key] = true
							check(m.file, m.decl, true)
						}
					}
				}
				return true
			})
		}
		visit(fd.Body, txParams(fd.Type), open)
	}
	for rel, f := range files {
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Body != nil {
				check(rel, fd, false)
			}
		}
	}
	return out
}

func packageNames(f *ast.File) map[string]bool {
	out := map[string]bool{}
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		out[name] = true
	}
	return out
}

func recvType(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) != 1 {
		return ""
	}
	return strings.TrimPrefix(dotted(unstar(fd.Recv.List[0].Type)), "?")
}

func recvName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) != 1 || len(fd.Recv.List[0].Names) != 1 {
		return ""
	}
	return fd.Recv.List[0].Names[0].Name
}

func unstar(e ast.Expr) ast.Expr {
	if s, ok := e.(*ast.StarExpr); ok {
		return s.X
	}
	return e
}

// mayTakeAConnection reports whether the call is a method call that passes a
// context and none of the transactions txs.
func mayTakeAConnection(c *ast.CallExpr, txs, packages map[string]bool) bool {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || len(c.Args) == 0 {
		return false
	}
	if !isContext(c.Args[0]) {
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

// isContext reports whether e is a context: a name that ends in ctx, or a
// With… call that derives one from such a name.
func isContext(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return strings.HasSuffix(strings.ToLower(e.Name), "ctx")
	case *ast.CallExpr:
		sel, ok := e.Fun.(*ast.SelectorExpr)
		return ok && strings.HasPrefix(sel.Sel.Name, "With") && len(e.Args) > 0 && isContext(e.Args[0])
	}
	return false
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
