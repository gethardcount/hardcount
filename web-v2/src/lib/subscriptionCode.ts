// The name and code the dashboard gives a new subscription, so "Put on a
// plan" asks only for the plan and the billing cycle. The server still
// requires both, and a code is unique in the account and mode.
import { ApiError } from './api.ts'
import { firstTryUnanswered, outcomeUnknown } from './errorCopy.ts'
import type { CreateSubscriptionBody } from './gen/schemas/createSubscriptionBody.ts'

// newSubscriptionNames: the display name is the plan's name. The code is the
// customer's external ID and the plan's code, joined by a hyphen; each run of
// characters a code may not hold (anything but letters, digits, hyphens and
// underscores) becomes one hyphen. An external ID with nothing left falls
// back to the customer's Hardcount ID, which is a valid code.
export function newSubscriptionNames(
  customer: { id: string; external_id?: string | null },
  plan: { code: string; name: string },
): { code: string; display_name: string } {
  const own = (customer.external_id ?? '').replace(/[^A-Za-z0-9_-]+/g, '-').replace(/^-+|-+$/g, '')
  return { code: `${own || customer.id}-${plan.code}`, display_name: plan.name }
}

// firstFreeCode is base when no subscription has it, else base-2, base-3 and
// so on: the first one not in taken.
export function firstFreeCode(base: string, taken: readonly string[]): string {
  const used = new Set(taken)
  if (!used.has(base)) return base
  let n = 2
  while (used.has(`${base}-${n}`)) n++
  return `${base}-${n}`
}

// isTakenCodeError: the create's 409 for a code another subscription took
// after the dashboard read the codes: someone put this customer on this plan
// at that moment.
export function isTakenCodeError(err: unknown): boolean {
  return err instanceof ApiError && err.status === 409 && err.code === 'already_exists' && err.field === 'code'
}

export type CodeChoice = { kind: 'code'; code: string } | { kind: 'already_on_plan' }

// chooseSubscriptionCode picks the code from the subscriptions whose code
// contains base. A subscription of this customer, not canceled, on base or a
// numbered base-N means the customer is already on the plan: no second one,
// since a plan with no meters passes the server's overlap check and would
// bill its fee twice. Otherwise every holder is canceled or another
// customer's (two external IDs can clean to one string), and the first free
// code is used.
export function chooseSubscriptionCode(
  base: string,
  holders: readonly { code: string; customer_id: string; status: string }[],
  customerId: string,
): CodeChoice {
  const ours = new RegExp(`^${base.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}(-\\d+)?$`)
  if (holders.some(h => h.customer_id === customerId && h.status !== 'canceled' && ours.test(h.code))) {
    return { kind: 'already_on_plan' }
  }
  return { kind: 'code', code: firstFreeCode(base, holders.map(h => h.code)) }
}

export function alreadyOnPlanSentence(customerName: string, planName: string): string {
  return `${customerName} is already on ${planName}. Cancel that subscription first, or choose another plan.`
}

// One code and one Idempotency-Key per opening of the dialog. An answer that
// could not be read (no answer, a bare 5xx, or the first try still running)
// keeps the attempt: the next press resends its key and body, and the server
// replays the first answer instead of creating again. A taken code blocks
// creating until the dialog reopens. Any other answer that was read drops the
// attempt, so the next press reads the codes again under a new key.
export interface CreateAttempt { key: string; body: CreateSubscriptionBody }
export interface PressState { attempt: CreateAttempt | null; blocked: boolean }

export function afterAnswer(state: PressState, err: unknown): PressState {
  if (outcomeUnknown(err) || firstTryUnanswered(err)) return state
  if (isTakenCodeError(err)) return { attempt: null, blocked: true }
  return { attempt: null, blocked: false }
}

// attemptHeld reports whether the dialog holds a try whose answer was lost,
// with no resend running. The dialog then disables its fields, because a
// press resends that try's body, whatever the fields show. HELD_ATTEMPT_LINE
// is the line the dialog shows meanwhile.
export function attemptHeld(state: PressState, pending: boolean): boolean {
  return state.attempt !== null && !pending
}

export const HELD_ATTEMPT_LINE = "The first try may have gone through. Press Put on a plan again to check it: it won't be done twice. Closing starts over."
