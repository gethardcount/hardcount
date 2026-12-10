// The line under a credit note on the invoice page: its tax, and how it
// reaches Stripe Tax (ADR-143).
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { taxReversalText, type TaxNote } from '../src/lib/creditNoteTax.ts'

const note = (over: Partial<TaxNote> = {}): TaxNote => ({
  tax_amount_cents: 407, tax_reversal_mode: 'none', ...over,
})

test('a note reversed line by line says whether Stripe Tax has recorded it', () => {
  assert.equal(taxReversalText(note({ tax_reversal_mode: 'lines', tax_transaction_id: 'tx_rev' }), 'USD', true),
    '↳ Tax $4.07, recorded in Stripe Tax.')
  assert.equal(taxReversalText(note({ tax_reversal_mode: 'lines' }), 'USD', true),
    '↳ Tax $4.07, not yet recorded in Stripe Tax.')
})

// Said once per line, and only where Stripe's split can differ: on an
// invoice that carries tax.
test('a flat refund says once that Stripe works out its own split', () => {
  assert.equal(taxReversalText(note({ tax_reversal_mode: 'flat', tax_transaction_id: 'tx_rev' }), 'USD', true),
    '↳ Tax $4.07, recorded in Stripe Tax as a flat refund. Stripe worked out its own split, so its figure can differ by a few cents.')
  assert.equal(taxReversalText(note({ tax_reversal_mode: 'flat' }), 'USD', true),
    "↳ Tax $4.07, not yet recorded in Stripe Tax. It goes as a flat refund, and Stripe's own split can differ by a few cents.")
  assert.equal(taxReversalText(note({ tax_amount_cents: 0, tax_reversal_mode: 'flat' }), 'USD', false),
    '↳ No tax on this note, not yet recorded in Stripe Tax. It goes as a flat refund.')
  assert.equal(taxReversalText(note({ tax_amount_cents: 0, tax_reversal_mode: 'flat', tax_transaction_id: 'tx_rev' }), 'USD', false),
    '↳ No tax on this note, recorded in Stripe Tax as a flat refund.')
})

test('a note with no reversal owed shows its tax, or nothing without tax', () => {
  assert.equal(taxReversalText(note(), 'USD', true), '↳ Tax $4.07')
  assert.equal(taxReversalText(note({ tax_amount_cents: 0 }), 'USD', false), null)
})

test('a note with no tax on a Stripe Tax invoice still says where its reversal stands', () => {
  assert.equal(taxReversalText(note({ tax_amount_cents: 0, tax_reversal_mode: 'lines' }), 'USD', true),
    '↳ No tax on this note, not yet recorded in Stripe Tax.')
})

// Only while the reversal is still owed: the write that records it clears
// the message, and a recorded note never shows an old one.
test('a note still waiting after a failed try says why the last try failed', () => {
  const failed = 'You have already created 30 partial reversals of transaction tax_1.'
  assert.equal(taxReversalText(note({ tax_reversal_mode: 'lines', tax_reversal_error: failed }), 'USD', true),
    `↳ Tax $4.07, not yet recorded in Stripe Tax. The last try failed: ${failed}`)
  assert.equal(taxReversalText(note({ tax_reversal_mode: 'lines', tax_transaction_id: 'tx_rev', tax_reversal_error: failed }), 'USD', true),
    '↳ Tax $4.07, recorded in Stripe Tax.')
})
