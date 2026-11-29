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

// After "Pause collection". resumesLabel is the formatted resumes_at the
// server saved, if any. "Saved as drafts until" bounds when NEW invoices
// are drafts; it must not say they get charged on resume: a period that
// ended while paused keeps its draft for good (subscription.Service
// ResumeCollection, billing.Engine reads the pause at the cycle close).
export function pauseCollectionToast(resumesLabel: string | undefined): ToastCopy {
  return resumesLabel
    ? { title: 'Collection paused', description: `New invoices are saved as drafts until ${resumesLabel}.` }
    : { title: 'Collection paused', description: 'New invoices are saved as drafts until you resume collection.' }
}

// The pause dialog sentence. Drafts made while paused are never charged by
// themselves; the operator finalizes one to collect it (finalize collects
// through the billing engine's collector). The pause does not stop a dunning
// run already open on an unpaid invoice (ADR-036 amendment 2026-10-22), and
// this dialog is where the operator decides, so it says so here.
export const PAUSE_DIALOG_SENTENCE =
  'New invoices are saved as drafts and not charged. Drafts made while paused stay drafts after you resume; finalize them to collect. ' +
  'Payment retries already running on unpaid invoices continue. To stop them, void each invoice or mark it uncollectible.'

// The "Immediately" choice and the typed confirm after it. Cancelling now
// bills a final invoice for time and usage so far (billing.Engine
// priceFinalOnCancel), and keeps a fee billed in advance and every invoice
// already made as they are, so the words name both.
export const CANCEL_IMMEDIATELY_SENTENCE =
  "Ends the subscription now. Time and usage so far go on a final invoice. Fees already billed stay billed, and unpaid invoices stay owed. This can't be undone."

// "Change plan" moves the item at the end of the current period: the period
// close bills the period on the current plan, then applies the change
// (subscription.Service.SchedulePlanChange). periodEndLabel is the current
// period's end, formatted as the page shows it; nothing moves money now.
export function changePlanHelper(periodEndLabel: string | undefined): string {
  const when = periodEndLabel ? `at the end of the current period, ${periodEndLabel}` : 'at the end of the current period'
  return `The new plan starts ${when}. Until then the item stays on its current plan, and nothing is charged or credited now.`
}

// After "Change plan": the change is scheduled. effectiveLabel is the item's
// pending_plan_effective_at, formatted, as the server returned it.
export function planChangeToast(effectiveLabel: string | undefined): ToastCopy {
  return {
    title: 'Plan change scheduled',
    description: effectiveLabel ? `The new plan starts ${effectiveLabel}.` : 'The new plan starts at the next billing period.',
  }
}
