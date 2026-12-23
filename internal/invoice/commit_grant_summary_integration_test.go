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
// note on a top-up bumps consumed by the part it revokes, so before
// revoked_cents the page counted the credit revoked as "Used".
// Mutation-verify: drop the commit revocation arm of ListGrantSummaries' JOIN
// (revoked_cents = 0), or the revocation arm of balanceWriteOffColumns
// (total_revoked = 0) → red.

// assertRevokedTotal: the balance totals name the part revoked as
// total_revoked (the page's "Removed"), not as a deduction, and the
// totals add up to what was granted.
func assertRevokedTotal(t *testing.T, h *commitHarness, ctx context.Context, wantRevoked int64) {
	t.Helper()
	bal, err := testutil.BalanceUSD(h.creditSvc.GetBalance(ctx, h.tenantID, h.custID))
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal.TotalRevoked != wantRevoked || bal.TotalDeducted != 0 {
		t.Errorf("total_revoked=%d total_deducted=%d, want %d 0", bal.TotalRevoked, bal.TotalDeducted, wantRevoked)
	}
	if got := bal.TotalUsed + bal.TotalExpired + bal.TotalRevoked + bal.TotalDeducted + bal.BalanceCents; got != bal.TotalGranted {
		t.Errorf("used+expired+removed+deducted+balance = %d, want granted %d (%+v)", got, bal.TotalGranted, bal)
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

// TestGrantSummary_RevokedIsNotUsed: $100 top-up paid, $40 drawn, a
// credit note refunds $25 of it → revoked 2500, used 4000, 3500 left.
func TestGrantSummary_RevokedIsNotUsed(t *testing.T) {
	h, ctx := newCommitHarness(t, "Grant Summary Revoked")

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
	if g.RevokedCents != 2500 {
		t.Errorf("revoked_cents = %d, want 2500 (the refund slice)", g.RevokedCents)
	}
	if used := g.ConsumedCents - g.ExpiredCents - g.RevokedCents; used != 4000 {
		t.Errorf("used = %d, want 4000 (only the drawdown)", used)
	}
	assertRevokedTotal(t, h, ctx, 2500)
}
