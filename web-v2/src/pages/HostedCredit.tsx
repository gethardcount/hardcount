import { useEffect, useState, type FormEvent } from 'react'
import { useQuery } from '@tanstack/react-query'
import { useParams } from 'react-router-dom'
import { FileQuestion, Loader2 } from 'lucide-react'
import { usePageTitle } from '@/hooks/usePageTitle'
import { useCustomerSurface } from '@/hooks/useCustomerSurface'
import { formatCents } from '@/lib/api'
import {
  amountText, creditFigures, loadErrorCopy, purchaseAmount, purchaseRefusal, type CreditOffer,
} from '@/lib/hostedCredit'
import type { GetPublicCostDashboard200 } from '@/lib/gen/schemas/getPublicCostDashboard200'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'

const apiBase = import.meta.env.VITE_API_URL || ''

// LoadFailure has the status of a failed request, so that the page can choose
// its own words and not show the server's.
class LoadFailure extends Error {
  status: number
  constructor(status: number) {
    super(`credit load failed (${status})`)
    this.status = status
  }
}

// HostedCreditPage is the customer's credit page, which they open with their
// own link. It shows the credit left in each currency. If the seller allows it,
// the customer can also enter an amount and buy credit. That makes a top-up and
// opens its payment page.
export default function HostedCreditPage() {
  useCustomerSurface()
  usePageTitle('Your credit')
  const { token = '' } = useParams<{ token: string }>()
  const query = useQuery({
    queryKey: ['public-credit', token],
    queryFn: async (): Promise<GetPublicCostDashboard200> => {
      const res = await fetch(`${apiBase}/v1/public/cost-dashboard/${encodeURIComponent(token)}`)
      if (!res.ok) throw new LoadFailure(res.status)
      return (await res.json()) as GetPublicCostDashboard200
    },
    enabled: !!token,
    // Trying again does not help with a link that no longer works.
    retry: false,
  })

  if (token && query.isLoading) {
    return (
      <div className="min-h-screen bg-background flex items-center justify-center p-4">
        <div className="flex flex-col items-center gap-3 text-muted-foreground">
          <Loader2 className="h-6 w-6 animate-spin" aria-hidden="true" />
          <p className="text-sm">Loading your credit…</p>
        </div>
      </div>
    )
  }

  const data = query.data
  if (!data) {
    const copy = loadErrorCopy(!token ? 401 : query.error instanceof LoadFailure ? query.error.status : 0)
    return (
      <div className="min-h-screen bg-background flex items-center justify-center p-4">
        <Card className="w-full max-w-md">
          <CardContent className="p-8 text-center space-y-4">
            <div className="w-12 h-12 rounded-full bg-muted flex items-center justify-center mx-auto">
              <FileQuestion size={24} className="text-muted-foreground" aria-hidden="true" />
            </div>
            <h1 className="text-base font-semibold text-foreground">{copy.title}</h1>
            <p className="text-sm text-muted-foreground">{copy.body}</p>
          </CardContent>
        </Card>
      </div>
    )
  }

  const offer = data.purchase
  const figures = creditFigures(data.credits, offer)
  return (
    <div className="min-h-screen bg-muted/30">
      <div className="mx-auto w-full max-w-lg p-4 sm:p-6 lg:p-8 space-y-4">
        {!data.livemode && (
          <div role="status" className="rounded-lg bg-amber-50 dark:bg-amber-500/10 border border-amber-200 dark:border-amber-500/20 px-4 py-3">
            <p className="text-sm font-medium text-amber-800 dark:text-amber-300">
              Test mode — this page is a test, and no real payment will be collected.
            </p>
          </div>
        )}
        <Card>
          <CardContent className="p-6 sm:p-8 space-y-8">
            <section aria-labelledby="credit-left" className="space-y-3">
              <h1 id="credit-left" className="text-xl font-semibold text-foreground">Your credit</h1>
              {figures.length === 0 ? (
                <p className="text-sm text-muted-foreground">You have no credit.</p>
              ) : (
                <dl className="flex flex-wrap gap-x-10 gap-y-4">
                  {figures.map(f => (
                    <div key={f.currency}>
                      <dt className="text-xs text-muted-foreground">Credit left</dt>
                      <dd className="text-2xl font-semibold tabular-nums">{formatCents(f.cents, f.currency)}</dd>
                      {f.pastZero && <dd className="mt-0.5 text-xs text-warning-foreground tabular-nums">{f.pastZero}</dd>}
                    </div>
                  ))}
                </dl>
              )}
            </section>
            {offer && <BuyCredit token={token} offer={offer} />}
          </CardContent>
        </Card>
      </div>
    </div>
  )
}

// BuyCredit makes a top-up for the amount and opens its payment page. There the
// customer sees the total with tax before paying. If the server refuses, its
// own words are shown.
function BuyCredit({ token, offer }: { token: string; offer: CreditOffer }) {
  const [amount, setAmount] = useState(() => amountText(offer.min_amount_cents))
  const [error, setError] = useState<string | null>(null)
  const [state, setState] = useState<'idle' | 'starting' | 'leaving'>('idle')
  // When the customer comes back from the payment page, the browser may show
  // this page as it was, with the button still waiting. Make it usable again.
  useEffect(() => {
    const restored = (e: PageTransitionEvent) => { if (e.persisted) setState('idle') }
    window.addEventListener('pageshow', restored)
    return () => window.removeEventListener('pageshow', restored)
  }, [])

  const buy = async (e: FormEvent) => {
    e.preventDefault()
    const read = purchaseAmount(amount, offer)
    if (!read.ok) {
      setError(read.error)
      return
    }
    setError(null)
    setState('starting')
    try {
      const res = await fetch(`${apiBase}/v1/public/cost-dashboard/${encodeURIComponent(token)}/topups`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ amount_cents: read.cents }),
      })
      const body: unknown = await res.json().catch(() => null)
      const url = (body as { url?: unknown } | null)?.url
      if (res.status !== 201 || typeof url !== 'string') {
        setState('idle')
        setError(purchaseRefusal(res.status, body))
        return
      }
      setState('leaving')
      window.location.href = url
    } catch {
      setState('idle')
      setError(purchaseRefusal(0, null))
    }
  }

  return (
    <form onSubmit={buy} noValidate className="space-y-3 border-t border-border pt-6">
      <h2 className="text-base font-semibold text-foreground">Buy credit</h2>
      <div className="space-y-1.5">
        <Label htmlFor="credit-amount">Amount ({offer.currency})</Label>
        <div className="flex gap-2">
          <Input
            id="credit-amount"
            inputMode="decimal"
            autoComplete="off"
            value={amount}
            onChange={e => setAmount(e.target.value)}
            aria-invalid={error !== null}
            aria-describedby={error ? 'credit-amount-hint credit-amount-error' : 'credit-amount-hint'}
            className="max-w-40 tabular-nums"
          />
          <Button type="submit" disabled={state !== 'idle'}>
            {state === 'idle' ? 'Buy credit' : <><Loader2 size={14} className="animate-spin mr-2" aria-hidden="true" />Opening payment…</>}
          </Button>
        </div>
        <p id="credit-amount-hint" className="text-xs text-muted-foreground">
          The smallest purchase is {formatCents(offer.min_amount_cents, offer.currency)}. You see the total, with any tax, before you pay.
        </p>
        {error && <p id="credit-amount-error" role="alert" className="text-sm text-destructive">{error}</p>}
      </div>
    </form>
  )
}
