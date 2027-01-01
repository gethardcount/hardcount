// The cards on Home: what each counts, and how its number is shown.

import { amountsByCurrencyText, formatCents, type CurrencyAmount } from './money.ts'

// The text under each number

// From creditBalanceByCurrency (internal/analytics/overview.go): all entries of
// credit, added up for each currency.
export const CREDIT_HELD_DEFINITION =
  'Credit your customers hold in each currency, before invoices waiting for credit and usage not invoiced yet.'

// From creditSoldByCurrency (internal/analytics/overview.go): the credit that
// the top-ups gave. With a discount that is more than was paid.
export const CREDIT_SOLD_DEFINITION =
  'Credit bought with top-ups paid in this period. A discounted top-up counts the credit it gave, not its price.'

// From sumPaidRevenue (internal/analytics/overview.go): the payments for
// invoices paid in this time. Credit that was used is not counted a second
// time.
export const PAID_DEFINITION =
  'What customers paid for invoices paid in this period, by card or offline. Credit is counted once, when it was bought.'

// From usageBilledByCurrency (internal/analytics/overview.go): the usage lines
// of invoices issued in this time, without voided ones.
export const USAGE_BILLED_DEFINITION =
  'Usage on invoices issued in this period. Void invoices are not counted.'

// amountsCardValue shows an amount for each currency and never one sum. If
// there is none, it is 0 in the account's currency.
export function amountsCardValue(byCurrency: readonly CurrencyAmount[], currency: string): string {
  return amountsByCurrencyText(byCurrency) ?? formatCents(0, currency)
}

// currencyScopedHint adds that only the account's default currency counts.
// Otherwise an operator with customers in other currencies would not know that
// these are missing.
export function currencyScopedHint(hint: string, currency: string): string {
  return `${hint} · in ${currency.toUpperCase()} only`
}
