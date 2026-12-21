package invoice_test

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// The grant summary behind the customer page's credit rows splits a grant's
// consumed_cents into what invoices used and what was written off. A credit
// note on a top-up bumps consumed by the part it takes back, so before
// taken_back_cents the page counted the credit taken back as "Used".
// Mutation-verify: drop the commit take-back arm of ListGrantSummaries' JOIN
// (retired_cents = 0), or the take-back arm of balanceWriteOffColumns
// (total_taken_back = 0) → red.

// assertTakenBackTotal: the balance totals name the part taken back as
// total_taken_back (the page's "Canceled"), not as a deduction, and the
// totals add up to what was granted.
func assertTakenBackTotal(t *testing.T, h *commitHarness, ctx context.Context, wantTakenBack int64) {
	t.Helper()
	bal, err := testutil.BalanceUSD(h.creditSvc.GetBalance(ctx, h.tenantID, h.custID))
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal.TotalTakenBack != wantTakenBack || bal.TotalDeducted != 0 {
		t.Errorf("total_taken_back=%d total_deducted=%d, want %d 0", bal.TotalTakenBack, bal.TotalDeducted, wantTakenBack)
	}
	if got := bal.TotalUsed + bal.TotalExpired + bal.TotalTakenBack + bal.TotalDeducted + bal.BalanceCents; got != bal.TotalGranted {
		t.Errorf("used+expired+taken back+deducted+balance = %d, want granted %d (%+v)", got, bal.TotalGranted, bal)
	}
}

func grantSummaryFor(t *testing.T, h *commitHarness, ctx context.Context, grantID string) credit.GrantSummary {
	t.Helper()
	resp, err := h.creditSvc.ListGrants(ctx, h.tenantID, h.custID, true)
	if err != nil {
		t.Fatalf("list grants: %v", err)
	}
	for _, g := range resp.Grants {
		if g.ID == grantID {
			return g
		}
	}
	t.Fatalf("grant %s missing from the summary", grantID)
	return credit.GrantSummary{}
}

// TestGrantSummary_TakenBackIsNotUsed: $100 top-up paid, $40 drawn, a
// credit note refunds $25 of it → taken back 2500, used 4000, 3500 left.
func TestGrantSummary_TakenBackIsNotUsed(t *testing.T) {
	h, ctx := newCommitHarness(t, "Grant Summary Taken Back")

	inv := h.createTopup(t, ctx, "USD", 10000, 10000)
	payOffline(t, h, ctx, inv.ID)
	drain(t, h, ctx, 4000, 1)
	if _, err := newUnusedCreditRefundCNService(h).RefundUnusedCredit(ctx, h.tenantID, creditnote.UnusedCreditRefundInput{
		InvoiceID: inv.ID, CreditCents: 2500, Reason: "downsized",
	}); err != nil {
		t.Fatalf("refund: %v", err)
	}

	grant, ok := h.commitGrant(t, ctx, inv.ID)
	if !ok {
		t.Fatal("no commit grant for the funding invoice")
	}
	g := grantSummaryFor(t, h, ctx, grant.ID)
	if g.ConsumedCents != 6500 || g.RemainingCents != 3500 {
		t.Errorf("consumed=%d remaining=%d, want 6500 3500", g.ConsumedCents, g.RemainingCents)
	}
	if g.TakenBackCents != 2500 {
		t.Errorf("taken_back_cents = %d, want 2500 (the refund slice)", g.TakenBackCents)
	}
	if used := g.ConsumedCents - g.ExpiredCents - g.TakenBackCents; used != 4000 {
		t.Errorf("used = %d, want 4000 (only the drawdown)", used)
	}
	assertTakenBackTotal(t, h, ctx, 2500)
}
