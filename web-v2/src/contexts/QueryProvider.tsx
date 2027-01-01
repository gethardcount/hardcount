import { useMemo, type ReactNode } from 'react'
import { QueryCache, QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { useAuth } from '@/contexts/AuthContext'
import { retryQuery, scheduleRateLimitRefetch } from '@/lib/rateLimitRetry'
import { ModeQueryClientsContext } from '@/contexts/modeQueryClients'

// The defaults of every query. Billing data changes within minutes, and a
// change made here refreshes it at once (invalidateQueries). So it counts as
// fresh for 30 seconds and is not loaded again when the window gets the focus.
// What must be newer, such as a payment's status, sets its own refetchInterval.
//
// A failed load is tried once more, except after a 429. That shows its error at
// once and loads again after the time in Retry-After (lib/rateLimitRetry),
// because the page would otherwise stay on its skeleton for that long.
const queryDefaults = {
  queries: {
    staleTime: 30_000,
    retry: retryQuery,
    refetchOnWindowFocus: false,
    refetchOnMount: true,
  },
} as const

function newQueryClient(): QueryClient {
  const client: QueryClient = new QueryClient({
    queryCache: new QueryCache({
      onError: (err, query) => {
        scheduleRateLimitRefetch(err, query, () => {
          void client.refetchQueries({ queryKey: query.queryKey, exact: true, type: 'active' })
        })
      },
    }),
    defaultOptions: queryDefaults,
  })
  return client
}

// Test and live mode have a cache each, so their data never mixes. Both are
// kept, so switching back shows the page at once.
//
// The page must be built anew when the mode changes. A useQuery stays with the
// cache that it started with, also when the provider gets another one.
//
// Another user gets new caches. Without a user there is one too, for the pages
// that need no sign-in.
export function ModeAwareQueryProvider({ children }: { children: ReactNode }) {
  const { user } = useAuth()
  const userKey = user ? `${user.tenant_id}:${user.user_id}` : 'anon'

  const { testClient, liveClient, both } = useMemo(() => {
    const testClient = newQueryClient()
    const liveClient = newQueryClient()
    return { testClient, liveClient, both: [testClient, liveClient] as const }
  }, [userKey])

  const livemode = user?.livemode ?? false
  const active = livemode ? liveClient : testClient
  // key={mode} builds the page anew when the mode changes. Filters and open
  // dialogs are lost, which is right, because they belong to one mode. The
  // caches are kept above.
  //
  // Both caches are also given to useBothModeQueryClients, for data that both
  // modes share. Saved settings are written to both.
  return (
    <ModeQueryClientsContext.Provider value={both}>
      <QueryClientProvider client={active} key={livemode ? 'live' : 'test'}>
        {children}
      </QueryClientProvider>
    </ModeQueryClientsContext.Provider>
  )
}
