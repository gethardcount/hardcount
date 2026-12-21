package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The functions that write customer_credit_ledger, each with the functions
// allowed to call it (credit.PostgresStore.LockCustomerCreditTx). A function
// that takes the customer's credit lock itself lists none. A helper that does
// not take it lists its callers, each of which takes the lock first; the test
// refuses a call from anywhere else. A new statement that writes the table
// fails the test until its function is listed here, so its author checks the
// lock. An entry whose function no longer writes fails too.
var ledgerWriters = map[string][]string{
	"internal/credit/postgres.go insertEntryInTx":      nil,
	"internal/credit/postgres.go AdjustAtomicAudited":  nil,
	"internal/credit/postgres.go ApplyToInvoiceAtomic": nil,
	"internal/credit/return.go ReturnCreditTx":         nil,
	"internal/credit/postgres.go expireGrantRemainderTx": {
		"internal/credit/postgres.go ExpireGrantAtomic", "internal/credit/return.go ReturnCreditTx"},
	"internal/credit/postgres.go drainPositiveBlocks": {
		"internal/credit/postgres.go AdjustAtomicAudited", "internal/credit/postgres.go ApplyToInvoiceAtomic"},
	"internal/credit/postgres.go takeBackCommitSliceTx": {
		"internal/credit/postgres.go TakeBackForTopupNoteTx"},
}

var ledgerWrite = regexp.MustCompile(`(?i)\b(INSERT\s+INTO|UPDATE|DELETE\s+FROM|MERGE\s+INTO|TRUNCATE)\s+(ONLY\s+)?(public\.)?customer_credit_ledger\b`)

func TestLedgerWriters_TakeTheCreditLock(t *testing.T) {
	root := repoRoot(t)
	writes := map[string]bool{}    // "file func" (or "file var") holding a write
	calls := map[string][]string{} // function name -> "file caller" of each call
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
			rel = filepath.ToSlash(rel)
			for _, decl := range f.Decls {
				switch decl := decl.(type) {
				case *ast.FuncDecl:
					if decl.Body == nil {
						continue
					}
					where := rel + " " + decl.Name.Name
					if holdsLedgerWrite(decl.Body) {
						writes[where] = true
					}
					ast.Inspect(decl.Body, func(n ast.Node) bool {
						if call, ok := n.(*ast.CallExpr); ok {
							if name := calledName(call); name != "" {
								calls[name] = append(calls[name], where)
							}
						}
						return true
					})
				case *ast.GenDecl: // package-level SQL kept in a var or const
					for _, spec := range decl.Specs {
						if vs, ok := spec.(*ast.ValueSpec); ok && holdsLedgerWrite(vs) {
							writes[rel+" "+vs.Names[0].Name] = true
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(writes)) {
		if _, ok := ledgerWriters[key]; !ok {
			t.Errorf("%s writes customer_credit_ledger: take the customer's credit lock (LockCustomerCreditTx) before it reads what it writes, and list it in ledgerWriters", key)
		}
	}
	for key, callers := range ledgerWriters {
		if !writes[key] {
			t.Errorf("%s: listed, but it no longer writes customer_credit_ledger; remove the entry", key)
		}
		if callers == nil {
			continue
		}
		name := key[strings.LastIndex(key, " ")+1:]
		if got := slices.Compact(slices.Sorted(slices.Values(calls[name]))); !slices.Equal(got, slices.Sorted(slices.Values(callers))) {
			t.Errorf("%s is called from %v, want only from %v: a caller must take the credit lock first, and be listed", name, got, callers)
		}
	}
}

// holdsLedgerWrite reports whether a string literal under n is a statement
// that writes customer_credit_ledger.
func holdsLedgerWrite(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, err := strconv.Unquote(lit.Value); err == nil && ledgerWrite.MatchString(s) {
				found = true
			}
		}
		return !found
	})
	return found
}

// calledName is the name of the function or method a call calls, or "".
func calledName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}
