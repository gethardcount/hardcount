import { useSyncExternalStore } from 'react'
import { useQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { listCreditBalances, listProviderCosts } from '@/lib/gen/queries.gen'
import { useAuth } from '@/contexts/AuthContext'
import { setupChecklistState } from '@/lib/homeNotices'
import { hasPricedPlan, isGatewayKey, setupProgress, setupSteps, type SetupStepKey } from '@/lib/setupSteps'
import { stripeKeyState, type StripeKeyState } from '@/lib/stripeVerify'

// One key for each tenant, so that hiding the checklist in one does not hide it
// in another. "Show setup checklist" in the account menu brings it back.
const dismissStorageKey = (tenantID: string) => `hardcount:getstarted-dismissed:${tenantID}`

function readDismissed(tenantID: string): boolean {
  try {
    return localStorage.getItem(dismissStorageKey(tenantID)) === '1'
  } catch {
    // Some private windows refuse access to localStorage. Then show it.
    return false
  }
}

// One component hides the checklist and another shows it, each with its own
// copy of this hook. This event tells them all to read the setting again.
const DISMISS_EVENT = 'hardcount:getstarted-dismissed'

function subscribeDismissed(onChange: () => void): () => void {
  window.addEventListener(DISMISS_EVENT, onChange)
  window.addEventListener('storage', onChange)
  return () => {
    window.removeEventListener(DISMISS_EVENT, onChange)
    window.removeEventListener('storage', onChange)
  }
}

// The sidebar row sends this event to open the panel, which Layout draws. Home
// shows the list on the page (SetupChecklistCard).
const OPEN_EVENT = 'hardcount:open-setup-checklist'

export function openSetupChecklist() {
  window.dispatchEvent(new Event(OPEN_EVENT))
}

export function onOpenSetupChecklist(handler: () => void): () => void {
  window.addEventListener(OPEN_EVENT, handler)
  return () => window.removeEventListener(OPEN_EVENT, handler)
}

export function useOnboardingSteps() {
  const { user } = useAuth()
  const dismissed = useSyncExternalStore(
    subscribeDismissed,
    () => (user ? readDismissed(user.tenant_id) : false),
  )

  // setDismissed(true) hides the checklist, and setDismissed(false) shows it.
  const setDismissed = (hidden = true) => {
    if (!user) return
    try {
      if (hidden) localStorage.setItem(dismissStorageKey(user.tenant_id), '1')
      else localStorage.removeItem(dismissStorageKey(user.tenant_id))
    } catch {
      // Some private windows refuse access to localStorage.
    }
    window.dispatchEvent(new Event(DISMISS_EVENT))
  }

  // Read the Stripe keys also when the checklist is hidden, because the warning
  // in live mode needs them (Layout). Settings uses the same query key, so a
  // new key there updates both at once.
  const { data: stripeCreds } = useQuery({
    queryKey: ['stripe-credentials'],
    queryFn: () => api.listStripeCredentials(),
    enabled: !!user,
  })

  // Read the steps also when the checklist is hidden. The account menu offers
  // to show it only while a step is left (setupChecklistState).
  const enabled = !!user
  const { data: overview } = useQuery({
    queryKey: ['onboarding-overview'],
    queryFn: () => api.getAnalyticsOverview(),
    enabled,
  })
  const { data: plansList } = useQuery({
    queryKey: ['onboarding-plans'],
    queryFn: () => api.listPlans(),
    enabled,
  })
  // For the gateway key step (isGatewayKey). There are few keys, so read them
  // all.
  const { data: apiKeys } = useQuery({
    queryKey: ['onboarding-api-keys'],
    queryFn: () => api.listApiKeys(),
    enabled,
  })
  // One provider cost is enough for its step.
  const { data: providerCosts } = useQuery({
    queryKey: ['onboarding-provider-costs'],
    queryFn: () => listProviderCosts({ limit: 1 }),
    enabled,
  })
  // Whether any customer ever got or bought credit. The list also has balances
  // that are used up, so the step stays done.
  const { data: creditBalances } = useQuery({
    queryKey: ['onboarding-any-credit'],
    queryFn: () => listCreditBalances({ limit: 1 }),
    enabled,
  })
  // Whether there ever was a subscription. A canceled one counts too. The
  // welcome on Home uses the same answer.
  const { data: anySubscription } = useQuery({
    queryKey: ['onboarding-any-subscription'],
    queryFn: () => api.listSubscriptions('limit=1'),
    enabled,
  })
  // Whether there ever was usage. The overview counts the last 30 days, so ask
  // only if that is 0. The Usage page asks the same with the same query key.
  const usageInWindow = overview?.usage_events ?? 0
  const { data: anyUsageEver, isError: anyUsageFailed } = useQuery({
    queryKey: ['usage-events-any-ever'],
    queryFn: async () => ((await api.listUsageEvents('limit=1')).data ?? []).length > 0,
    enabled: enabled && !!overview && usageInWindow === 0,
    retry: false,
  })

  // Whether Stripe works in the current mode. A test key does not count for
  // live mode, and a key that Stripe refused does not count at all.
  const stripeState: StripeKeyState | undefined = stripeCreds && user
    ? stripeKeyState(stripeCreds.data, user.livemode)
    : undefined
  // Undefined while it loads. The warning waits for the answer.
  const liveStripe: StripeKeyState | undefined = stripeCreds
    ? stripeKeyState(stripeCreds.data, true)
    : undefined
  const hasSubscription = (anySubscription?.data?.length ?? 0) > 0
  // Undefined while it loads, so that Home does not show the welcome to an
  // account that has subscriptions.
  const newAccount: boolean | undefined = anySubscription ? !hasSubscription : undefined

  const steps = setupSteps({
    stripe: stripeState,
    gatewayKey: (apiKeys?.data ?? []).some(isGatewayKey),
    pricedPlan: hasPricedPlan(plansList?.data ?? []),
    providerCost: (providerCosts?.data.length ?? 0) > 0,
    subscription: hasSubscription,
    usage: usageInWindow > 0 || anyUsageEver === true,
    credit: (creditBalances?.total ?? 0) > 0,
  })

  const { complete, total } = setupProgress(steps)
  // Wait until everything has loaded, so that nobody sees "0 of N" for a
  // moment. If the check for older usage fails, take the step as not done, and
  // do not hold the list back.
  const usageSettled = usageInWindow > 0 || anyUsageEver !== undefined || anyUsageFailed
  const loaded = !!overview && !!plansList && !!stripeCreds && !!apiKeys && !!providerCosts && !!anySubscription && !!creditBalances && usageSettled
  const { showPill: show, offerShowAgain } = setupChecklistState(dismissed, loaded, complete, total)

  // stepLeft is true only when the step is known to be still to do. So a page
  // does not show "Next: …" for a moment while the list loads.
  const stepLeft = (key: SetupStepKey): boolean =>
    loaded && steps.some(s => s.key === key && !s.done)

  return {
    steps,
    complete,
    total,
    loaded,
    dismissed,
    setDismissed,
    show,
    offerShowAgain,
    stepLeft,
    liveStripe,
    newAccount,
  }
}
