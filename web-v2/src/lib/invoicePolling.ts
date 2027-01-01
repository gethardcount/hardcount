// How often the invoice page loads the invoice again.
// tests/pollInterval.test.ts checks it.
import { paymentIsUnresolved } from './status.ts'

// Only what is needed here, so that a test can pass a plain object.
type PollableInvoice = {
  status: string
  payment_status: string
  paid_at?: string | null
}

// pollIntervalForInvoice says how long to wait before loading the invoice
// again, so that the page shows a payment by itself:
//
// - 2s while a charge is being confirmed, which Stripe mostly does within a few
//   seconds
// - 5s after a payment failed, because the customer may pay on their page
// - 10s before the first charge
// - false if nothing more is expected
export function pollIntervalForInvoice(invoice?: PollableInvoice): number | false {
  if (!invoice) return false
  // A draft or a voided invoice does not change by itself. A written-off one
  // can: a charge from before (v0.12.0) may still be confirmed, and then it is
  // paid. If the page did not load again, it would still say that the payment
  // is being confirmed.
  if (invoice.status === 'draft' || invoice.status === 'voided') return false
  if (invoice.status === 'uncollectible' && !paymentIsUnresolved(invoice.payment_status)) return false
  // After the payment, go on for 30 seconds. The receipt and the details of the
  // card are saved a little later, and the activity would miss them.
  if (invoice.payment_status === 'succeeded' || invoice.payment_status === 'paid') {
    if (invoice.paid_at) {
      const paidAtMs = Date.parse(invoice.paid_at)
      // eslint-disable-next-line no-restricted-syntax -- poll-freshness window is real elapsed wall-clock
      if (!isNaN(paidAtMs) && Date.now() - paidAtMs < 30_000) return 5000
    }
    return false
  }
  // Stripe answers soon.
  if (paymentIsUnresolved(invoice.payment_status)) return 2000
  // It failed, and waits for the operator or the customer.
  if (invoice.payment_status === 'failed') return 5000
  // Waits for the first charge or for a card.
  if (invoice.status === 'finalized' && invoice.payment_status === 'pending') return 10000
  return false
}
