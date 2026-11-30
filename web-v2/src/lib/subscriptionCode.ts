// The name and code the dashboard gives a new subscription, so "Put on a
// plan" asks only for the plan and the billing cycle. The server still
// requires both, and a code is unique in the account and mode.
import { ApiError } from './api.ts'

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
// after the dashboard chose it. Any other refusal is shown as it is.
export function isTakenCodeError(err: unknown): boolean {
  return err instanceof ApiError && err.status === 409 && err.code === 'already_exists' && err.field === 'code'
}
