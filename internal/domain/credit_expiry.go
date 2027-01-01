package domain

import (
	"slices"
	"strings"
)

// creditDrawAsOfIssueReasons are the billing reasons of the invoices that may
// use a grant that was live when they were issued:
//
//   - subscription_cycle, issued at the period's end;
//   - subscription_cancel, issued at the cancel. One from an older release may
//     be issued later than that, and then uses fewer grants, never more.
var creditDrawAsOfIssueReasons = []InvoiceBillingReason{BillingReasonSubscriptionCycle, BillingReasonSubscriptionCancel}

// DrawsCreditAsOfIssue reports whether an invoice with this billing reason may
// use a grant that was live when it was issued, however late it is collected
// (ADR-071). Any other invoice may use only the grants that are live when it
// is collected.
//
// So credit that was live when the usage ended pays for it. A grant that
// expires at that very instant counts as live: all the usage came before it,
// and "valid through Nov 30" is stored as the midnight at which November ends.
func DrawsCreditAsOfIssue(reason InvoiceBillingReason) bool {
	return slices.Contains(creditDrawAsOfIssueReasons, reason)
}

// CreditDrawOwedSQL returns a SQL condition that is true while an invoice is
// still to use the grant aliased g. While it is true, the grant must not be
// written off as expired (ADR-071). That is so in two cases:
//
//   - An active subscription of the customer is due at or before the grant
//     expires. Closing its period uses the grant.
//   - An invoice of DrawsCreditAsOfIssue, issued at or before the grant
//     expires, waits to be collected. A voided one does not count, because a
//     void clears auto_charge_pending.
//
// Both compare with <=, as the use of credit does. With < a grant that expires
// just when the period is due would be written off first, and the invoice
// would stay unpaid.
//
// Closing a period moves the due date and adds the invoice in one transaction,
// so there is no moment when neither case is true. A cancel has such a moment:
// a grant that expires while the cancel is being worked out can be written
// off, and the final invoice then does not use it.
//
// It is never NULL, so it can be used under NOT.
func CreditDrawOwedSQL(g string) string {
	return `(EXISTS (
			SELECT 1 FROM subscriptions s
			 WHERE s.tenant_id = ` + g + `.tenant_id AND s.customer_id = ` + g + `.customer_id
			   AND s.status = 'active'
			   AND ` + SubscriptionDueInstantSQL("s") + ` <= ` + g + `.expires_at)
		OR ` + creditDrawPendingSQL(g) + `)`
}

// creditDrawPendingSQL is the second case of CreditDrawOwedSQL.
func creditDrawPendingSQL(g string) string {
	return `EXISTS (
			SELECT 1 FROM invoices i
			 WHERE ` + creditDrawPendingWhereSQL(g) + `)`
}

// TopupGrant is a top-up's grant as a credit note on the top-up sees it, at
// the note's time.
type TopupGrant struct {
	GrantID             string
	GrantedCents        int64 // G
	RevokedByNotesCents int64 // K, the credit every note on the top-up revoked
	// LiveRemainingCents is what is left of the grant at that time, and 0 once
	// it has expired, written off or not.
	LiveRemainingCents int64
	// PendingDrawInvoice is the number of the customer's oldest invoice that
	// is still to use the grant, or "" when there is none
	// (CreditDrawPendingInvoiceSQL).
	PendingDrawInvoice string
}

// TopupRevocation is the credit that an issued credit note takes back from a
// top-up's grant.
type TopupRevocation struct {
	InvoiceID        string // the top-up
	CreditNoteID     string
	CreditNoteNumber string // names the note in the ledger entry
	CreditCents      int64  // the credit revoked
	// RefundedGrossCents is the note's total, and GrossPaidCents what was paid
	// for the top-up, both with tax. The ledger entry records them.
	RefundedGrossCents int64
	GrossPaidCents     int64
	// LostDispute makes the ledger entry say that the credit was taken back
	// after a lost dispute, not for a refund.
	LostDispute bool
}

// CreditDrawPendingInvoiceSQL selects the number of the oldest invoice in the
// second case of CreditDrawOwedSQL, for the grant aliased g. A grant without
// an expiry counts for every invoice. While there is one, unused credit cannot
// be refunded: the usage is billed, but its credit has not left the balance.
func CreditDrawPendingInvoiceSQL(g string) string {
	return `SELECT i.invoice_number
		FROM invoices i
		WHERE ` + creditDrawPendingWhereSQL(g) + `
		ORDER BY i.created_at, i.id
		LIMIT 1`
}

// CustomerDrawsPendingSQL is a FROM list of the customer's invoices, aliased
// i, that are still to be paid from credit. The customer is given as SQL
// expressions. It has every usage invoice that waits to be collected, because
// only credit pays those (Invoice.PaidFromCreditOnly). CreditDrawOwedSQL
// counts fewer: only those that may use a grant that was live when they were
// issued.
func CustomerDrawsPendingSQL(tenantID, customerID string) string {
	return `(SELECT ` + tenantID + ` AS tenant_id, ` + customerID + ` AS customer_id) g
		   JOIN invoices i ON i.tenant_id = g.tenant_id AND i.customer_id = g.customer_id
			   AND ` + PaidFromCreditOnlySQL("i") + `
			   AND i.auto_charge_pending`
}

// creditDrawPendingWhereSQL is the condition both forms above use, for an
// invoice aliased i and a grant aliased g: the invoice was issued while the
// grant was live, and waits to be collected.
func creditDrawPendingWhereSQL(g string) string {
	reasons := make([]string, len(creditDrawAsOfIssueReasons))
	for i, r := range creditDrawAsOfIssueReasons {
		reasons[i] = "'" + string(r) + "'"
	}
	return `i.tenant_id = ` + g + `.tenant_id AND i.customer_id = ` + g + `.customer_id
			   AND i.billing_reason IN (` + strings.Join(reasons, ",") + `)
			   AND (` + g + `.expires_at IS NULL OR i.issued_at <= ` + g + `.expires_at)
			   AND i.auto_charge_pending`
}
