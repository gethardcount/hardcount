import { useState } from 'react'
import { getCurrencySymbol, type PriceShape } from '@/lib/api'
import { shiftDecimal } from '@/lib/priceDisplay'
import type { PriceShapeInput, ShapeError } from '@/lib/priceShapeForm'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'

// The rate box of a plan's prices. A rate is typed in currency units and
// sent as decimal cents (lib/priceShapeForm), so sub-cent rates stay exact.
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
// one is given (its rate shown in currency units, exactly). A new price
// starts blank: an example in a box is saved as a price if nobody changes
// it, so examples go in placeholders only.
export function usePriceShape(prefill?: PriceShape): PriceShapeState {
  const [unitAmount, setUnitAmountRaw] = useState(prefill?.unit_amount_cents ? shiftDecimal(prefill.unit_amount_cents, -2) : '')
  const [error, setError] = useState<ShapeError | null>(null)
  return {
    unitAmount,
    // Any edit clears the last refusal.
    setUnitAmount: (v: string) => { setError(null); setUnitAmountRaw(v) },
    error, setError,
  }
}

// PriceShapeFields renders the rate box. `currency` names the symbol the
// rate is typed in.
export function PriceShapeFields({ f, currency, idPrefix = 'price' }: { f: PriceShapeState; currency: string; idPrefix?: string }) {
  const sym = getCurrencySymbol(currency)
  return (
    <div>
      <Label htmlFor={`${idPrefix}-unit-price`}>Price per unit ({sym})</Label>
      <Input id={`${idPrefix}-unit-price`} type="text" inputMode="decimal" value={f.unitAmount}
        aria-invalid={f.error ? true : undefined}
        onChange={e => f.setUnitAmount(e.target.value)} placeholder="0.01" className="mt-1" />
      {f.error && <p className="text-xs text-destructive mt-1">{f.error.message}</p>}
      <p className="text-xs text-muted-foreground mt-1">e.g. {sym}0.01 per API call. Sub-cent rates allowed.</p>
    </div>
  )
}
