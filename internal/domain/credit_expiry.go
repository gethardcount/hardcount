package domain

import (
	"slices"
	"strings"
	"time"
)

// creditDrawAsOfIssueReasons are the billing reasons of the invoices that test
// credit grant expiry at their issued_at, the end of the usage they bill:
//   - the close of a period (subscription_cycle), issued at the period end;
//   - a cancel's final invoice (subscription_cancel), issued at the cancel.
//     One an earlier release's scheduled cancel left was issued when it was
//     built, after the cancel, so it draws on fewer grants, never more.
//
// issued_at stays through a later finalize or collect.
var creditDrawAsOfIssueReasons = []InvoiceBillingReason{BillingReasonSubscriptionCycle, BillingReasonSubscriptionCancel}

// DrawsCreditAsOfIssue reports whether an invoice with this billing reason
// tests credit grant expiry at its issued_at, however late it is collected
// (ADR-071 §2). Every other invoice tests expiry at the instant it is
// collected.
//
// A grant that was live when the usage ended pays its invoice: Hardcount draws
// it when the period ends, or the plan ends, at or before expires_at. Stripe's
// eligibility list says "before" ("The invoice's period_end occurs before the
// credit grant's expires_at time"). Hardcount includes the boundary for two
// reasons. All of the period's usage happened before its end. And the
// dashboard stores "valid through Nov 30" as the next local midnight, which is
// the instant the November period ends.
func DrawsCreditAsOfIssue(reason InvoiceBillingReason) bool {
	return slices.Contains(creditDrawAsOfIssueReasons, reason)
}

// CreditDrawOwedSQL returns a SQL expression that is true while a draw that
// can still use the credit grant row aliased g is owed. While it is true, the
// expiry sweeps must not retire the grant (ADR-071 §2). A draw is owed in two
// cases:
//
//   - (i) An active subscription of the grant's customer is due
//     at or before the grant expires. Its close draws on the grant.
//   - (ii) A period invoice or a cancel's final invoice of the customer,
//     issued at or before the grant expires, is a draft or is queued for
//     collection. Its collection draws on the grant (DrawsCreditAsOfIssue).
//     A voided invoice is left out only because a void clears
//     auto_charge_pending in the same write: the rule does not test for
//     the voided status.
//
// Both cases compare with `<=`, because a block is live at t when
// t <= expires_at, which is the rule the drain uses. With `<`, a sweep that
// runs before the close would retire a grant that expires at the due
// instant, and the close would leave the invoice owed in full.
//
// For a period close, the hand-off between the two cases has no gap. The
// close moves the due instant and inserts the invoice queued for collection
// in one transaction. Finalize, which issues a usage draft an earlier release
// left, queues the invoice in the same write that finalizes it. So a sweep
// that reads this expression once, with no lock, never retires a grant that
// an owed close still needs.
//
// A cancel's final invoice has a gap before it is written. The cancel prices
// with no transaction open, and case (i) does not hold a grant that expires
// before the period end. A sweep between the cancel's instant and its commit
// retires a grant that expired in that time, and the final invoice draws
// nothing from it.
//
// Both terms are EXISTS, so the expression is never NULL and safe under NOT.
func CreditDrawOwedSQL(g string) string {
	return `(EXISTS (
			SELECT 1 FROM subscriptions s
			 WHERE s.tenant_id = ` + g + `.tenant_id AND s.customer_id = ` + g + `.customer_id
			   AND s.status = 'active'
			   AND ` + SubscriptionDueInstantSQL("s") + ` <= ` + g + `.expires_at)
		OR ` + creditDrawPendingSQL(g) + `)`
}

// creditDrawPendingSQL is case (ii) of CreditDrawOwedSQL as one EXISTS.
func creditDrawPendingSQL(g string) string {
	return `EXISTS (
			SELECT 1 FROM invoices i
			 WHERE ` + creditDrawPendingWhereSQL(g) + `)`
}

// PendingCreditDraw is the invoice CreditDrawPendingInvoiceSQL selects: one
// still to draw on a customer's credit.
type PendingCreditDraw struct {
	InvoiceNumber string
	Status        InvoiceStatus
	PeriodStart   time.Time
	PeriodEnd     time.Time
	Timezone      string
}

// TopupGrant is a top-up's grant as a credit note on the top-up reads it, at
// the note's instant.
type TopupGrant struct {
	GrantID               string
	GrantedCents          int64 // G
	TakenBackByNotesCents int64 // K, the credit every note on the top-up took back
	// LiveRemainingCents is what is left of the grant at the instant, 0 once
	// it is past its expires_at, swept or not.
	LiveRemainingCents int64
	// PendingDraw is the oldest issued invoice of the customer still to draw
	// on the grant (CreditDrawPendingInvoiceSQL), nil when none is.
	PendingDraw *PendingCreditDraw
}

// TopupTakeBack is the credit an issued credit note takes back from the
// grant its top-up funded.
type TopupTakeBack struct {
	InvoiceID        string // the top-up
	CreditNoteID     string
	CreditNoteNumber string // names the note in the ledger entry
	CreditCents      int64  // the credit taken back
	// RefundedGrossCents is the note's total, and GrossPaidCents what the
	// top-up was paid, tax included. The ledger entry records both.
	RefundedGrossCents int64
	GrossPaidCents     int64
	// LostDispute words the ledger entry as credit taken back after a lost
	// dispute, not refunded.
	LostDispute bool
}

// CreditDrawPendingInvoiceSQL selects the oldest invoice that holds case (ii)
// of CreditDrawOwedSQL for the grant row aliased g, as the columns of
// PendingCreditDraw in order: its number, status, billing period and time
// zone. No row when none is pending. A grant with no expiry is live for
// every invoice. An unused credit refund refuses while there is one: its
// usage is billed, but the credit the invoice will draw is still in the
// balance.
func CreditDrawPendingInvoiceSQL(g string) string {
	return `SELECT i.invoice_number, i.status, i.billing_period_start, i.billing_period_end, i.billing_timezone
		FROM invoices i
		WHERE ` + creditDrawPendingWhereSQL(g) + `
		ORDER BY i.created_at, i.id
		LIMIT 1`
}

// CustomerDrawsPendingSQL is a FROM list of the invoices, aliased i, that are
// still to draw on credit of the customer, given as SQL expressions: each
// usage invoice that is a draft or queued for collection. Only credit pays a
// usage invoice (Invoice.PaidFromCreditOnly), so the gate and the live balance
// count every one. The expiry hold (case (ii) of CreditDrawOwedSQL) keeps to
// the invoices that draw as of issue: a period close's and a cancel's.
func CustomerDrawsPendingSQL(tenantID, customerID string) string {
	return `(SELECT ` + tenantID + ` AS tenant_id, ` + customerID + ` AS customer_id) g
		   JOIN invoices i ON i.tenant_id = g.tenant_id AND i.customer_id = g.customer_id
			   AND ` + PaidFromCreditOnlySQL("i") + `
			   AND (i.status = 'draft' OR i.auto_charge_pending)`
}

// creditDrawPendingWhereSQL is the rule every form reads: an invoice row
// aliased i, issued while the grant row aliased g was live, that is a draft or
// queued for collection, so its collection is still to draw on the grant.
func creditDrawPendingWhereSQL(g string) string {
	reasons := make([]string, len(creditDrawAsOfIssueReasons))
	for i, r := range creditDrawAsOfIssueReasons {
		reasons[i] = "'" + string(r) + "'"
	}
	return `i.tenant_id = ` + g + `.tenant_id AND i.customer_id = ` + g + `.customer_id
			   AND i.billing_reason IN (` + strings.Join(reasons, ",") + `)
			   AND (` + g + `.expires_at IS NULL OR i.issued_at <= ` + g + `.expires_at)
			   AND (i.status = 'draft' OR i.auto_charge_pending)`
}
