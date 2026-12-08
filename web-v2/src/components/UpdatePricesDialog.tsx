import { useState } from 'react'
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { Loader2, RefreshCw } from 'lucide-react'

import { api, ApiError, type Meter, type PlanDetail } from '@/lib/api'
import type { PlanPriceList } from '@/lib/gen/schemas/planPriceList'
import type { UpdatePricesPreview } from '@/lib/gen/schemas/updatePricesPreview'
import type { UpdatePricesPriceLine } from '@/lib/gen/schemas/updatePricesPriceLine'
import type { UpdatePricesCostLine } from '@/lib/gen/schemas/updatePricesCostLine'
import { getListProviderCostsQueryKey } from '@/lib/gen/queries.gen'
import { showApiError } from '@/lib/formErrors'
import { money, unitScale } from '@/lib/priceDisplay'
import {
  LEFT_ALONE_REASONS, effectiveSentence, followsListSentence, listName, providerName, providerNames, recordOnlySentence,
} from '@/lib/priceListUpdate'
import { useDebouncedValue } from '@/hooks/useDebouncedValue'
import { Callout } from '@/components/Callout'
import { ScrollPane } from '@/components/ui/scroll-pane'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'

// PriceListCard is the plan page's line for a plan a price list made: the
// list, version, markup and providers it last took, and Update prices.
export function PriceListCard({ plan, meters }: { plan: PlanDetail & { price_list: PlanPriceList }; meters: Meter[] }) {
  const [open, setOpen] = useState(false)
  const { data: recipes } = useQuery({ queryKey: ['recipes'], queryFn: api.listRecipes, select: (r) => r.data })
  const list = plan.price_list
  return (
    <Card className="mt-6">
      <CardContent className="flex flex-wrap items-center justify-between gap-3 py-4">
        <p className="text-sm text-foreground">
          Made from the price list “{listName(list.key, recipes)}”, version {list.version}, at a {list.markup_percent}% markup, for {providerNames(list.providers)}.
        </p>
        <Button variant="outline" size="sm" onClick={() => setOpen(true)}>
          <RefreshCw size={14} className="mr-1.5" />
          Update prices
        </Button>
      </CardContent>
      {open && <UpdatePricesDialog plan={plan} meters={meters} onClose={() => setOpen(false)} />}
    </Card>
  )
}

// UpdatePricesDialog previews bringing the plan up to the list in this
// release, at the markup and providers typed, and makes exactly the preview
// shown. A changed markup or tick previews again. When the update answers
// price_list_changed, it previews again and says so; it never retries the
// write by itself.
function UpdatePricesDialog({ plan, meters, onClose }: {
  plan: PlanDetail & { price_list: PlanPriceList }
  meters: Meter[]
  onClose: () => void
}) {
  const queryClient = useQueryClient()
  const list = plan.price_list
  const { data: recipes } = useQuery({ queryKey: ['recipes'], queryFn: api.listRecipes, select: (r) => r.data })
  const recipe = recipes?.find(r => r.key === list.key || r.replaces?.includes(list.key))
  const allProviders = recipe?.providers ?? list.providers

  const [markup, setMarkup] = useState(list.markup_percent)
  const [providers, setProviders] = useState(list.providers)
  // Set when an update found the preview had moved; cleared by a new input.
  const [moved, setMoved] = useState(false)
  const typed = markup.trim()
  const markupOk = /^\d+(\.\d+)?$/.test(typed)
  const sentMarkup = useDebouncedValue(typed, 400)

  // The preview writes nothing, so it runs as a query on the inputs. The
  // markup goes as the text typed, so the server reads it exactly.
  const preview = useQuery({
    queryKey: ['update-prices-preview', plan.id, sentMarkup, providers],
    queryFn: () => api.previewPlanPriceUpdate(plan.id, { markup_percent: sentMarkup, providers }),
    enabled: /^\d+(\.\d+)?$/.test(sentMarkup) && providers.length > 0,
    placeholderData: keepPreviousData,
    retry: false,
    gcTime: 0,
  })
  const p = preview.data
  const err = preview.error instanceof ApiError ? preview.error : undefined
  // The preview on screen is the one for what is typed and ticked now.
  const current = !!p && !preview.isFetching && !preview.isPlaceholderData && sentMarkup === typed && !preview.error

  const update = useMutation({
    // The preview's own markup and providers go back with its fingerprint.
    mutationFn: (shown: UpdatePricesPreview) =>
      api.updatePlanPrices(plan.id, { markup_percent: shown.markup_percent, providers: shown.providers, fingerprint: shown.fingerprint }),
    onSuccess: (made) => {
      toast.success(`${plan.name} now follows version ${made.to.version} of the list.`)
      queryClient.invalidateQueries({ queryKey: ['plan', plan.id] })
      queryClient.invalidateQueries({ queryKey: ['plans'] })
      queryClient.invalidateQueries({ queryKey: getListProviderCostsQueryKey() })
      onClose()
    },
    onError: (e) => {
      if (e instanceof ApiError && e.code === 'price_list_changed') {
        setMoved(true)
        void preview.refetch()
        return
      }
      showApiError(e, 'Update failed')
    },
  })

  const setInput = (fn: () => void) => { setMoved(false); fn() }
  const toggle = (name: string, on: boolean) =>
    setInput(() => setProviders(prev => allProviders.filter(x => x === name ? on : prev.includes(x))))

  const unitOf = (meterId: string) => meters.find(m => m.id === meterId)?.unit ?? ''

  return (
    <Dialog open onOpenChange={(o) => { if (!o) onClose() }}>
      {/* eslint-disable-next-line no-restricted-syntax -- DialogContent scrolls as ONE box including its own close button, so a content mask would fade that button (as RecipesTab's dialog). */}
      <DialogContent className="sm:max-w-2xl max-h-[85vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Update prices from the price list</DialogTitle>
          <DialogDescription>
            What the price list “{listName(list.key, recipes)}” in this release changes on {plan.name}, at the markup and providers below. Nothing changes until you update.
          </DialogDescription>
        </DialogHeader>

        <div className="flex flex-wrap gap-6">
          <div className="w-40">
            <Label htmlFor="update-markup" className="text-sm">Markup (%)</Label>
            <Input
              id="update-markup"
              type="text"
              inputMode="decimal"
              value={markup}
              onChange={(e) => setInput(() => setMarkup(e.target.value))}
              aria-invalid={!markupOk || err?.field === 'markup_percent' ? true : undefined}
              className="mt-1.5"
            />
          </div>
          {allProviders.length > 1 && (
            <fieldset>
              <legend className="text-sm font-medium">Providers</legend>
              <div className="flex flex-wrap gap-4 mt-2.5">
                {allProviders.map(name => (
                  <label key={name} className="flex items-center gap-2 cursor-pointer">
                    <Checkbox checked={providers.includes(name)} onCheckedChange={(v) => toggle(name, v === true)} />
                    <span className="text-sm">{providerName(name)}</span>
                  </label>
                ))}
              </div>
            </fieldset>
          )}
        </div>
        {!markupOk && <p className="text-xs text-destructive -mt-2">Enter a number, such as 30 or 12.5.</p>}
        {providers.length === 0 && <p className="text-xs text-destructive -mt-2">Tick at least one provider.</p>}

        {moved && current && (
          <Callout tone="amber" title="The preview changed">
            The plan, its costs or the price list changed since the last preview. This is the new one: check it, then update.
          </Callout>
        )}

        {err && sentMarkup === typed ? (
          <p className="text-sm text-destructive" role="alert">
            {err.code === 'plan_not_from_price_list'
              ? 'The price list that made this plan is not in this release, so the plan cannot be updated from it.'
              : err.message}
          </p>
        ) : !p ? (
          markupOk && providers.length > 0 && (
            <p className="text-sm text-muted-foreground flex items-center gap-2">
              <Loader2 size={14} className="animate-spin" /> Working out what changes…
            </p>
          )
        ) : (
          <div className={current ? '' : 'opacity-60'} aria-busy={!current}>
            <PreviewBody p={p} unitOf={unitOf} currency={plan.currency} />
          </div>
        )}

        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            onClick={() => p && update.mutate(p)}
            disabled={!current || p.up_to_date || update.isPending || !markupOk || providers.length === 0}
          >
            {update.isPending && <Loader2 size={14} className="mr-1.5 animate-spin" />}
            {current && p.up_to_date ? 'Up to date' : 'Update prices'}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// PreviewBody lists what the update changes, then what it leaves alone
// with the reason. Lines already at the list's rate are one sentence, not
// changes. When those are the only difference, that sentence is all.
function PreviewBody({ p, unitOf, currency }: {
  p: UpdatePricesPreview
  unitOf: (meterId: string) => string
  currency: string
}) {
  const follows = followsListSentence(p.prices.follows_list.length, p.costs.follows_list.length)
  const changes = p.prices.changes.length + p.costs.changes.length
  if (changes === 0 && follows) return <p className="text-sm text-foreground">{follows}</p>

  const planRate = (l: UpdatePricesPriceLine, ...cents: (string | undefined)[]) => rates(cents, unitOf(l.meter_id), currency)
  // A provider cost is US cents per token.
  const costRate = (...cents: (string | undefined)[]) => rates(cents, 'tokens', 'USD')
  const record = recordOnlySentence(p)

  return (
    <div className="space-y-4">
      {p.up_to_date && (
        <p className="text-sm text-foreground">
          Nothing to update: the plan already follows version {p.to.version} of the list at a {p.markup_percent}% markup.
        </p>
      )}
      {record && <p className="text-sm text-foreground">{record}</p>}

      {p.prices.changes.length > 0 && (
        <Section title={`Prices to change (${p.prices.changes.length})`}>
          {p.prices.changes.map((l, i) => (
            <Line key={i} label={lineLabel(l.dimension_match)}>
              {l.kind === 'add'
                ? <>New price: {planRate(l, l.list_unit_amount_cents)}</>
                : planRate(l, l.unit_amount_cents, l.list_unit_amount_cents)}
            </Line>
          ))}
        </Section>
      )}
      {p.costs.changes.length > 0 && (
        <Section title={`Provider costs to save (${p.costs.changes.length})`}>
          {p.costs.changes.map((l, i) => (
            <Line key={i} label={costLabel(l)}>
              {l.kind === 'add'
                ? <>New cost: {costRate(l.list_unit_cost_cents)}</>
                : costRate(l.unit_cost_cents, l.list_unit_cost_cents)}
            </Line>
          ))}
        </Section>
      )}
      {changes > 0 && follows && <p className="text-sm text-foreground">{follows}</p>}
      {p.prices.changes.length > 0 && <p className="text-sm text-muted-foreground">{effectiveSentence(p.effective)}</p>}

      <LeftAlone p={p} planRate={planRate} costRate={costRate} />
    </div>
  )
}

// LeftAlone groups what the update leaves as it is by reason, in plain
// words. A provider not taken is one line per provider: its prices are
// the whole block, which a tick above adds.
function LeftAlone({ p, planRate, costRate }: {
  p: UpdatePricesPreview
  planRate: (l: UpdatePricesPriceLine, ...cents: (string | undefined)[]) => string
  costRate: (...cents: (string | undefined)[]) => string
}) {
  const groups = Object.entries(LEFT_ALONE_REASONS).map(([kind, reason]) => ({
    kind,
    reason,
    prices: p.prices.left_alone.filter(l => l.kind === kind),
    costs: p.costs.left_alone.filter(l => l.kind === kind),
  })).filter(g => g.prices.length + g.costs.length > 0)
  if (groups.length === 0) return null

  return (
    <div className="space-y-3 border-t border-border pt-4">
      <p className="text-sm font-medium text-foreground">Left as they are</p>
      {groups.map(g => (
        <Section key={g.kind} title={`${g.reason} (${g.prices.length + g.costs.length})`}>
          {g.kind === 'provider_not_taken'
            ? [...new Set(g.prices.map(l => l.provider ?? ''))].map(name => (
                <li key={name} className="text-sm text-muted-foreground">
                  {providerName(name)}: {g.prices.filter(l => l.provider === name).length} prices. Tick {providerName(name)} above to add them.
                </li>
              ))
            : <>
                {g.prices.map((l, i) => (
                  <Line key={`p${i}`} label={lineLabel(l.dimension_match)}>
                    {leftAloneRates(planRate(l, l.unit_amount_cents), l.list_unit_amount_cents === undefined ? undefined : planRate(l, l.list_unit_amount_cents))}
                  </Line>
                ))}
                {g.costs.map((l, i) => (
                  <Line key={`c${i}`} label={`Cost: ${costLabel(l)}`}>
                    {leftAloneRates(costRate(l.unit_cost_cents), costRate(l.list_unit_cost_cents))}
                  </Line>
                ))}
              </>}
        </Section>
      ))}
    </div>
  )
}

function leftAloneRates(yours: string, list: string | undefined): string {
  return list === undefined ? `yours ${yours}` : `yours ${yours}, the list's ${list}`
}

// A long section scrolls on its own, so what follows it stays in reach.
function Section({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <section>
      <p className="text-xs font-medium text-muted-foreground uppercase tracking-wide mb-1">{title}</p>
      <ScrollPane as="ul" className="space-y-0.5 max-h-56 pr-1">{children}</ScrollPane>
    </section>
  )
}

function Line({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <li className="text-sm flex flex-wrap gap-x-2">
      <span className="font-mono text-foreground">{label}</span>
      <span className="text-muted-foreground">{children}</span>
    </li>
  )
}

// A price's labels: model, then token type, then any other label.
function lineLabel(match: Record<string, string>): string {
  const { model, token_type, ...rest } = match
  return [model, token_type, ...Object.values(rest)].filter(Boolean).join(' · ')
}

// One rate, or "from → to", in operator units: token rates per 1M tokens.
// A rate the line lacks is a dash.
function rates(cents: (string | undefined)[], unit: string, currency: string): string {
  const { scale, per } = unitScale(unit)
  return `${cents.map(c => (c === undefined ? '—' : money(c, scale, currency))).join(' → ')} / ${per}`
}

function costLabel(l: UpdatePricesCostLine): string {
  return `${providerName(l.provider)} · ${l.model} · ${l.token_type}`
}
