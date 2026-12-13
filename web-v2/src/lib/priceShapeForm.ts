import type { PriceShape } from './api'
import { shiftDecimal, unitScale } from './priceDisplay'
import { amountInputError, dollarsToRateCents } from './priceInput'

// The price form's value, as typed: the rate in currency units, per the unit
// the rate card shows for the meter (unitScale): per 1M tokens on a tokens
// meter, per unit on any other. It goes out as decimal cents per unit, by
// string math, so sub-cent rates stay exact.
export interface PriceShapeInput {
  unitAmount: string
}

// The box an error belongs under.
export type ShapeField = 'unitAmount'
export interface ShapeError { field: ShapeField; message: string }

// The server keeps at most 12 decimal places of cents per unit.
const MAX_CENT_DECIMALS = 12

// rateInBox is a price's rate as the box shows it: currency units per the
// meter's unit, exactly, as the rate card shows it. buildPriceShape reads it
// back to the same cents.
export function rateInBox(cents: string, unit: string): string {
  return shiftDecimal(cents, unitScale(unit).scale - 2)
}

// rateExample is a valid rate for the box: the placeholder and the example
// in its refusals.
export function rateExample(unit: string): string {
  return unitScale(unit).scale ? '3.00' : '0.01'
}

// buildPriceShape turns the form into the request's shape, or the error to
// show under the box. `unit` is the meter's unit. Nothing is rounded or
// filled in. The server accepts 0 as a deliberate free rate, so a blank box
// is refused here: the server cannot tell it from a typed 0. A negative, and
// a rate finer than the server keeps, are refused here too, in the unit
// the rate was typed in.
export function buildPriceShape(f: PriceShapeInput, unit: string): { shape: PriceShape } | { error: ShapeError } {
  const { scale, per } = unitScale(unit)
  const typed = dollarsToRateCents(f.unitAmount)
  if (typed === null || typed.startsWith('-')) {
    const why = amountInputError(f.unitAmount, rateExample(unit), false)
    return { error: { field: 'unitAmount', message: f.unitAmount.trim() === '' ? `${why} Use 0 for free.` : why } }
  }
  const cents = shiftDecimal(typed, -scale)
  if ((cents.split('.')[1] ?? '').length > MAX_CENT_DECIMALS) {
    return { error: { field: 'unitAmount', message: `A price per ${per} takes at most ${MAX_CENT_DECIMALS + 2 - scale} decimals.` } }
  }
  return { shape: { unit_amount_cents: cents } }
}
