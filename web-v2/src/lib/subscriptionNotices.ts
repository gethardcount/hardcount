// The customer page's words for the notices about a customer's plan. Plain
// data in, plain data out, so the unit tests can check every branch without
// rendering.

// The billing-failure notice. The attempt count goes in the title; the
// server's reason is the sentence; the next try or the stop follows it.
export function billingFailureTitle(f: { parked: boolean; attempts: number; max_attempts: number }): string {
  if (f.parked) return 'Billing has stopped'
  return `Billing failed (attempt ${f.attempts} of ${f.max_attempts})`
}

// The line after the server's reason. nextAttemptLabel is the formatted
// next_attempt_at, or undefined when the server sent none.
export function billingFailureNextLine(f: { parked: boolean; attempts: number }, nextAttemptLabel?: string): string | null {
  if (f.parked) {
    return `It failed ${f.attempts} ${f.attempts === 1 ? 'time' : 'times'}. No invoice is created until you retry.`
  }
  if (nextAttemptLabel) return `Next automatic try after ${nextAttemptLabel}.`
  return null
}

// The no-card notice. It used to promise the next invoice "will need manual
// follow-up", which is false: the invoice is emailed when it is finalized,
// and it is charged once a card is added.
export const NO_CARD_TITLE = 'No payment method'
export const NO_CARD_SENTENCE = "Renewals can't be charged until the customer adds a card."
