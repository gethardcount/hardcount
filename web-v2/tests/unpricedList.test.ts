// Home's list of usage no price bills opens the plan's Add price dialog
// filled in with the line's meter and labels.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { addPriceLink, costText, notTextNote, readAddPrice, withoutAddPrice } from '../src/lib/unpricedList.ts'

test('the Add price link carries the meter and labels, and reads back as label rows', () => {
  const link = addPriceLink({ plan_id: 'hc_pln_1', meter_id: 'hc_mtr_1', labels: { model: 'gpt-5', token_type: 'input' } })
  const q = new URL(link, 'http://x').searchParams
  assert.ok(link.startsWith('/plans/hc_pln_1?'))
  assert.deepEqual(readAddPrice(q), {
    meterId: 'hc_mtr_1',
    labels: [{ key: 'model', value: 'gpt-5' }, { key: 'token_type', value: 'input' }],
  })
  assert.equal(withoutAddPrice(q).toString(), '')
})

// A price's labels are text: "7" would never take events that sent the
// number 7, so the dialog leaves such a label out and the line says why.
test('a label not sent as text is left out of Add price and named on the line', () => {
  const labels = { model: 7, tier: null, token_type: 'input' }
  const q = new URL(addPriceLink({ plan_id: 'p', meter_id: 'm', labels }), 'http://x').searchParams
  assert.deepEqual(readAddPrice(q)?.labels, [{ key: 'token_type', value: 'input' }])
  assert.equal(notTextNote(labels), "Not sent as text: model (a number), tier (null). A price's labels are text, so no price naming them takes these events. Send them as text; Add price leaves them out.")
  assert.equal(notTextNote({ model: 'a' }), null)
})

test('no link, no dialog; labels edited by hand open it with the meter only', () => {
  assert.equal(readAddPrice(new URLSearchParams('tab=x')), null)
  assert.deepEqual(readAddPrice(new URLSearchParams('add_price=m&labels=%7Bnot')), { meterId: 'm', labels: [] })
})

test('the cost says how many events carried none', () => {
  const usd = (c: string) => `${c} US cents`
  assert.equal(costText({ provider_cost_cents: '46', events: 4, events_without_cost: 0 }, usd), '46 US cents at your providers')
  assert.equal(costText({ provider_cost_cents: '46', events: 4, events_without_cost: 1 }, usd), '46 US cents at your providers; 1 of 4 events carried no cost')
  assert.equal(costText({ provider_cost_cents: '0', events: 4, events_without_cost: 4 }, usd), 'No provider cost recorded')
})
