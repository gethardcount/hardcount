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

// The functions that write customer_credit_ledger, with where each one gets
// the customer's credit lock (credit.PostgresStore.LockCustomerCreditTx).
// A new statement that writes the table fails this test until its function is
// listed here, so its author checks the lock; an entry whose function no
// longer writes fails too.
var ledgerWriters = map[string]string{
	"internal/credit/postgres.go insertEntryInTx":        "takes the lock itself",
	"internal/credit/postgres.go AdjustAtomicAudited":    "takes the lock itself",
	"internal/credit/postgres.go ApplyToInvoiceAtomic":   "takes the lock itself, after the invoice row",
	"internal/credit/return.go ReturnCreditTx":           "takes the lock itself, after the caller's invoice row",
	"internal/credit/postgres.go expireGrantRemainderTx": "called by ExpireGrantAtomic and ReturnCreditTx, which take the lock",
	"internal/credit/postgres.go drainPositiveBlocks":    "called by AdjustAtomicAudited and ApplyToInvoiceAtomic, which take the lock",
	"internal/credit/postgres.go retireCommitSliceTx":    "called by RetireForTopupNoteTx, which takes the lock through LockCommitGrantTx",
}

var ledgerWrite = regexp.MustCompile(`(?i)\b(INSERT\s+INTO|UPDATE|DELETE\s+FROM|MERGE\s+INTO|TRUNCATE)\s+(ONLY\s+)?(public\.)?customer_credit_ledger\b`)

func TestLedgerWriters_TakeTheCreditLock(t *testing.T) {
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
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					lit, ok := n.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						return true
					}
					if s, err := strconv.Unquote(lit.Value); err == nil && ledgerWrite.MatchString(s) {
						found[filepath.ToSlash(rel)+" "+fd.Name.Name] = true
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if ledgerWriters[key] == "" {
			t.Errorf("%s writes customer_credit_ledger: take the customer's credit lock (LockCustomerCreditTx) before it reads what it writes, and list it in ledgerWriters", key)
		}
	}
	for key := range ledgerWriters {
		if !found[key] {
			t.Errorf("%s: listed, but it no longer writes customer_credit_ledger; remove the entry", key)
		}
	}
}
