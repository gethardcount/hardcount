import type { PriceShape } from './api'
import { amountInputError, dollarsToRateCents } from './priceInput'

// The price form's value, as typed: the rate per unit, in currency units. It
// goes out as decimal cents (dollarsToRateCents), so sub-cent rates stay
// exact.
export interface PriceShapeInput {
  unitAmount: string
}

// The box an error belongs under.
export type ShapeField = 'unitAmount'
export interface ShapeError { field: ShapeField; message: string }

// buildPriceShape turns the form into the request's shape, or the error to
// show under the box. Nothing is rounded or filled in. The server accepts 0
// as a deliberate free rate, so a blank box is refused here: the server
// cannot tell it from a typed 0. A negative is refused here too.
export function buildPriceShape(f: PriceShapeInput): { shape: PriceShape } | { error: ShapeError } {
  const cents = dollarsToRateCents(f.unitAmount)
  if (cents === null || cents.startsWith('-')) {
    const why = amountInputError(f.unitAmount, '0.01', false)
    return { error: { field: 'unitAmount', message: f.unitAmount.trim() === '' ? `${why} Use 0 for free.` : why } }
  }
  return { shape: { unit_amount_cents: cents } }
}
