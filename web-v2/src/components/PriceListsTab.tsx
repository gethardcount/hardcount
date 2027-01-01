import { useState } from 'react'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { useNavigate } from 'react-router-dom'
import { api, ApiError } from '@/lib/api'
import { getListProviderCostsQueryKey } from '@/lib/gen/queries.gen'
import type { PriceList } from '@/lib/gen/schemas/priceList'
import { CreatePlanFromPriceListBodyCurrency as Currency } from '@/lib/gen/schemas/createPlanFromPriceListBodyCurrency'
import { providerName } from '@/lib/priceListUpdate'
import { showApiError } from '@/lib/formErrors'
import { LoadError } from '@/components/LoadError'

import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Checkbox } from '@/components/ui/checkbox'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { TableSkeleton } from '@/components/ui/TableSkeleton'

import { Loader2, Plus } from 'lucide-react'

/**
 * The Price lists tab of the Pricing page: the built-in rates from which a
 * plan can be made.
 */
export function PriceListsTab() {
  const [making, setMaking] = useState<PriceList | null>(null)
  const { data: lists, isLoading, error, refetch } = useQuery({ queryKey: ['price-lists'], queryFn: api.listPriceLists, select: r => r.data })

  return (
    <>
      <p className="text-sm text-muted-foreground mt-4 max-w-2xl">
        A price list holds the public rates of AI providers. Make a plan from it at your markup, and change any price after. When a release changes the list, update the plan on its page.
      </p>

      {error || isLoading ? (
        <Card className="mt-4">
          <CardContent className="p-0">
            {error
              ? <LoadError what="price lists" error={error} onRetry={() => refetch()} />
              : <TableSkeleton columns={3} />}
          </CardContent>
        </Card>
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 gap-4 mt-4">
          {lists?.map(l => <PriceListOffer key={l.key} list={l} onNewPlan={() => setMaking(l)} />)}
        </div>
      )}

      {making && <NewPlanDialog list={making} onClose={() => setMaking(null)} />}
    </>
  )
}

function PriceListOffer({ list, onNewPlan }: { list: PriceList; onNewPlan: () => void }) {
  return (
    <Card>
      <CardContent className="p-5">
        <h3 className="text-base font-semibold text-foreground">{list.name}</h3>
        <p className="text-xs text-muted-foreground mt-1">Version {list.version} · {list.prices.length} prices</p>
        <p className="text-sm text-muted-foreground mt-3 leading-relaxed">{list.summary}</p>
        {list.description && (
          <details className="mt-3 text-sm text-muted-foreground">
            <summary className="cursor-pointer text-foreground">What it covers</summary>
            <p className="mt-2 leading-relaxed whitespace-pre-line">{list.description}</p>
          </details>
        )}
        <div className="mt-5 flex justify-end">
          <Button size="sm" onClick={onNewPlan}><Plus size={14} className="mr-1.5" />New plan</Button>
        </div>
      </CardContent>
    </Card>
  )
}

type Problems = { name?: string; code?: string; markup_percent?: string }

function NewPlanDialog({ list, onClose }: { list: PriceList; onClose: () => void }) {
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const [form, setForm] = useState({ name: '', code: '', markup_percent: '0' })
  const [currency, setCurrency] = useState<Currency>('USD')
  const [providers, setProviders] = useState<string[]>(list.providers)
  const [problems, setProblems] = useState<Problems>({})
  // "New customers get this plan" is ticked only for the account's first plan.
  // A later one may be the special rate of one customer. What the operator
  // ticks wins.
  const { data: plans } = useQuery({ queryKey: ['plans'], queryFn: api.listPlans })
  const [tick, setTick] = useState<boolean | null>(null)
  const currentDefault = plans?.data.find(p => p.default_for_new_customers)
  const forNewCustomers = tick ?? plans?.data.length === 0

  const set = (key: keyof typeof form) => (e: React.ChangeEvent<HTMLInputElement>) => {
    setForm(f => ({ ...f, [key]: e.target.value }))
    setProblems(p => ({ ...p, [key]: undefined }))
  }

  const create = useMutation({
    // Send the markup as it was typed. The server reads it without rounding.
    mutationFn: () => api.createPlanFromPriceList(list.key, {
      name: form.name.trim(), code: form.code.trim(), currency, markup_percent: form.markup_percent.trim(),
      providers, default_for_new_customers: forNewCustomers,
    }),
    onSuccess: (plan) => {
      toast.success('Plan created')
      // 'plan' too, for the page of the plan that new customers got until now.
      for (const key of ['plans', 'plan', 'meters']) {
        queryClient.invalidateQueries({ queryKey: [key] })
      }
      queryClient.invalidateQueries({ queryKey: getListProviderCostsQueryKey() })
      onClose()
      navigate(`/plans/${plan.id}`)
    },
    onError: (err) => {
      if (err instanceof ApiError && err.code === 'already_exists' && err.field === 'code') {
        setProblems({ code: 'Another plan has this code. Type another.' })
        return
      }
      showApiError(err, "Couldn't create the plan")
    },
  })

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    const found: Problems = {}
    if (!form.name.trim()) found.name = 'Enter a plan name.'
    if (!form.code.trim()) found.code = 'Enter a code.'
    else if (!/^[A-Za-z0-9_-]+$/.test(form.code.trim())) found.code = 'Letters, numbers, hyphens and underscores only.'
    if (!/^\d+(\.\d+)?$/.test(form.markup_percent.trim())) found.markup_percent = 'Enter a number, such as 30 or 12.5.'
    setProblems(found)
    if (Object.keys(found).length === 0) create.mutate()
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      {/* eslint-disable-next-line no-restricted-syntax -- DialogContent scrolls as ONE box including its own close button, so a content mask would fade that button. Giving dialogs a scrolling BODY inside a fixed shell is a redesign of every dialog; tracked, not bundled here. */}
      <DialogContent className="sm:max-w-lg max-h-[85vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>New plan from {list.name}</DialogTitle>
          <DialogDescription>
            Make as many plans from the list as you need, such as a second tier or one customer's negotiated rate. To put a customer on a plan, open the customer's page.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={submit} noValidate className="space-y-4">
          <Field id="list-plan-name" label="Plan name" hint="Shown to your customers" problem={problems.name}
            value={form.name} onChange={set('name')} placeholder="AI API" maxLength={255} />
          <Field id="list-plan-code" label="Code" hint="Unique identifier used in API calls. It cannot change later." problem={problems.code}
            value={form.code} onChange={set('code')} placeholder="ai_api_pro" maxLength={100} className="font-mono" />
          <Field id="list-plan-markup" label="Markup (%)" hint="Added to every list price: 30 puts each price 30% above the list." problem={problems.markup_percent}
            value={form.markup_percent} onChange={set('markup_percent')} inputMode="decimal" />
          <div>
            <Label htmlFor="list-plan-currency">Currency</Label>
            <Select value={currency} onValueChange={(v) => { if (v) setCurrency(v) }}>
              <SelectTrigger id="list-plan-currency" className="w-full mt-1"><SelectValue /></SelectTrigger>
              <SelectContent>
                {Object.values(Currency).map(c => <SelectItem key={c} value={c}>{c}</SelectItem>)}
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground mt-1">
              The list's figures are US dollar amounts. A plan in EUR or GBP takes the same figures, with no conversion.
            </p>
          </div>
          <ProviderTicks list={list} chosen={providers} onChange={setProviders} />
          <div>
            <label className="flex items-center gap-2 cursor-pointer has-data-disabled:cursor-default">
              <Checkbox checked={forNewCustomers} disabled={!plans} onCheckedChange={(v) => setTick(v === true)} />
              <span className="text-sm">New customers get this plan</span>
            </label>
            {forNewCustomers && currentDefault && (
              <p className="text-xs text-muted-foreground mt-1 ml-6">
                New customers start on {currentDefault.name} now. Customers already on it stay on it.
              </p>
            )}
          </div>

          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" disabled={create.isPending || providers.length === 0}>
              {create.isPending && <Loader2 size={14} className="mr-1.5 animate-spin" />}
              Create plan
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function Field({ id, label, hint, problem, className = '', ...input }: {
  id: string; label: string; hint: string; problem?: string
} & React.ComponentProps<typeof Input>) {
  return (
    <div>
      <Label htmlFor={id}>{label}</Label>
      <Input id={id} aria-invalid={problem ? true : undefined} className={`mt-1 ${className}`} {...input} />
      {problem
        ? <p className="text-xs text-destructive mt-1">{problem}</p>
        : <p className="text-xs text-muted-foreground mt-1">{hint}</p>}
    </div>
  )
}

/** A tick for each provider on the list, with its number of prices. */
function ProviderTicks({ list, chosen, onChange }: { list: PriceList; chosen: string[]; onChange: (names: string[]) => void }) {
  return (
    <fieldset>
      <legend className="text-sm font-medium">Providers</legend>
      <div className="space-y-1.5 mt-2">
        {list.providers.map(name => (
          <label key={name} className="flex items-center gap-2 cursor-pointer">
            <Checkbox
              checked={chosen.includes(name)}
              onCheckedChange={(on) => onChange(list.providers.filter(p => p === name ? on === true : chosen.includes(p)))}
            />
            <span className="text-sm">{providerName(name)}</span>
            <span className="text-xs text-muted-foreground">{list.prices.filter(p => p.provider === name).length} prices</span>
          </label>
        ))}
      </div>
      {chosen.length === 0 && <p className="text-xs text-destructive mt-1">Tick at least one provider.</p>}
    </fieldset>
  )
}
