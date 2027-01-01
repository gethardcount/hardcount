// Words for the reasons why an invoice needs someone to act. The server sends
// only a code. The invoice page and the list both use these. Never show a code.
// An unknown one gets a general label.

const REASON_LABELS: Record<string, string> = {
  payment_failed: 'Payment failed',
  payment_unconfirmed: 'Confirming payment',
  payment_processing: 'Payment processing',
  payment_scheduled: 'Payment scheduled',
  topup_awaiting_payment: 'Awaiting payment',
  no_payment_method: 'No payment method',
  // Someone has to look at it: a payment came twice, had the wrong amount or
  // currency, or was for a voided invoice.
  payment_anomaly: 'Payment needs review',
  // A usage invoice that credit does not cover yet. No card is charged for it,
  // and the customer's next purchase of credit pays it.
  paid_from_credit: 'Awaiting credit',
  // A refund that was made in Stripe and is not recorded here (ADR-134). The
  // operator records, attaches or dismisses it.
  refunded_in_stripe: 'Refunded in Stripe',
  // A dispute about the payment of a top-up, and one that the customer's bank
  // won.
  dispute_open: 'Payment disputed',
  dispute_lost: 'Dispute lost',
}

// attentionFilterLabel names the filter ?attention= of the invoice list, to
// which Home links. It returns null for an unknown value.
export function attentionFilterLabel(value: string): string | null {
  switch (value) {
    case 'dispute_open': return 'Top-up payment disputed'
    case 'outside_return_unrecorded': return 'Refund made in Stripe not recorded'
    case 'payment_to_refund': return 'Payment to refund in Stripe'
    default: return null
  }
}

export function attentionReasonLabel(reason: string, code?: string): string {
  // Two cases of payment_processing: the customer is on the payment page, or
  // Stripe is confirming a charge.
  if (code === 'payment.page_open') return 'Customer is paying'
  if (code === 'payment.charge_held') return 'Confirming payment'
  // The card is not refused. The customer's bank wants them to confirm the
  // payment (3-D Secure).
  if (code === 'payment.authentication_required') return 'Customer must confirm payment'
  // An invoice that waits for its automatic charge, which cannot happen now.
  // Name the cause, and do not say "Payment scheduled".
  if (code === 'payment.stripe_not_connected') return 'Stripe not connected'
  if (code === 'payment.stripe_key_refused') return 'Stripe key refused'
  // An unpaid top-up that is too old to be paid.
  if (code === 'topup.offer_expired') return 'Offer expired'
  return REASON_LABELS[reason] ?? 'Needs attention'
}

// supportCodeLine is a line in the notice's Details, so that a screenshot for
// support names the exact case.
export function supportCodeLine(code: string | undefined): string | null {
  return code ? `Support code: ${code}` : null
}
