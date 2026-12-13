import { useState } from 'react'
import { getCurrencySymbol, type PriceShape } from '@/lib/api'
import { unitScale } from '@/lib/priceDisplay'
import { rateExample, rateInBox, type PriceShapeInput, type ShapeError } from '@/lib/priceShapeForm'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'

// The rate box of a plan's prices. A rate is typed in currency units, per the
// unit the rate card shows for the meter: per 1M tokens on a tokens meter,
// per unit on any other. It is sent as decimal cents per unit
// (lib/priceShapeForm), so sub-cent rates stay exact.
// It is a text box, not a number box: a number box hands the page "" for
// "9,50", so the form could not say what was wrong.

export interface PriceShapeState extends PriceShapeInput {
  setUnitAmount: (v: string) => void
  // The refusal buildPriceShape gave on the last save, shown under the box
  // until the form changes.
  error: ShapeError | null
  setError: (e: ShapeError | null) => void
}

// usePriceShape holds the form's state, seeded from an existing price when
// one is given: its rate per the meter's `unit`, as the rate card shows it.
// A new price starts blank: an example in a box is saved as a price if
// nobody changes it, so examples go in placeholders only.
export function usePriceShape(prefill?: PriceShape, unit = ''): PriceShapeState {
  const seed = () => (prefill?.unit_amount_cents ? rateInBox(prefill.unit_amount_cents, unit) : '')
  const [unitAmount, setUnitAmountRaw] = useState(seed)
  const [error, setError] = useState<ShapeError | null>(null)
  // When the unit changes scale (another meter is picked, or the meters
  // load after the dialog opened), the box is seeded again: a number typed
  // per unit must not be saved as a rate per 1M tokens, or the other way.
  const scale = unitScale(unit).scale
  const [seededScale, setSeededScale] = useState(scale)
  if (scale !== seededScale) {
    setSeededScale(scale)
    setUnitAmountRaw(seed())
    setError(null)
  }
  return {
    unitAmount,
    // Any edit clears the last refusal.
    setUnitAmount: (v: string) => { setError(null); setUnitAmountRaw(v) },
    error, setError,
  }
}

// PriceShapeFields renders the rate box. `currency` names the symbol the
// rate is typed in, and `unit` the meter's unit ('' before a meter is
// chosen).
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
