import { createContext, useContext } from 'react'
import { useQueryClient, type QueryClient } from '@tanstack/react-query'

// The caches of test and live mode, from ModeAwareQueryProvider. The one that
// is not in use is kept for the next switch.
export const ModeQueryClientsContext = createContext<readonly QueryClient[] | null>(null)

// useBothModeQueryClients returns both caches. Write data that both modes
// share, such as the settings, to both, or the other mode would show the old
// values. Outside the provider it returns the one cache in use.
export function useBothModeQueryClients(): readonly QueryClient[] {
  const active = useQueryClient()
  return useContext(ModeQueryClientsContext) ?? [active]
}
