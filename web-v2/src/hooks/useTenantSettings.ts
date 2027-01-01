import { useQuery, type QueryClient } from '@tanstack/react-query'
import { getGetTenantSettingsQueryOptions } from '@/lib/gen/queries.gen'
import type { TenantSettings } from '@/lib/gen/schemas/tenantSettings'
import { invalidateDefaultCurrencyFigures } from '@/lib/invalidateMoney'

// tenantSettingsQuery reads the account settings (GET /v1/settings), such as
// the default currency and the time zone. Saving them writes the answer into
// it, so every page has the new values without another request.
export const tenantSettingsQuery = getGetTenantSettingsQueryOptions()

// useTenantSettings reads the account settings. Before a write that depends on
// one, such as the currency of a new plan, wait until they have loaded.
export function useTenantSettings() {
  return useQuery(tenantSettingsQuery)
}

// writeSavedSettings puts saved settings into the cache of both modes
// (useBothModeQueryClients), which share them. It also marks as old what the
// server works out from them: the totals after a new default currency, and the
// low balances after a new threshold.
export function writeSavedSettings(clients: readonly QueryClient[], saved: TenantSettings) {
  for (const client of clients) {
    const before = client.getQueryData(tenantSettingsQuery.queryKey)
    client.setQueryData(tenantSettingsQuery.queryKey, saved)
    if (before?.default_currency !== saved.default_currency) invalidateDefaultCurrencyFigures(client)
    if (before?.credit_balance_low_threshold_cents !== saved.credit_balance_low_threshold_cents) {
      client.invalidateQueries({ queryKey: ['home-attention', 'lowOnCredit'] })
      client.invalidateQueries({ queryKey: ['credits', 'balances', 'low'] })
    }
  }
}
