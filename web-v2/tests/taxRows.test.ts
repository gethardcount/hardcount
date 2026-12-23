import { test } from 'vitest'
import assert from 'node:assert/strict'
import { taxRowsByPlaceAndRate } from '../src/lib/taxRows.ts'

test('tax rows are one per place and rate, as on the PDF', () => {
  assert.deepEqual(taxRowsByPlaceAndRate([
    { tax_jurisdiction: 'DE', tax_rate: 19, tax_amount_cents: 1900 },
    { tax_jurisdiction: 'DE', tax_rate: 7, tax_amount_cents: 700 },
    { tax_jurisdiction: 'DE', tax_rate: 19, tax_amount_cents: -100 },
    { tax_jurisdiction: 'FR', tax_rate: 20, tax_amount_cents: 0 },
  ]), [{ label: 'DE (19%)', amount: 1800 }, { label: 'DE (7%)', amount: 700 }])
})
