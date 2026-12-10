// Home's list of usage no price bills opens the plan's Add price dialog
// filled in with the line's meter and labels.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { addPriceLink, costText, readAddPrice, withoutAddPrice } from '../src/lib/unpricedList.ts'

test('the Add price link carries the meter and labels, and reads back as label rows', () => {
  const link = addPriceLink({ plan_id: 'hc_pln_1', meter_id: 'hc_mtr_1', labels: { model: 'gpt-5', tier: 2 } })
  const q = new URL(link, 'http://x').searchParams
  assert.ok(link.startsWith('/plans/hc_pln_1?'))
  assert.deepEqual(readAddPrice(q), {
    meterId: 'hc_mtr_1',
    labels: [{ key: 'model', value: 'gpt-5' }, { key: 'tier', value: '2' }],
  })
  assert.equal(withoutAddPrice(q).toString(), '')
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
