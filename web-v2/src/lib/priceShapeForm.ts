import type { PriceShape } from './api'
import { shiftDecimal, unitScale } from './priceDisplay'
import { amountInputError, dollarsToRateCents } from './priceInput'

// The price as it is typed: in units of the currency, for 1M tokens or for one
// of any other unit (unitScale). The server gets it as cents for one unit,
// worked out on the text, so that no digit is lost.
export interface PriceShapeInput {
  unitAmount: string
}

// The box to which an error belongs.
export type ShapeField = 'unitAmount'
export interface ShapeError { field: ShapeField; message: string }

// The server keeps at most 12 decimals of a cent.
const MAX_CENT_DECIMALS = 12

// rateInBox is a saved price as the box shows it. buildPriceShape turns it back
// into the same cents.
export function rateInBox(cents: string, unit: string): string {
  return shiftDecimal(cents, unitScale(unit).scale - 2)
}

// rateExample is a right price for the box, as an example.
export function rateExample(unit: string): string {
  return unitScale(unit).scale ? '3.00' : '0.01'
}

// buildPriceShape turns what was typed into the request, or returns the error
// for the box. unit is the meter's. It never rounds. It refuses an empty box,
// because the server would take it for a free price. It also refuses a negative
// price and one with too many decimals, and names the unit in which it was
// typed.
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
