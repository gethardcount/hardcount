package domain

// CreditNoteRefundNeedsAttentionSQL is true for an issued credit note whose
// refund the operator must look at. The list's filter and the dashboard's
// count both use it. The refund is:
//
//   - failed: the customer was not refunded;
//   - unknown: Stripe gave no clear answer. Only RetryRefund settles it. An
//     operator who refunds by hand in Stripe instead may pay twice;
//   - pending for over 72 hours: some days are normal, and this is longer;
//   - none for over an hour, though there is an amount to refund: the result
//     was never saved, because of a crash or a failed write. RetryRefund looks
//     for the refund at Stripe before it makes one.
const CreditNoteRefundNeedsAttentionSQL = `status = 'issued' AND (refund_status IN ('failed', 'unknown') OR (refund_status = 'pending' AND updated_at < now() - interval '72 hours') OR (refund_status = 'none' AND refund_amount_cents > 0 AND updated_at < now() - interval '1 hour'))`
