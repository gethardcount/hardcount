// The name and code the dashboard gives a new subscription, so "Put on a
// plan" asks only for the plan and the billing cycle. The server still
// requires both, and a code is unique in the account and mode.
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

// CreateAttempt is one create as sent: its Idempotency-Key and its body.
export interface CreateAttempt { key: string; body: CreateSubscriptionBody }

// afterAnswer is the attempt the dialog keeps after a failed create. It keeps
// one whose answer could not be read (no answer, a bare 5xx, or the first try
// still running): the next press resends its key and body, and the server
// replays the first answer instead of creating again. Any other answer drops
// it, so the next press picks a free code under a new key.
export function afterAnswer(attempt: CreateAttempt | null, err: unknown): CreateAttempt | null {
  return outcomeUnknown(err) || firstTryUnanswered(err) ? attempt : null
}

// attemptHeld reports whether the dialog holds a try whose answer was lost,
// with no resend running. The dialog then disables its fields, because a
// press resends that try's body, whatever the fields show. HELD_ATTEMPT_LINE
// is the line the dialog shows meanwhile.
export function attemptHeld(attempt: CreateAttempt | null, pending: boolean): boolean {
  return attempt !== null && !pending
}

export const HELD_ATTEMPT_LINE = "The first try may have gone through. Press Put on a plan again to check it: it won't be done twice. Closing starts over."
