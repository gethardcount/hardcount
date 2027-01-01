// The steps to set up an account, in order, from connecting Stripe to customers
// using up their credit. useOnboardingSteps reads what has been done.
import type { StripeKeyState } from '@/lib/stripeVerify'
import { isAllEvents } from '@/lib/webhookNotices'

export type SetupStepKey = 'stripe' | 'key' | 'prices' | 'costs' | 'subscription' | 'usage' | 'credit'

export interface SetupStepAction {
  label: string
  to: string
}

export interface SetupStep {
  key: SetupStepKey
  label: string
  desc: string
  // Shown but not counted.
  optional: boolean
  // With one action the whole row is a link. Two are side by side.
  actions: SetupStepAction[]
  done: boolean
}

// What the account has in this mode.
export interface SetupFacts {
  stripe: StripeKeyState | undefined
  gatewayKey: boolean
  pricedPlan: boolean
  providerCost: boolean
  subscription: boolean
  usage: boolean
  credit: boolean
}

export function setupSteps(f: SetupFacts): SetupStep[] {
  const refused = f.stripe === 'refused'
  return [
    {
      key: 'stripe',
      label: 'Connect Stripe',
      desc: refused
        ? 'Stripe refused the saved key. Paste the current one from your Stripe dashboard.'
        : "Needed to charge your customers' cards",
      optional: false,
      actions: [{ label: refused ? 'Replace key' : 'Connect Stripe', to: '/settings?tab=payments' }],
      done: f.stripe === 'connected',
    },
    {
      key: 'key',
      label: 'Make a key for your gateway',
      desc: 'A usage-only key can only send usage, read live credit balances and ask whether to serve a customer. Put it in LiteLLM or your own gateway.',
      optional: false,
      actions: [{ label: 'Make a key', to: GATEWAY_KEY_LINK }],
      done: f.gatewayKey,
    },
    {
      key: 'prices',
      label: 'Set your prices',
      desc: 'What you charge for each model and token type, on a plan',
      optional: false,
      actions: [
        { label: 'Start from a price list', to: '/pricing?tab=price-lists' },
        { label: 'Set them yourself', to: '/pricing' },
      ],
      done: f.pricedPlan,
    },
    {
      key: 'costs',
      label: 'Record what providers charge you',
      desc: "For your margin. Record them before usage arrives: Hardcount sets each event's cost when it arrives.",
      optional: true,
      actions: [{ label: 'Add provider costs', to: '/pricing?tab=provider-costs' }],
      done: f.providerCost,
    },
    {
      key: 'subscription',
      label: 'Add a customer and put them on a plan',
      desc: 'Add who you bill, then put them on a plan from their page',
      optional: false,
      actions: [{ label: 'Add a customer', to: '/customers' }],
      done: f.subscription,
    },
    {
      key: 'credit',
      label: 'Sell a customer credit',
      desc: 'Prepaid credit pays their usage invoices',
      optional: false,
      actions: [{ label: 'Sell credit', to: '/credits' }],
      done: f.credit,
    },
    {
      key: 'usage',
      label: 'Send usage from your gateway',
      desc: 'Your gateway reports what each customer used, and Hardcount prices it',
      optional: false,
      actions: [{ label: 'Go to Usage', to: '/usage' }],
      done: f.usage,
    },
  ]
}

// setupProgress counts the steps that are done. Optional ones do not count, so
// the list can be finished without them.
export function setupProgress(steps: readonly SetupStep[]): { complete: number; total: number } {
  const required = steps.filter(s => !s.optional)
  return { complete: required.filter(s => s.done).length, total: required.length }
}

// isGatewayKey says whether a key is an active one of the type Usage only.
// Every account starts with secret keys, so only such a key shows that the
// operator has made one.
export function isGatewayKey(key: { key_type: string; status: string }): boolean {
  return key.key_type === 'ingest' && key.status === 'active'
}

// hasPricedPlan says whether any plan has a price.
export function hasPricedPlan(plans: readonly { prices?: readonly unknown[] | null }[]): boolean {
  return plans.some(p => (p.prices?.length ?? 0) > 0)
}

// Opens Create API key with the type Usage only, from the setup list and from
// the Stripe settings. createKeyFromLink reads it on the API keys page.
export const GATEWAY_KEY_LINK = '/api-keys?create=ingest'

export function createKeyFromLink(params: URLSearchParams): 'ingest' | null {
  return params.get('create') === 'ingest' ? 'ingest' : null
}

// What is missing before Hardcount can tell the operator's app that credit runs
// low: an endpoint for credit.balance_low, and then the limit.
export type LowCreditHint = 'add-endpoint' | 'set-level'

// lowCreditHint returns null if nothing is missing, and while it loads.
export function lowCreditHint(
  endpoints: readonly { active: boolean; events: readonly string[] | null }[] | undefined,
  thresholdCents: number | null | undefined,
): LowCreditHint | null {
  if (endpoints === undefined || thresholdCents === undefined) return null
  // An endpoint can ask for every event, for a group, or for this one.
  const listens = endpoints.some(e =>
    e.active && (isAllEvents(e.events) || e.events?.some(ev => ev === 'credit.*' || ev === 'credit.balance_low')))
  if (!listens) return 'add-endpoint'
  return thresholdCents === null ? 'set-level' : null
}
