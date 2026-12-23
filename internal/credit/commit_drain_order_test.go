package credit_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// seedCustomer creates a customer for the credit tests.
func seedCustomer(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, ext string) string {
	t.Helper()
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: ext, DisplayName: ext,
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	return cust.ID
}

// seedPayableInvoice inserts a finalized usage invoice the drain can target:
// a cancel's final invoice with no issued_at, so it draws credit at the
// instant it is applied and holds no grant from expiry.
func seedPayableInvoice(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, customerID string, dueCents int64, number string) string {
	t.Helper()
	inv, err := testutil.CreateInvoice(ctx, invoice.NewPostgresStore(db), tenantID, domain.Invoice{
		BillingReason: domain.BillingReasonSubscriptionCancel,
		CustomerID:    customerID,
		InvoiceNumber: number,
		Status:        domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentPending,
		Currency:      "USD",
		SubtotalCents: dueCents, TotalAmountCents: dueCents, AmountDueCents: dueCents,
		BillingPeriodStart: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		BillingPeriodEnd:   time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
	}, nil)
	if err != nil {
		t.Fatalf("seed invoice: %v", err)
	}
	return inv.ID
}

// grantKindOf reads a block's consumed_cents by (kind, source) for assertions.
func blockConsumed(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, entryID string) int64 {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var consumed int64
	if err := tx.QueryRowContext(ctx,
		`SELECT consumed_cents FROM customer_credit_ledger WHERE id = $1`, entryID,
	).Scan(&consumed); err != nil {
		t.Fatalf("read consumed: %v", err)
	}
	return consumed
}

// TestDrainOrder_PromotionalFirst_NullSafe pins the ADR-078 D7 drain order
// against the panel-verified Postgres NULL trap: a bare
// `(grant_kind = 'promotional') DESC` sorts NULL-kind blocks FIRST (NULL >
// true under DESC NULLS FIRST), draining legacy money-derived credits before
// free promotional ones — the exact inversion zero-cost-basis-first exists to
// prevent. The shipped clause uses IS NOT DISTINCT FROM, so the order must be:
// promotional → paid class (legacy NULL + commit, by expires_at NULLS LAST,
// then created_at).
func TestDrainOrder_PromotionalFirst_NullSafe(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	store := credit.NewPostgresStore(db)
	svc := credit.NewService(store)
	tenantID := testutil.CreateTestTenant(t, db, "Drain Order NULL Safe")
	custID := seedCustomer(t, db, ctx, tenantID, "cus_drain_order")

	// Legacy NULL-kind grant FIRST (oldest) — the trap bait: under the buggy
	// clause it would drain before the promo.
	legacy, err := svc.Grant(ctx, tenantID, credit.GrantInput{
		Currency:   "USD",
		CustomerID: custID, AmountCents: 20000, Description: "legacy unclassified credit",
	})
	if err != nil {
		t.Fatalf("legacy grant: %v", err)
	}
	promo, err := svc.Grant(ctx, tenantID, credit.GrantInput{
		Currency:   "USD",
		CustomerID: custID, AmountCents: 10000, Description: "promo credits",
		GrantKind: domain.GrantKindPromotional,
	})
	if err != nil {
		t.Fatalf("promo grant: %v", err)
	}
	// Commit block via the real funding path shape (store-level, own tx).
	var commitEntry domain.CreditLedgerEntry
	fundingInv := seedPayableInvoice(t, db, ctx, tenantID, custID, 25000, "HC-DRAIN-FUND")
	{
		tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		commitEntry, err = svc.GrantCommitForInvoiceTx(ctx, tx, tenantID, custID, fundingInv, "HC-DRAIN-FUND", "USD", 30000, nil)
		if err != nil {
			t.Fatalf("commit grant: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}

	// Drain $250 into a normal invoice: promo ($100) must go first, then the
	// paid class in created_at order — legacy ($200) absorbs the remaining
	// $150; the commit block stays untouched.
	target := seedPayableInvoice(t, db, ctx, tenantID, custID, 25000, "HC-DRAIN-TARGET")
	applied, err := svc.ApplyToInvoice(ctx, tenantID, custID, target, 25000, "HC-DRAIN-TARGET")
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied != 25000 {
		t.Fatalf("applied = %d, want 25000", applied)
	}

	if got := blockConsumed(t, db, ctx, tenantID, promo.ID); got != 10000 {
		t.Errorf("promotional block consumed = %d, want 10000 (promo drains first)", got)
	}
	if got := blockConsumed(t, db, ctx, tenantID, legacy.ID); got != 15000 {
		t.Errorf("legacy NULL-kind block consumed = %d, want 15000 (paid class, after promo)", got)
	}
	if got := blockConsumed(t, db, ctx, tenantID, commitEntry.ID); got != 0 {
		t.Errorf("commit block consumed = %d, want 0 (younger paid-class block untouched)", got)
	}
}

// TestAdjustClawback_PromotionalFirst pins that the ORDER BY change applies to
// BOTH drainPositiveBlocks callers — clawback attribution (AdjustAtomicAudited) too,
// per the panel's site-set finding.
func TestAdjustClawback_PromotionalFirst(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	store := credit.NewPostgresStore(db)
	svc := credit.NewService(store)
	tenantID := testutil.CreateTestTenant(t, db, "Clawback Promo First")
	custID := seedCustomer(t, db, ctx, tenantID, "cus_clawback_order")

	legacy, err := svc.Grant(ctx, tenantID, credit.GrantInput{
		Currency:   "USD",
		CustomerID: custID, AmountCents: 5000, Description: "legacy",
	})
	if err != nil {
		t.Fatalf("legacy grant: %v", err)
	}
	promo, err := svc.Grant(ctx, tenantID, credit.GrantInput{
		Currency:   "USD",
		CustomerID: custID, AmountCents: 5000, Description: "promo",
		GrantKind: domain.GrantKindPromotional,
	})
	if err != nil {
		t.Fatalf("promo grant: %v", err)
	}

	if _, err := svc.Adjust(ctx, tenantID, credit.AdjustInput{
		Currency:   "USD",
		CustomerID: custID, AmountCents: -3000, Description: "correction",
	}); err != nil {
		t.Fatalf("adjust: %v", err)
	}

	if got := blockConsumed(t, db, ctx, tenantID, promo.ID); got != 3000 {
		t.Errorf("promo consumed = %d, want 3000 (clawback drains promo first)", got)
	}
	if got := blockConsumed(t, db, ctx, tenantID, legacy.ID); got != 0 {
		t.Errorf("legacy consumed = %d, want 0", got)
	}
}

// TestApplyToInvoice_RefusesAnInvoicePaidInMoney pins ADR-088's 2026-12-09
// amendment at the store: credit pays only a usage invoice. An invoice the
// operator makes (billing reason manual, or none), and a top-up, are refused
// under the row lock, with the balance untouched. So a top-up's commit grant
// can never pay for the top-up itself (ADR-078 D4).
//
// Mutation: drop the PaidFromCreditOnly refusal in ApplyToInvoiceAtomic.
func TestApplyToInvoice_RefusesAnInvoicePaidInMoney(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	svc := credit.NewService(credit.NewPostgresStore(db))
	tenantID := testutil.CreateTestTenant(t, db, "Credit Refuses Money Invoices")
	custID := seedCustomer(t, db, ctx, tenantID, "cus_paid_in_money")
	if _, err := svc.Grant(ctx, tenantID, credit.GrantInput{
		Currency: "USD", CustomerID: custID, AmountCents: 50000, Description: "existing balance",
	}); err != nil {
		t.Fatalf("grant: %v", err)
	}

	for i, reason := range []domain.InvoiceBillingReason{"", domain.BillingReasonManual, domain.BillingReasonTopup} {
		var lines []domain.InvoiceLineItem
		if reason == domain.BillingReasonTopup {
			granted := int64(12000) // a top-up holds one line, its commit line
			lines = []domain.InvoiceLineItem{{LineType: domain.LineTypeAddOn, Description: "Prepaid credit", Currency: "USD",
				Quantity: 1, UnitAmountCents: 10000, AmountCents: 10000, TotalAmountCents: 10000, CommitGrantedCents: &granted}}
		}
		inv, err := testutil.CreateInvoice(ctx, invoice.NewPostgresStore(db), tenantID, domain.Invoice{
			BillingReason: reason, CustomerID: custID, InvoiceNumber: fmt.Sprintf("HC-MONEY-%d", i),
			Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending, Currency: "USD",
			TaxFacts:      domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK},
			SubtotalCents: 10000, TotalAmountCents: 10000, AmountDueCents: 10000,
		}, lines)
		if err != nil {
			t.Fatalf("%q: seed invoice: %v", reason, err)
		}
		applied, err := svc.ApplyToInvoice(ctx, tenantID, custID, inv.ID, 10000, inv.InvoiceNumber)
		if applied != 0 || !errors.Is(err, errs.ErrInvalidState) || !strings.Contains(err.Error(), "credit pays only usage invoices") {
			t.Errorf("%q: applied %d, err %v; want 0 and the usage-only refusal", reason, applied, err)
		}
	}
	bal, err := testutil.BalanceUSD(svc.GetBalance(ctx, tenantID, custID))
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal.BalanceCents != 50000 {
		t.Errorf("balance = %d, want 50000 (untouched)", bal.BalanceCents)
	}
}

// TestApplyToInvoice_SkipsSettledInvoice pins the stale-due race fix (ADR-078
// D6): a drain whose caller pre-read the invoice before a concurrent settle
// must no-op — pre-fix it silently burned credits into an already-paid
// invoice (usage entry + credits_applied bump against amount_due already 0).
func TestApplyToInvoice_SkipsSettledInvoice(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	store := credit.NewPostgresStore(db)
	svc := credit.NewService(store)
	tenantID := testutil.CreateTestTenant(t, db, "Apply Skips Settled")
	custID := seedCustomer(t, db, ctx, tenantID, "cus_apply_settled")

	if _, err := svc.Grant(ctx, tenantID, credit.GrantInput{
		Currency:   "USD",
		CustomerID: custID, AmountCents: 30000, Description: "balance",
	}); err != nil {
		t.Fatalf("grant: %v", err)
	}

	invID := seedPayableInvoice(t, db, ctx, tenantID, custID, 10000, "HC-APPLY-SETTLED")
	if _, err := invoice.NewPostgresStore(db).MarkPaidOffline(ctx, tenantID, invID, time.Now(), nil, nil); err != nil {
		t.Fatalf("mark paid: %v", err)
	}

	// The caller's stale pre-read said $100 due; the in-tx re-read sees paid.
	applied, err := svc.ApplyToInvoice(ctx, tenantID, custID, invID, 10000, "HC-APPLY-SETTLED")
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied != 0 {
		t.Fatalf("applied = %d, want 0 — invoice already settled", applied)
	}
	bal, err := testutil.BalanceUSD(svc.GetBalance(ctx, tenantID, custID))
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal.BalanceCents != 30000 {
		t.Errorf("balance = %d, want 30000 (no silent burn into a paid invoice)", bal.BalanceCents)
	}
}

// TestApplyToInvoice_DrawsNothingUnlessFinalized pins the store's status
// check: credit is drawn only on a finalized invoice. A draft, a voided and a
// written-off invoice with money still due draw nothing and leave the balance
// as it was. invoice.Service.CollectFromCredit leaves this check to the store.
//
// Mutation: drop the InvoiceFinalized check in ApplyToInvoiceAtomic.
func TestApplyToInvoice_DrawsNothingUnlessFinalized(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	svc := credit.NewService(credit.NewPostgresStore(db))
	tenantID := testutil.CreateTestTenant(t, db, "Apply Only Finalized")
	custID := seedCustomer(t, db, ctx, tenantID, "cus_apply_finalized")
	if _, err := svc.Grant(ctx, tenantID, credit.GrantInput{
		Currency: "USD", CustomerID: custID, AmountCents: 30000, Description: "balance",
	}); err != nil {
		t.Fatalf("grant: %v", err)
	}

	for _, status := range []domain.InvoiceStatus{domain.InvoiceDraft, domain.InvoiceVoided, domain.InvoiceUncollectible} {
		number := "HC-APPLY-" + string(status)
		invID := seedPayableInvoice(t, db, ctx, tenantID, custID, 10000, number)
		// Set the status directly: the test needs each one with money due.
		tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE invoices SET status = $1 WHERE id = $2`, string(status), invID); err != nil {
			postgres.Rollback(tx)
			t.Fatalf("%s: set status: %v", status, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}

		applied, err := svc.ApplyToInvoice(ctx, tenantID, custID, invID, 10000, number)
		if applied != 0 || err != nil {
			t.Errorf("%s: applied %d, err %v; want 0 and no error", status, applied, err)
		}
	}
	bal, err := testutil.BalanceUSD(svc.GetBalance(ctx, tenantID, custID))
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal.BalanceCents != 30000 {
		t.Errorf("balance = %d, want 30000 (untouched)", bal.BalanceCents)
	}
}

// outboxEvents returns the event_types enqueued for the tenant, oldest first.
func outboxEvents(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, eventType string) []map[string]any {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx,
		`SELECT payload FROM webhook_outbox WHERE tenant_id = $1 AND event_type = $2 ORDER BY next_attempt_at, id`,
		tenantID, eventType)
	if err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan payload: %v", err)
		}
		out = append(out, decodeJSONMap(t, raw))
	}
	return out
}

// TestBalanceCrossingEvents pins the ADR-078 D8 alert semantics end-to-end on
// the real transactional outbox: value crossings (depleted / recovered)
// enqueue in the same tx as the ledger write, and payloads carry the
// balance. depleted says why the balance fell, as each writer states it:
// usage, adjustment, expiry, or refund when a note takes bought credit back.
// A ledger write never queues credit.balance_low, which follows the live
// figure (gate.Warner), but the falls it leaves give that event its reason
// (BalanceLowDataTx).
func TestBalanceCrossingEvents(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	store := credit.NewPostgresStore(db)
	store.SetOutboxEnqueuer(webhook.NewOutboxStore(db))
	svc := credit.NewService(store)
	tenantID := testutil.CreateTestTenant(t, db, "Balance Crossings")
	custID := seedCustomer(t, db, ctx, tenantID, "cus_crossings")

	// Arm the low threshold at $50.
	{
		tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tenant_settings (tenant_id, credit_balance_low_threshold_cents)
			VALUES ($1, 5000)
			ON CONFLICT (tenant_id) DO UPDATE SET credit_balance_low_threshold_cents = 5000
		`, tenantID); err != nil {
			t.Fatalf("set threshold: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}

	// 0 → 10000: recovered fires (0 → >0 crossing).
	if _, err := svc.Grant(ctx, tenantID, credit.GrantInput{
		Currency:   "USD",
		CustomerID: custID, AmountCents: 10000, Description: "fund",
	}); err != nil {
		t.Fatalf("grant: %v", err)
	}
	if got := len(outboxEvents(t, db, ctx, tenantID, domain.EventCreditBalanceRecovered)); got != 1 {
		t.Fatalf("recovered events after first grant = %d, want 1", got)
	}

	// 10000 → 3000 via drain crosses the $50 level, and queues no low event.
	target := seedPayableInvoice(t, db, ctx, tenantID, custID, 7000, "HC-CROSS-1")
	if _, err := svc.ApplyToInvoice(ctx, tenantID, custID, target, 7000, "HC-CROSS-1"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := len(outboxEvents(t, db, ctx, tenantID, domain.EventCreditBalanceLow)); got != 0 {
		t.Fatalf("low events from a ledger write = %d, want 0", got)
	}
	reasonSince := func(since time.Time) any {
		t.Helper()
		tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer postgres.Rollback(tx)
		data, err := store.BalanceLowDataTx(ctx, tx, tenantID, custID, "USD", since, map[string]any{"threshold_cents": 5000})
		if err != nil {
			t.Fatalf("low data: %v", err)
		}
		return data["reason"]
	}
	beforeAdjust := time.Now()
	if r := reasonSince(beforeAdjust); r != "usage" {
		t.Errorf("low reason with no fall since = %v, want usage", r)
	}

	// 3000 → 0 via clawback: depleted fires.
	if _, err := svc.Adjust(ctx, tenantID, credit.AdjustInput{
		Currency:   "USD",
		CustomerID: custID, AmountCents: -3000, Description: "zero out",
	}); err != nil {
		t.Fatalf("adjust: %v", err)
	}
	depleted := outboxEvents(t, db, ctx, tenantID, domain.EventCreditBalanceDepleted)
	if len(depleted) != 1 {
		t.Fatalf("depleted events = %d, want 1", len(depleted))
	}
	if depleted[0]["reason"] != "adjustment" {
		t.Errorf("depleted reason = %v, want adjustment", depleted[0]["reason"])
	}
	if r := reasonSince(beforeAdjust); r != "adjustment" {
		t.Errorf("low reason after the clawback = %v, want adjustment", r)
	}

	// 0 → 2000: recovered fires again (complement of depleted — without it a
	// consumer's depleted state could never clear).
	if _, err := svc.Grant(ctx, tenantID, credit.GrantInput{
		Currency:   "USD",
		CustomerID: custID, AmountCents: 2000, Description: "top back up",
	}); err != nil {
		t.Fatalf("second grant: %v", err)
	}
	recovered := outboxEvents(t, db, ctx, tenantID, domain.EventCreditBalanceRecovered)
	if len(recovered) != 2 {
		t.Fatalf("recovered events = %d, want 2", len(recovered))
	}
	if b := recovered[1][domain.WebhookResourceCreditBalance].(map[string]any); b["balance_cents"] != float64(2000) {
		t.Errorf("recovered payload balance = %v, want 2000", b["balance_cents"])
	}
	if _, ok := recovered[1]["reason"]; ok {
		t.Errorf("recovered payload = %v, want no reason: only a fall carries one", recovered[1])
	}

	// 2000 → 0 when that grant expires a minute back, before and after the
	// sweep writes it off, stamped at the expiry.
	beforeExpiry := time.Now().Add(-2 * time.Minute)
	expireNow(t, db, ctx, tenantID, custID)
	if r := reasonSince(beforeExpiry); r != "expiry" {
		t.Errorf("low reason after the expiry, before the sweep = %v, want expiry", r)
	}
	if _, errsList := svc.ExpireCredits(ctx); len(errsList) > 0 {
		t.Fatalf("sweep: %v", errsList)
	}
	if r := reasonSince(beforeExpiry); r != "expiry" {
		t.Errorf("low reason after the sweep = %v, want expiry", r)
	}
	// 1000 of a top-up's credit → 0 when a note takes it back.
	topup := seedPayableInvoice(t, db, ctx, tenantID, custID, 900, "HC-CROSS-TOPUP")
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := svc.GrantCommitForInvoiceTx(ctx, tx, tenantID, custID, topup, "HC-CROSS-TOPUP", "USD", 1000, nil); err != nil {
		t.Fatalf("top-up grant: %v", err)
	}
	if err := svc.TakeBackForTopupNoteTx(ctx, tx, tenantID, domain.TopupTakeBack{
		InvoiceID: topup, CreditNoteID: "hc_cn_cross", CreditNoteNumber: "CN-CROSS",
		CreditCents: 1000, RefundedGrossCents: 900, GrossPaidCents: 900,
	}); err != nil {
		t.Fatalf("take back: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	var reasons []any
	for _, e := range outboxEvents(t, db, ctx, tenantID, domain.EventCreditBalanceDepleted) {
		reasons = append(reasons, e["reason"])
	}
	if len(reasons) != 3 || reasons[1] != "expiry" || reasons[2] != "refund" {
		t.Errorf("depleted reasons = %v, want [adjustment expiry refund]", reasons)
	}
	// The safest fall names the low event: refund over expiry over adjustment.
	if r := reasonSince(beforeExpiry); r != "refund" {
		t.Errorf("low reason after the expiry and the take-back = %v, want refund", r)
	}
}

// expireNow moves every grant of the customer that has credit left past its
// expiry, as time does.
func expireNow(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, custID string) {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `UPDATE customer_credit_ledger SET expires_at = NOW() - INTERVAL '1 minute'
		WHERE customer_id = $1 AND amount_cents > consumed_cents AND entry_type = 'grant'`, custID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// decodeJSONMap unmarshals an outbox payload for assertions.
func decodeJSONMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return m
}
