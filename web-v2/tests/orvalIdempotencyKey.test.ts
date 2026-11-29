// A generated call sends the Idempotency-Key it is given, so a money dialog
// built on the generated client keeps its key on a retry.
import { afterEach, test, vi } from 'vitest'
import assert from 'node:assert/strict'
import { recordInvoiceDisputeLoss } from '../src/lib/gen/queries.gen.ts'

afterEach(() => {
  vi.unstubAllGlobals()
})

test('a generated call sends the Idempotency-Key from its headers', async () => {
  const sent: (string | null)[] = []
  vi.stubGlobal('fetch', async (_url: RequestInfo | URL, init?: RequestInit) => {
    sent.push(new Headers(init?.headers).get('Idempotency-Key'))
    return new Response(JSON.stringify({ id: 'hc_dsp_test' }), { status: 200, headers: { 'Content-Type': 'application/json' } })
  })

  const key = '0b9c8d7e-6f5a-4b3c-8d2e-1f0a9b8c7d6e'
  await recordInvoiceDisputeLoss('hc_inv_test', 'hc_dsp_test', { headers: { 'Idempotency-Key': key } })

  assert.deepEqual(sent, [key])
})
