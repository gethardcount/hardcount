package billing_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
)

// Price edits against real Postgres (ADR-070, ADR-130 §5). The decision
// under test: the version in force at the period start prices the whole
// period, so the cycle close and the preview agree across an edit saved
// mid-period. The fixture's plan is
// made before its subscription, so its price is in force from the beginning
// of time; the subscription makes the plan used, so an edit in the test
// appends a version from now on.

// closeCycle rewinds the sub's period end to the past and runs the
// cycle scan (the standard close-drive pattern in this suite).
func closeCycle(t *testing.T, f *meteredFixture, ctx context.Context) {
	t.Helper()
	pastEnd := time.Now().UTC().Add(-1 * time.Hour).Truncate(time.Microsecond)
	tx, err := f.db.BeginTx(ctx, postgres.TxTenant, f.tenantID)
	if err != nil {
		t.Fatalf("begin rewind tx: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE subscriptions SET current_billing_period_end = $1, next_billing_at = $1 WHERE id = $2
	`, pastEnd, f.subID); err != nil {
		t.Fatalf("rewind period: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit rewind: %v", err)
	}
	generated, failures := f.engine.RunCycleForTenant(ctx, f.tenantID, 50)
	if len(failures) > 0 {
		t.Fatalf("cycle failures: %v", failures)
	}
	if generated != 1 {
		t.Fatalf("cycle generated = %d, want 1", generated)
	}
}

// editFixturePrice saves a new per_unit rate for the fixture's price now,
// mid-period on a used plan: it applies from the next period.
func editFixturePrice(t *testing.T, f *meteredFixture, ctx context.Context, cents int64) {
	t.Helper()
	pw, err := f.pricingSvc.EditPrice(ctx, f.tenantID, f.planID, f.priceID, domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(cents)})
	if err != nil {
		t.Fatalf("edit price: %v", err)
	}
	if pw.Effective != pricing.EffectiveNextPeriod {
		t.Fatalf("edit effective %q, want next_period", pw.Effective)
	}
}

func usageLineTotal(t *testing.T, f *meteredFixture, ctx context.Context, invoiceID string) (int64, []domain.InvoiceLineItem) {
	t.Helper()
	lines, err := f.invStore.ListLineItems(ctx, f.tenantID, invoiceID)
	if err != nil {
		t.Fatalf("list line items: %v", err)
	}
	var total int64
	var usageLines []domain.InvoiceLineItem
	for _, l := range lines {
		if l.LineType == domain.LineTypeUsage {
			total += l.AmountCents
			usageLines = append(usageLines, l)
			// Every usage line must carry its meter's unit (migration
			// 0173): it's what lets the invoice surfaces render token
			// rates per-1M. Asserted here — in the helper the cycle-close
			// and preview tests funnel through — so dropping the stamp at
			// THOSE construction sites fails real-Postgres tests.
			// NOT covered: the two buildCancelLineItems sites (engine.go
			// cancel path). They stamp correctly today, but no test routes
			// a cancel invoice through this assertion (2026-08-09 audit).
			if l.MeterUnit == "" {
				t.Fatalf("usage line %q has no MeterUnit — the 0173 stamp was dropped at its construction site", l.Description)
			}
		}
	}
	return total, usageLines
}

// TestPriceChange_EditThenClose: one period, one price. An edit lands
// mid-period; the cycle close bills the whole period at the version in force
// at the period start, never the edit (before ADR-070 the close resolved the
// latest version: two prices in one period).
//
// Mutation-verify: resolve the close's prices at now instead of the period
// start — the close prices at the edit and this test fails.
func TestPriceChange_EditThenClose(t *testing.T) {
	f := newMeteredFixture(t, "P4 EditClose")
	ctx := postgres.WithLivemode(context.Background(), false)

	f.ingestUsage(t, ctx, 100, 10) // 1000 calls × 1c
	editFixturePrice(t, f, ctx, 5) // mid-period edit to 5c/call

	// The period ends just after the edit, so the edit is in force before
	// the period's end.
	newEnd := time.Now().UTC().Add(2 * time.Second).Truncate(time.Microsecond)
	tx, err := f.db.BeginTx(ctx, postgres.TxTenant, f.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE subscriptions SET current_billing_period_end = $1, next_billing_at = $1 WHERE id = $2
	`, newEnd, f.subID); err != nil {
		t.Fatalf("end the period just after the edit: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if wait := time.Until(newEnd.Add(500 * time.Millisecond)); wait > 0 {
		time.Sleep(wait)
	}
	generated, failures := f.engine.RunCycleForTenant(ctx, f.tenantID, 50)
	if len(failures) > 0 || generated != 1 {
		t.Fatalf("cycle: generated %d, failures %v; want 1 and none", generated, failures)
	}

	invoices := f.listInvoices(t, ctx)
	if len(invoices) != 1 {
		t.Fatalf("invoices: got %d, want 1", len(invoices))
	}
	total, usageLines := usageLineTotal(t, f, ctx, invoices[0].ID)
	if total != 1000 {
		t.Errorf("close usage total: got %d, want 1000 — 5000 means the edit repriced the period", total)
	}
	// The line stamps the rate it was billed at, the price at the period's
	// pin: the edit keeps the price id, so the price read back says 5c.
	if len(usageLines) == 1 {
		if nom := usageLines[0].NominalUnitAmountDecimal; nom == nil || !nom.Equal(decimal.NewFromInt(1)) {
			t.Errorf("nominal rate: got %v, want 1 (the rate billed, not the edited 5c)", nom)
		}
	}
}

// TestPriceChange_PreviewMatchesCloseAcrossAnEdit CI-locks that the preview
// prices a period the way its close will after a mid-period edit: both read
// the version in force at the period start, through one rater.
func TestPriceChange_PreviewMatchesCloseAcrossAnEdit(t *testing.T) {
	f := newMeteredFixture(t, "P4 PreviewParity")
	ctx := postgres.WithLivemode(context.Background(), false)

	editFixturePrice(t, f, ctx, 7)

	f.ingestUsage(t, ctx, 100, 10) // 1000 calls

	preview := f.createPreview(t, ctx, f.customerID, f.subID)
	if len(preview.Totals) != 1 {
		t.Fatalf("preview totals: got %d entries (%v), want 1 — every line carries the plan's currency", len(preview.Totals), preview.Totals)
	}
	previewTotal := preview.Totals[0].AmountCents

	closeCycle(t, f, ctx)
	invoices := f.listInvoices(t, ctx)
	if len(invoices) != 1 {
		t.Fatalf("invoices: got %d, want 1", len(invoices))
	}
	closeTotal, _ := usageLineTotal(t, f, ctx, invoices[0].ID)

	if previewTotal != closeTotal {
		t.Errorf("preview total %d != close usage total %d (must agree across an edit)", previewTotal, closeTotal)
	}
	if closeTotal != 1000 {
		t.Errorf("close total: got %d, want 1000 (1000 calls × 1c, the version at the period start)", closeTotal)
	}
}
