// Words of the plan page's Update prices dialog.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  LEFT_ALONE_REASONS, followsListSentence, listName, recordOnlySentence,
} from '../src/lib/priceListUpdate.ts'
import { UpdatePricesPriceLineKind } from '../src/lib/gen/schemas/updatePricesPriceLineKind.ts'
import { UpdatePricesCostLineKind } from '../src/lib/gen/schemas/updatePricesCostLineKind.ts'
import type { UpdatePricesPreview } from '../src/lib/gen/schemas/updatePricesPreview.ts'

test('every kind the update leaves alone has plain words, no wire name', () => {
  const written = new Set(['add', 'rate', 'follows_list'])
  const kinds = [...Object.values(UpdatePricesPriceLineKind), ...Object.values(UpdatePricesCostLineKind)].filter(k => !written.has(k))
  for (const k of kinds) {
    assert.ok(LEFT_ALONE_REASONS[k], `no words for ${k}`)
    assert.doesNotMatch(LEFT_ALONE_REASONS[k], /_/)
  }
})

test('lines already at the list are one sentence with the counts', () => {
  assert.equal(followsListSentence(3, 2), '3 prices and 2 costs already match the list and will follow it again.')
  assert.equal(followsListSentence(1, 0), '1 price already matches the list and will follow it again.')
  assert.equal(followsListSentence(0, 0), '')
})

test('an update that changes no line says what it records', () => {
  const p = {
    to: { key: 'ai_models', version: '1.1.0' }, markup_percent: '30', providers: ['anthropic', 'openai'], up_to_date: false,
    prices: { changes: [], left_alone: [], follows_list: [] }, costs: { changes: [], left_alone: [], follows_list: [] },
  } as unknown as UpdatePricesPreview
  assert.equal(recordOnlySentence(p), 'No price or cost changes. The plan will record version 1.1.0 of the list, at a 30% markup, for Anthropic and OpenAI.')
  assert.equal(recordOnlySentence({ ...p, up_to_date: true }), '')
})

test('a list is named by its key or by a key it replaced', () => {
  const recipes = [{ key: 'ai_models', name: 'AI models token pricing', replaces: ['anthropic_style'] }] as Parameters<typeof listName>[1]
  assert.equal(listName('anthropic_style', recipes), 'AI models token pricing')
  assert.equal(listName('gone_list', recipes), 'gone_list')
})
