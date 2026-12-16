// Plain labels for the server's attention reason codes. The server sends a
// typed code; the dashboard owns the words, so wording changes need no
// server release. Shared by the invoice page notice and the invoice list,
// so the two never disagree. A raw code ("payment_anomaly") is never shown:
// an unmapped reason falls back to a generic label.

const REASON_LABELS: Record<string, string> = {
  tax_calculation_failed: 'Tax calculation failed',
  tax_location_required: 'Customer address required',
  payment_failed: 'Payment failed',
  payment_unconfirmed: 'Confirming payment',
  payment_processing: 'Payment processing',
  payment_scheduled: 'Payment scheduled',
  awaiting_payment: 'Awaiting first charge',
  topup_awaiting_payment: 'Awaiting payment',
  no_payment_method: 'No payment method',
  // A double charge, an amount or currency mismatch, or a payment that
  // arrived on a voided invoice: someone must look at it.
  payment_anomaly: 'Payment needs review',
  // Stripe refused the amount, not the card: no automatic step will collect
  // it, so the operator voids it or records a payment.
  amount_below_minimum: 'Below Stripe\u2019s minimum charge',
  // A usage invoice credit does not cover yet: no card is charged for it,
  // and the customer's next credit purchase pays it.
  paid_from_credit: 'Awaiting credit',
  // A refund made in the Stripe dashboard that Hardcount did not record
  // (ADR-134): the operator records it, attaches it or dismisses it.
  refunded_in_stripe: 'Refunded in Stripe',
  // A chargeback open on a top-up's payment, a dispute the customer's bank
  // won, and a lost one Stripe later recorded as won.
  dispute_open: 'Payment disputed',
  dispute_lost: 'Dispute lost',
  dispute_won_after_loss: 'Dispute won after loss',
}

// attentionFilterLabel names the invoice list's attention filter
// (?attention=), which Home's top-up lines open. Null for a value the list
// does not know.
export function attentionFilterLabel(value: string): string | null {
  switch (value) {
    case 'dispute_open': return 'Top-up payment disputed'
    case 'outside_return_unrecorded': return 'Refund or lost dispute not recorded'
    default: return null
  }
}

export function attentionReasonLabel(reason: string, code?: string): string {
  // Codes that share payment_processing: the customer is on the payment
  // page, a charge is being confirmed with Stripe, or a payment on a
  // written-off invoice is being confirmed.
  if (code === 'payment.page_open') return 'Customer is paying'
  if (code === 'payment.charge_held') return 'Confirming payment'
  if (code === 'payment.recovery_processing') return 'Payment in progress'
  // A failed payment the customer's bank wants them to confirm (3-D Secure):
  // the card is not refused, the customer has to act.
  if (code === 'payment.authentication_required') return 'Customer must confirm payment'
  // A queued invoice the automatic charge can't charge now is titled by its
  // cause, not "Payment scheduled": no Stripe key in this mode, or a key
  // Stripe refused.
  if (code === 'payment.stripe_not_connected') return 'Stripe not connected'
  if (code === 'payment.stripe_key_refused') return 'Stripe key refused'
  return REASON_LABELS[reason] ?? 'Needs attention'
}

// supportCode is the line that goes inside the notice's Details, so a
// screenshot sent to support still names the exact case.
export function supportCodeLine(code: string | undefined): string | null {
  return code ? `Support code: ${code}` : null
}
