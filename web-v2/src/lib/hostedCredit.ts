// The texts of the customer's credit page (/credit/{token}). The data comes
// from GET /v1/public/cost-dashboard/{token}, and a purchase is POST
// .../topups.
import { formatCents } from './money.ts'
import { amountInputError, dollarsToWholeCents } from './priceInput.ts'
import type { GetPublicCostDashboard200CreditsItem } from './gen/schemas/getPublicCostDashboard200CreditsItem.ts'
import type { GetPublicCostDashboard200Purchase } from './gen/schemas/getPublicCostDashboard200Purchase.ts'

export type CreditOffer = NonNullable<GetPublicCostDashboard200Purchase>

export interface CreditFigure {
  currency: string
  cents: number
  pastZero: string | null
}

// creditFigures returns what is left in each currency, and never one sum. A
// customer without credit sees 0 in the currency that they can buy.
export function creditFigures(credits: GetPublicCostDashboard200CreditsItem[], offer: CreditOffer | null): CreditFigure[] {
  if (credits.length === 0) return offer ? [{ currency: offer.currency, cents: 0, pastZero: null }] : []
  return credits.map(c => ({
    currency: c.currency,
    cents: c.estimated_remaining_cents,
    pastZero: c.past_zero_cents > 0
      ? `${formatCents(c.past_zero_cents, c.currency)} past zero. Your next credit purchase pays it first.`
      : null,
  }))
}

// amountText writes cents for the amount box: 500 is "5.00".
export function amountText(cents: number): string {
  return `${Math.floor(cents / 100)}.${String(cents % 100).padStart(2, '0')}`
}

// purchaseAmount reads the amount that the customer typed. If it is below the
// smallest purchase, it says so without asking the server.
export function purchaseAmount(text: string, offer: CreditOffer): { ok: true; cents: number } | { ok: false; error: string } {
  const cents = dollarsToWholeCents(text)
  if (cents === null) return { ok: false, error: amountInputError(text, amountText(offer.min_amount_cents), true) }
  if (cents < offer.min_amount_cents) {
    return { ok: false, error: `The smallest purchase is ${formatCents(offer.min_amount_cents, offer.currency)}.` }
  }
  return { ok: true, cents }
}

const tryLater = 'We couldn’t start this purchase. Try again in a few minutes.'

// purchaseRefusal is the text when the purchase did not start. The server's
// refusals are written for the customer (customer.startPurchase,
// invoice.StartCustomerTopup), so show them. For a fault or no answer, the page
// has its own words.
export function purchaseRefusal(status: number, body: unknown): string {
  if (status === 401) return 'This link no longer works. Ask the sender for the current link.'
  const message = (body as { error?: { message?: unknown } } | null)?.error?.message
  const refusal = status >= 400 && (status < 500 || status === 503)
  return refusal && typeof message === 'string' && message.trim() !== '' ? message : tryLater
}

// loadErrorCopy is the text when the page cannot be shown. A 401 means that the
// link belongs to no customer.
export function loadErrorCopy(status: number): { title: string; body: string } {
  if (status === 401) {
    return {
      title: 'This link isn’t valid',
      body: 'It may have been mistyped, or replaced with a newer link. Ask the sender for the current link.',
    }
  }
  return { title: 'We couldn’t load your credit', body: 'Please try again in a few minutes.' }
}
