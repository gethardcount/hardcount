// Dialog and toast words on the subscription page that depend on state.
// Dates come in already formatted, so this stays plain data for the unit tests.

export interface ToastCopy {
  title: string
  description?: string
}

// After "Schedule cancellation". effectiveLabel is the server's
// cancel_effective_at, formatted: the end of the current period.
export function scheduleCancelToast(effectiveLabel: string | undefined): ToastCopy {
  if (effectiveLabel) {
    return { title: 'Cancellation scheduled', description: `Cancels at the end of the current period, ${effectiveLabel}.` }
  }
  return { title: 'Cancellation scheduled', description: 'Cancels at the end of the current period.' }
}

// The "Immediately" choice and the typed confirm after it. Cancelling now
// bills a final invoice for time and usage so far (billing.Engine
// priceFinalOnCancel), and keeps a fee billed in advance and every invoice
// already made as they are, so the words name both.
export const CANCEL_IMMEDIATELY_SENTENCE =
  "Ends the subscription now. Time and usage so far go on a final invoice. Fees already billed stay billed, and unpaid invoices stay owed. This can't be undone."

// "Change plan" moves the subscription at the end of the current period: the period
// close bills the period on the current plan, then applies the change
// (subscription.Service.SchedulePlanChange). periodEndLabel is the current
// period's end, formatted as the page shows it; nothing moves money now.
export function changePlanHelper(periodEndLabel: string | undefined): string {
  const when = periodEndLabel ? `at the end of the current period, ${periodEndLabel}` : 'at the end of the current period'
  return `The new plan starts ${when}. Until then the subscription stays on its current plan, and nothing is charged or credited now.`
}

// After "Change plan": the change is scheduled. effectiveLabel is the
// subscription's pending_plan_effective_at, formatted, as the server returned
// it.
export function planChangeToast(effectiveLabel: string | undefined): ToastCopy {
  return {
    title: 'Plan change scheduled',
    description: effectiveLabel ? `The new plan starts ${effectiveLabel}.` : 'The new plan starts at the next billing period.',
  }
}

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
