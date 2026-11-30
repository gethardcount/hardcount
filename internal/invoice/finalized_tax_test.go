package invoice

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// UpdateTaxAtomic refuses an invoice that is not a draft, so tax never becomes
// pending after a finalize.
func TestUpdateTaxAtomic_RefusesAFinalizedInvoice(t *testing.T) {
	r := newSnapRig(t, "Tax After Finalize")
	d := r.manualDraft(t, "TAX-AFTER", raceLine("Setup", 5000))
	items, err := r.store.ListLineItems(r.ctx, r.tenantID, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := r.store.FinalizeWithDates(r.ctx, r.tenantID, d.ID, now, now, []string{items[0].ID}, nil); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	_, err = r.store.UpdateTaxAtomic(r.ctx, r.tenantID, d.ID, domain.InvoiceTaxRetryUpdate{
		SubtotalCents: 5000, TotalAmountCents: 5000, BasisSubtotalCents: 5000,
		TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxPending, TaxErrorCode: "provider_outage"},
	}, items, nil)
	if !errors.Is(err, errs.ErrInvalidState) {
		t.Errorf("tax write: %v, want it refused", err)
	}
	got, err := r.store.Get(r.ctx, r.tenantID, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TaxStatus != domain.InvoiceTaxOK {
		t.Errorf("tax is %s after the refused write, want ok", got.TaxStatus)
	}
}

// Only UpdateTaxAtomic and the one INSERT write an invoice's tax_status. A new
// writer must keep the rule that a finalized invoice's tax is never pending;
// then add it here.
func TestInvoiceTaxStatus_HasTwoWriters(t *testing.T) {
	update := regexp.MustCompile(`(?s)UPDATE invoices\b.*?(?:WHERE|RETURNING)`)
	insert := regexp.MustCompile(`INSERT INTO invoices\b`)
	var writers []string
	for _, root := range []string{"..", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, s := range update.FindAllString(string(src), -1) {
				if strings.Contains(s, "tax_status =") {
					writers = append(writers, "UPDATE in "+path)
				}
			}
			for range insert.FindAllString(string(src), -1) {
				writers = append(writers, "INSERT in "+path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"UPDATE in ../invoice/postgres.go", "INSERT in ../invoice/postgres.go"}
	if strings.Join(writers, "\n") != strings.Join(want, "\n") {
		t.Errorf("writers of invoices.tax_status:\n%s\nwant:\n%s", strings.Join(writers, "\n"), strings.Join(want, "\n"))
	}
}
