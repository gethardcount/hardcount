// Dialog words on the subscription page that depend on state.
// Dates come in already formatted, so this stays plain data for the unit tests.

// The typed confirm of a cancel. A cancel bills a final invoice for time and
// usage so far (billing.Engine priceFinalOnCancel), and keeps a fee billed in
// advance and every invoice already made as they are, so the words name both.
export const CANCEL_IMMEDIATELY_SENTENCE =
  "Ends the subscription now. Time and usage so far go on a final invoice. Fees already billed stay billed, and unpaid invoices stay owed. This can't be undone."

// billingCycleChoice: the billing cycle of a new subscription, in an
// operator's words, for its plan's interval. A monthly plan (or none chosen
// yet) starts each period on the 1st (calendar; the first period runs to the
// 1st) or on the day it starts (anniversary). A yearly plan renews on the day
// it starts either way, so it offers no choice.
export type BillingCycleChoice =
  | { kind: 'choose'; options: { value: 'calendar' | 'anniversary'; label: string }[] }
  | { kind: 'fixed'; sentence: string }

export function billingCycleChoice(interval: string | undefined): BillingCycleChoice {
  if (interval === 'yearly') return { kind: 'fixed', sentence: 'Renews on the day it starts, each year.' }
  return { kind: 'choose', options: [
    { value: 'calendar', label: 'The 1st of each month' },
    { value: 'anniversary', label: 'The day it starts, each month' },
  ] }
}
