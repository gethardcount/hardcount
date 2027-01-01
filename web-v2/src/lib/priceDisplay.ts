// Shows prices. A price of one unit comes as text, in cents, and is shown with
// every digit. Work only on the text, because a number would change digits:
// 0.0000275 could become 0.27500000000000002 for 10,000 units. Whole amounts
// get two decimals ($5.00).
//
// Tokens are shown for 1M, as AI providers do. Anything else is shown for one
// unit ("$0.0014 / second"). The currency is always that of the price or plan,
// and never the account's default.

import { getCurrencySymbol } from './api'

// What a plan's price and a price list's price have in common.
export interface PricedRule {
  currency?: string
  unit_amount_cents?: string
}

// shiftDecimal moves the point in a text to the right.
export function shiftDecimal(s: string, places: number): string {
  const neg = s.startsWith('-')
  const [rawInt, rawFrac = ''] = (neg ? s.slice(1) : s).split('.')
  const digits = rawInt + rawFrac
  const point = rawInt.length + places
  let out: string
  if (point <= 0) {
    out = '0.' + '0'.repeat(-point) + digits
  } else if (point >= digits.length) {
    out = digits + '0'.repeat(point - digits.length)
  } else {
    out = digits.slice(0, point) + '.' + digits.slice(point)
  }
  out = out.replace(/^0+(?=\d)/, '')
  if (out.includes('.')) out = out.replace(/\.?0+$/, '')
  return (neg ? '-' : '') + (out === '' ? '0' : out)
}

// money shows a price in cents, times 10^shift, with at least two decimals and
// never rounded. Without a currency it shows none, and does not guess.
export function money(cents: string, shift: number, currency: string | undefined): string {
  let v = shiftDecimal(cents, shift - 2)
  const frac = v.split('.')[1] ?? ''
  if (frac.length < 2) v = (frac.length === 0 ? v + '.' : v) + '0'.repeat(2 - frac.length)
  return (currency ? getCurrencySymbol(currency) : '') + v
}

// singular takes the s off a unit, for "per second".
export function singular(unit: string): string {
  return unit.length > 1 && unit.endsWith('s') ? unit.slice(0, -1) : unit
}

// unitScale says for how many units to show a price: 1M for tokens, and
// otherwise one.
export function unitScale(unit: string): { scale: number; per: string } {
  // Some meters say 'token'.
  const perMillion = unit.trim().toLowerCase() === 'tokens' || unit.trim().toLowerCase() === 'token'
  return {
    scale: perMillion ? 6 : 0,
    per: perMillion ? '1M tokens' : singular(unit || 'unit'),
  }
}

// priceRate shows a price with its unit. unit is the meter's, or '' for "per
// unit".
export function priceRate(r: PricedRule, unit: string): string {
  const { scale, per } = unitScale(unit)
  return `${money(r.unit_amount_cents ?? '0', scale, r.currency)} / ${per}`
}

// invoiceLineRate shows the price on an invoice line. For tokens it is "$3.00 /
// 1M tokens", as on the Pricing page. For anything else it returns rate, which
// the caller has made with formatRate.
export function invoiceLineRate(
  li: { unit_amount_decimal?: string; meter_unit?: string },
  currency: string | undefined,
  fallback: string,
): string {
  if (!li.meter_unit || !li.unit_amount_decimal) return fallback
  const { scale, per } = unitScale(li.meter_unit)
  if (scale === 0) return fallback
  return `${money(li.unit_amount_decimal, scale, currency)} / ${per}`
}
