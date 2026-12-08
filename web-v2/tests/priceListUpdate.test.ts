// Words of the plan page's Update prices dialog.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  LEFT_ALONE_REASONS, followsListSentence, madeFromSentence, recordSentence,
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

test('an update that writes no line says what the plan will follow', () => {
  const p = {
    from: { key: 'ai_models', version: '1.0.0' }, to: { key: 'ai_models', version: '1.1.0' },
    markup_percent_from: '30', markup_percent: '30', providers_from: ['anthropic', 'openai'], providers: ['anthropic', 'openai'], up_to_date: false,
    prices: { changes: [], left_alone: [], follows_list: [] }, costs: { changes: [], left_alone: [], follows_list: [] },
  } as unknown as UpdatePricesPreview
  assert.equal(recordSentence(p), 'No price or cost changes. The plan will then follow version 1.1.0 of the list, at a 30% markup, for Anthropic and OpenAI.')
  assert.equal(recordSentence({ ...p, to: p.from }), '')
})

test('a plan made from a replaced list names that list, then the one that replaced it', () => {
  const recipe = { key: 'ai_models', name: 'AI models token pricing', replaces: ['anthropic_style'] } as Parameters<typeof madeFromSentence>[1]
  const list = { key: 'anthropic_style', version: '14.1.0', markup_percent: '30', providers: ['anthropic'] }
  assert.equal(madeFromSentence(list, recipe), 'Made from the price list “anthropic_style”, version 14.1.0, at a 30% markup, for Anthropic. “AI models token pricing” replaced that list.')
  assert.equal(madeFromSentence({ ...list, key: 'ai_models', version: '1.0.0' }, recipe), 'Made from the price list “AI models token pricing”, version 1.0.0, at a 30% markup, for Anthropic.')
})
