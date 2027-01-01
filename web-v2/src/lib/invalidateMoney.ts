import type { QueryClient } from '@tanstack/react-query'

// invalidateMoneySurfaces loads again everything that shows a balance or what
// is owed. Call it after every action that moves money, such as granting credit
// or recording a payment. Each page has its own query keys and does not load by
// itself, so a page that is forgotten shows the old balance. An operator could
// then think that the credit is missing and grant it again.
//
// Without IDs it does so for all customers and invoices. Only what is on the
// screen is loaded at once.
export function invalidateMoneySurfaces(
  qc: QueryClient,
  opts: { customerId?: string; invoiceId?: string } = {},
) {
  const { customerId, invoiceId } = opts
  qc.invalidateQueries({ queryKey: customerId ? ['customer-balance', customerId] : ['customer-balance'] })
  // What is left of the credit now. The generated client has its own key for
  // that.
  qc.invalidateQueries({ predicate: q => isLiveCreditKey(q.queryKey, customerId) })
  qc.invalidateQueries({ queryKey: customerId ? ['credit-grants', customerId] : ['credit-grants'] })
  qc.invalidateQueries({ queryKey: customerId ? ['customer-overview', customerId] : ['customer-overview'] })
  qc.invalidateQueries({ queryKey: ['credits'] })
  qc.invalidateQueries({ queryKey: ['credit-notes'] })
  qc.invalidateQueries({ queryKey: invoiceId ? ['invoice', invoiceId] : ['invoice'] })
  qc.invalidateQueries({ queryKey: invoiceId ? ['invoice-credit-notes', invoiceId] : ['invoice-credit-notes'] })
  qc.invalidateQueries({ queryKey: ['invoices'] })
  qc.invalidateQueries({ queryKey: ['dashboard-recent-invoices'] })
  qc.invalidateQueries({ queryKey: ['dashboard-overview'] })
  // The sidebar, the customer's "Last invoice" and the search show whether an
  // invoice is paid.
  qc.invalidateQueries({ queryKey: ['layout', 'analytics-overview'] })
  qc.invalidateQueries({ queryKey: customerId ? ['last-invoice', customerId] : ['last-invoice'] })
  qc.invalidateQueries({ queryKey: ['command-palette', 'invoices'] })
  // The upcoming invoice on the customer's page.
  qc.invalidateQueries({ queryKey: customerId ? ['upcoming-preview', customerId] : ['upcoming-preview'] })
}

// invalidateDefaultCurrencyFigures loads again what depends on the account's
// default currency: the figures on Home and the totals of credit notes. Call it
// after that currency has changed.
export function invalidateDefaultCurrencyFigures(qc: QueryClient) {
  qc.invalidateQueries({ queryKey: ['dashboard-overview'] })
  qc.invalidateQueries({ queryKey: ['credit-notes', 'stats'] })
}

function isLiveCreditKey(key: readonly unknown[], customerId: string | undefined): boolean {
  const k = key[0]
  return typeof k === 'string' && (customerId ? k === `/v1/credits/balance/${customerId}/live` : /^\/v1\/credits\/balance\/[^/]+\/live$/.test(k))
}
