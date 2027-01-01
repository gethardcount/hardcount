import { useState } from 'react'
import { getCurrencySymbol, type PriceShape } from '@/lib/api'
import { unitScale } from '@/lib/priceDisplay'
import { rateExample, rateInBox, type PriceShapeInput, type ShapeError } from '@/lib/priceShapeForm'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'

// The box for a price's rate. It is typed in the currency, for the unit in
// which the meter is shown: 1M tokens, or one of anything else. It is sent as
// decimal cents for one unit, so that very small rates stay exact
// (lib/priceShapeForm).
//
// Use a text box. A number box gives "" for "9,50", and the form could not say
// what is wrong.

export interface PriceShapeState extends PriceShapeInput {
  setUnitAmount: (v: string) => void
  // The error of the last save (buildPriceShape), shown until the form changes.
  error: ShapeError | null
  setError: (e: ShapeError | null) => void
}

// usePriceShape holds the box's state. With an existing price it starts with
// that rate. For a new price it starts empty, because an example would be saved
// if nobody changed it. Examples go in the placeholder.
export function usePriceShape(prefill?: PriceShape, unit = ''): PriceShapeState {
  const seed = () => (prefill?.unit_amount_cents ? rateInBox(prefill.unit_amount_cents, unit) : '')
  const [unitAmount, setUnitAmountRaw] = useState(seed)
  const [error, setError] = useState<ShapeError | null>(null)
  // If the unit changes, for example because another meter is chosen, start
  // again. A number typed for one token must not be saved as the rate of 1M
  // tokens.
  const scale = unitScale(unit).scale
  const [seededScale, setSeededScale] = useState(scale)
  if (scale !== seededScale) {
    setSeededScale(scale)
    setUnitAmountRaw(seed())
    setError(null)
  }
  return {
    unitAmount,
    // Any edit clears the error.
    setUnitAmount: (v: string) => { setError(null); setUnitAmountRaw(v) },
    error, setError,
  }
}

// PriceShapeFields draws the box. currency gives its symbol, and unit is the
// meter's unit, or '' before a meter is chosen.
export function PriceShapeFields({ f, currency, unit, idPrefix = 'price' }: { f: PriceShapeState; currency: string; unit: string; idPrefix?: string }) {
  const sym = getCurrencySymbol(currency)
  const { scale, per } = unitScale(unit)
  return (
    <div>
      <Label htmlFor={`${idPrefix}-unit-price`}>Price per {per} ({sym})</Label>
      <Input id={`${idPrefix}-unit-price`} type="text" inputMode="decimal" value={f.unitAmount}
        aria-invalid={f.error ? true : undefined}
        onChange={e => f.setUnitAmount(e.target.value)} placeholder={rateExample(unit)} className="mt-1" />
      {f.error && <p className="text-xs text-destructive mt-1">{f.error.message}</p>}
      <p className="text-xs text-muted-foreground mt-1">
        {scale
          ? `As the rate card shows it: ${sym}3.00 per 1M tokens is ${sym}0.000003 a token.`
          : `e.g. ${sym}0.01 per ${per}. Sub-cent rates allowed.`}
      </p>
    </div>
  )
}
