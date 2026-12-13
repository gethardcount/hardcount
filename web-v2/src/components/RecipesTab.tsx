import { useState } from 'react'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { useNavigate } from 'react-router-dom'
import { api, ApiError, formatDateTime } from '@/lib/api'
import { getListProviderCostsQueryKey } from '@/lib/gen/queries.gen'
import type { RecipeListItem } from '@/lib/gen/schemas/recipeListItem'
import type { RecipeDetail } from '@/lib/gen/schemas/recipeDetail'
import type { RecipeOverride } from '@/lib/gen/schemas/recipeOverride'
import type { RecipePreviewResult } from '@/lib/gen/schemas/recipePreviewResult'
import { priceRate } from '@/lib/priceDisplay'
import { providerName } from '@/lib/priceListUpdate'
import { showApiError } from '@/lib/formErrors'
import { LoadError } from '@/components/LoadError'

import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Checkbox } from '@/components/ui/checkbox'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { EmptyState } from '@/components/EmptyState'
import { TableSkeleton } from '@/components/ui/TableSkeleton'

import { Box, Loader2, Eye, Sparkles, AlertTriangle, CheckCircle2 } from 'lucide-react'
import { ScrollPane } from '@/components/ui/scroll-pane'

/** The Pricing page's Recipes tab: ready-made pricing, installed in one click. */
export function RecipesTab() {
  const [selected, setSelected] = useState<{ recipe: RecipeListItem; mode: DialogMode } | null>(null)

  // Recipes are built into the server, so an empty list only ever meant the
  // request failed. A failure now shows as one, with Retry.
  const { data, isLoading, error, refetch } = useQuery({
    queryKey: ['recipes'],
    queryFn: () => api.listRecipes(),
  })

  const recipes = data?.data ?? []

  return (
    <>
      <p className="text-sm text-muted-foreground mt-4 max-w-2xl">
        Ready-made pricing for common AI products. One click creates the meter, prices and plan, filled in with a provider's public rates; change the numbers after.
      </p>

      {error ? (
        <Card className="mt-4">
          <CardContent className="p-0">
            <LoadError what="recipes" error={error} onRetry={() => refetch()} />
          </CardContent>
        </Card>
      ) : isLoading ? (
        <Card className="mt-4">
          <CardContent className="p-0">
            <TableSkeleton columns={3} />
          </CardContent>
        </Card>
      ) : recipes.length === 0 ? (
        <Card className="mt-4">
          <CardContent className="p-0">
            <EmptyState
              icon={Box}
              title="No recipes available yet"
              description="Recipes are ready-made billing setups for common AI usage models — per-token pricing by model. None are available on this server yet."
            />
          </CardContent>
        </Card>
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 gap-4 mt-4">
          {recipes.map(r => (
            <RecipeCard
              key={r.key}
              recipe={r}
              onConfigure={() => setSelected({ recipe: r, mode: 'install' })}
              onNewPlan={() => setSelected({ recipe: r, mode: 'plan' })}
            />
          ))}
        </div>
      )}

      {selected && (
        <RecipeDialog
          recipe={selected.recipe}
          mode={selected.mode}
          onClose={() => setSelected(null)}
        />
      )}
    </>
  )
}

function RecipeCard({ recipe, onConfigure, onNewPlan }: { recipe: RecipeListItem; onConfigure: () => void; onNewPlan: () => void }) {
  const c = recipe.creates
  const installed = !!recipe.instantiated

  return (
    <Card className={installed ? 'ring-primary/40' : ''}>
      <CardContent className="p-5">
        <div className="flex items-start justify-between gap-3">
          <h3 className="text-base font-semibold text-foreground">{recipe.name}</h3>
          {installed && (
            <Badge variant="success" className="shrink-0">
              <CheckCircle2 size={12} className="mr-1" />
              Installed
            </Badge>
          )}
        </div>

        <p className="text-sm text-muted-foreground mt-3 leading-relaxed">{recipe.summary}</p>

        <div className="flex flex-wrap gap-1.5 mt-4">
          {c.meters > 0 && <Chip n={c.meters} label="usage meter" />}
          {c.prices > 0 && <Chip n={c.prices} label="price" />}
          {c.plans > 0 && <Chip n={c.plans} label="plan" />}
        </div>

        {recipe.instantiated && (
          <p className="text-xs text-muted-foreground mt-3">
            Installed {formatDateTime(recipe.instantiated.created_at)}
          </p>
        )}

        <div className="mt-5 flex items-center justify-between">
          <span className="text-xs text-muted-foreground">
            {recipe.overridable.length} setting{recipe.overridable.length !== 1 ? 's' : ''} {installed ? 'set at install' : 'you can adjust'}
          </span>
          <div className="flex items-center gap-2">
            <Button size="sm" variant={installed ? 'outline' : 'default'} onClick={onConfigure}>
              {installed ? 'View' : 'Configure'}
            </Button>
            {/* New plan shows only on an installed list: before that, Install makes the list's first plan. */}
            {installed && <Button size="sm" onClick={onNewPlan}>New plan</Button>}
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

function Chip({ n, label }: { n: number; label: string }) {
  return (
    <span className="inline-flex items-center text-xs font-medium bg-muted text-foreground px-2 py-0.5 rounded">
      {n} {label}{n !== 1 ? 's' : ''}
    </span>
  )
}

// install: install the list, or view the install. plan: make one more plan
// from the list, with the install's form.
type DialogMode = 'install' | 'plan'

function RecipeDialog({ recipe, mode, onClose }: { recipe: RecipeListItem; mode: DialogMode; onClose: () => void }) {
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const installed = !!recipe.instantiated
  const newPlan = mode === 'plan'
  const editable = newPlan || !installed
  // An install made under the key of a recipe this one replaced: a setting
  // it was not given took that recipe's default, which this page does not
  // know, so it shows empty.
  const installedAsReplaced = !newPlan && installed && recipe.instantiated?.recipe_key !== recipe.key
  // View on an installed recipe opens a READ-ONLY dialog seeded with the settings the
  // install was given (recorded on the badge): re-apply is a no-op that
  // never reads overrides, so live inputs here would accept edits that can
  // do nothing. It has no Preview: the badge does not record the providers,
  // so a preview could list prices the plan does not have.
  const [overrides, setOverrides] = useState<Record<string, string | number>>(() => {
    if (newPlan || !installed) return {}
    const recorded = recipe.instantiated?.overrides ?? {}
    const out: Record<string, string | number> = {}
    for (const schema of recipe.overridable) {
      const v = recorded[schema.key]
      if (typeof v === 'string' || typeof v === 'number') out[schema.key] = v
    }
    return out
  })
  const [preview, setPreview] = useState<RecipePreviewResult | null>(null)
  // Every provider is ticked at first. The ticks are offered only before an
  // install or for a new plan, and only when the list has more than one
  // provider.
  const [providers, setProviders] = useState<string[]>(recipe.providers)
  const chooseProviders = editable && recipe.providers.length > 1
  const sentProviders = chooseProviders ? providers : undefined
  // "New customers get this plan" is ticked at install when the mode has no
  // plan for new customers yet, and never at first for a new plan; the
  // operator's own tick wins.
  const { data: plans } = useQuery({ queryKey: ['plans'], queryFn: api.listPlans, enabled: editable })
  const [newCustomersTick, setNewCustomersTick] = useState<boolean | null>(null)
  const currentDefault = plans?.data.find(p => p.default_for_new_customers)
  const giveNewCustomers = newCustomersTick ?? (!newPlan && plans ? !currentDefault : false)

  const detailQuery = useQuery({
    queryKey: ['recipe', recipe.key],
    queryFn: async () => {
      try {
        return await api.getRecipe(recipe.key)
      } catch {
        return null as RecipeDetail | null
      }
    },
  })
  const detail = detailQuery.data

  const previewMutation = useMutation({
    mutationFn: () => api.previewRecipe(recipe.key, overrides, sentProviders),
    onSuccess: (res) => setPreview(res),
    onError: (err) => showApiError(err, 'Preview failed'),
  })

  const installMutation = useMutation({
    mutationFn: () =>
      api.instantiateRecipe({
        key: recipe.key,
        overrides,
        providers: sentProviders,
        default_for_new_customers: giveNewCustomers,
      }),
    onSuccess: (res) => {
      toast.success(`Installed ${recipe.name}`)
      // The Plans and Meters tab counts sit beside this tab.
      // 'plan': with the role given, the page of the plan that lost it.
      for (const key of ['recipes', 'plans', 'plan', 'meters']) {
        queryClient.invalidateQueries({ queryKey: [key] })
      }
      queryClient.invalidateQueries({ queryKey: getListProviderCostsQueryKey() })
      onClose()
      // Send the operator straight to the catalog — the new plan is the
      // most likely next thing they want to look at. plan_ids is omitted
      // when empty (server-side omitempty), so guard the read.
      const planId = res.created_objects.plan_ids?.[0]
      if (planId) {
        navigate(`/plans/${planId}`)
      } else {
        navigate('/pricing')
      }
    },
    onError: (err) => showApiError(err, 'Install failed'),
  })

  const planMutation = useMutation({
    mutationFn: () =>
      api.createRecipePlan(recipe.key, {
        overrides,
        providers: sentProviders,
        default_for_new_customers: giveNewCustomers,
      }),
    onSuccess: (plan) => {
      toast.success('Plan created')
      for (const key of ['plans', 'plan', 'meters']) {
        queryClient.invalidateQueries({ queryKey: [key] })
      }
      queryClient.invalidateQueries({ queryKey: getListProviderCostsQueryKey() })
      onClose()
      navigate(`/plans/${plan.id}`)
    },
    onError: (err) => {
      if (err instanceof ApiError && err.code === 'already_exists' && err.field === 'code') {
        toast.error("Couldn't create the plan", { description: 'Another plan has this ID. Type another.' })
        return
      }
      showApiError(err, "Couldn't create the plan")
    },
  })

  // A changed setting makes the preview shown out of date, so it goes.
  const setOverride = (k: string, v: string | number) => {
    setOverrides(prev => ({ ...prev, [k]: v }))
    setPreview(null)
  }
  const toggleProvider = (name: string, on: boolean) => {
    setProviders(prev => recipe.providers.filter(p => p === name ? on : prev.includes(p)))
    setPreview(null)
  }
  // A new plan starts with no name or ID: the list's default ID is usually
  // the installed plan's, and the server refuses a taken one.
  const startsEmpty = (key: string) => installedAsReplaced || (newPlan && (key === 'plan_name' || key === 'plan_code'))
  const valueOf = (schema: RecipeOverride) => overrides[schema.key] ?? (startsEmpty(schema.key) ? '' : String(schema.default ?? ''))
  const problemOf = (schema: RecipeOverride) => editable ? overrideProblem(schema, valueOf(schema)) : null
  // No provider ticked is refused here: the install reads an empty list as
  // every provider.
  const invalid = editable && (recipe.overridable.some(schema => problemOf(schema) !== null) ||
    (chooseProviders && providers.length === 0))

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      {/* eslint-disable-next-line no-restricted-syntax -- DialogContent scrolls as ONE box including its own close button, so a content mask would fade that button. Giving dialogs a scrolling BODY inside a fixed shell is a redesign of every dialog; tracked, not bundled here. */}
      <DialogContent className="sm:max-w-2xl max-h-[85vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Sparkles size={16} className="text-primary" />
            {newPlan ? `New plan from ${recipe.name}` : recipe.name}
          </DialogTitle>
          <DialogDescription>
            {newPlan
              ? 'Make another plan from this price list, with its own name, ID, markup and providers, for a second tier or one customer at a negotiated rate. To put a customer on it, click Move or Put on a plan on their page.'
              : recipe.summary}
          </DialogDescription>
        </DialogHeader>

        {!newPlan && detail?.description && (
          <div className="text-sm text-muted-foreground leading-relaxed whitespace-pre-line border-l-2 border-muted pl-3">
            {detail.description}
          </div>
        )}

        {/* Overrides */}
        <div>
          <Label className="text-xs uppercase tracking-wide text-muted-foreground">
            {newPlan ? 'Settings for the new plan' : installed ? 'Installed with these settings' : 'Customize before installing'}
          </Label>
          {recipe.overridable.length > 0 ? (
            <div className="space-y-3 mt-2">
              {recipe.overridable.map(schema => (
                <OverrideField
                  key={schema.key}
                  schema={schema}
                  value={valueOf(schema)}
                  onChange={(v) => setOverride(schema.key, v)}
                  disabled={!editable}
                  // A field not yet typed in says nothing about being empty.
                  problem={String(valueOf(schema)).trim() === '' && !(schema.key in overrides) ? null : problemOf(schema)}
                />
              ))}
            </div>
          ) : (
            <p className="text-sm text-muted-foreground mt-2">Nothing to customize — this recipe installs as-is.</p>
          )}
          {installedAsReplaced && (
            <p className="text-xs text-muted-foreground mt-2">
              Installed from an earlier release's recipe, which this one replaced. A setting not given at install took that recipe's default, so it shows empty here.
            </p>
          )}
          {!editable && (
            <p className="text-xs text-muted-foreground mt-2">
              Set at install and fixed here. On the plan's page you can rename the plan and edit its prices. Its currency and plan ID cannot change.
            </p>
          )}
        </div>

        {chooseProviders && (
          <ProviderTicks recipe={recipe} chosen={providers} onToggle={toggleProvider} />
        )}

        {editable && (
          <div>
            <label className="flex items-center gap-2 cursor-pointer has-data-disabled:cursor-default">
              <Checkbox checked={giveNewCustomers} disabled={!plans} onCheckedChange={(v) => setNewCustomersTick(v === true)} />
              <span className="text-sm">New customers get this plan</span>
            </label>
            {giveNewCustomers && currentDefault && (
              <p className="text-xs text-muted-foreground mt-1 ml-6">
                New customers start on {currentDefault.name} now. Customers already on it stay on it.
              </p>
            )}
          </div>
        )}

        {/* Preview */}
        {preview && (
          <div className="rounded-lg border border-input p-4 space-y-3">
            <p className="text-sm font-medium text-foreground">Preview</p>

            {preview.warnings.length > 0 && (
              <div className="rounded bg-amber-50 dark:bg-amber-950/30 border border-amber-200 dark:border-amber-800 p-3">
                <div className="flex items-center gap-2 text-amber-700 dark:text-amber-300 text-xs font-medium mb-1.5">
                  <AlertTriangle size={12} />
                  {preview.warnings.length} warning{preview.warnings.length !== 1 ? 's' : ''}
                </div>
                <ul className="text-xs text-amber-700 dark:text-amber-300 space-y-1">
                  {preview.warnings.map((w, i) => <li key={i}>· {w}</li>)}
                </ul>
              </div>
            )}

            <ObjectsList preview={preview} />
          </div>
        )}

        <DialogFooter className="gap-2 sm:justify-between">
          <span />
          <div className="flex items-center gap-2">
            <Button variant="outline" onClick={onClose}>Cancel</Button>
            {editable && (
              <Button
                variant="outline"
                onClick={() => previewMutation.mutate()}
                disabled={previewMutation.isPending || invalid}
              >
                {previewMutation.isPending ? <Loader2 size={14} className="mr-1.5 animate-spin" /> : <Eye size={14} className="mr-1.5" />}
                Preview
              </Button>
            )}
            {newPlan ? (
              <Button onClick={() => planMutation.mutate()} disabled={planMutation.isPending || invalid}>
                {planMutation.isPending ? <Loader2 size={14} className="mr-1.5 animate-spin" /> : <Sparkles size={14} className="mr-1.5" />}
                Create plan
              </Button>
            ) : (
              <Button
                onClick={() => installMutation.mutate()}
                disabled={installMutation.isPending || !!recipe.instantiated || invalid}
              >
                {installMutation.isPending ? <Loader2 size={14} className="mr-1.5 animate-spin" /> : <Sparkles size={14} className="mr-1.5" />}
                {recipe.instantiated ? 'Already installed' : 'Install recipe'}
              </Button>
            )}
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

/** A tick for each provider of the list, with how many prices it adds. */
function ProviderTicks({ recipe, chosen, onToggle }: {
  recipe: RecipeListItem
  chosen: string[]
  onToggle: (name: string, on: boolean) => void
}) {
  const count = (name: string) =>
    recipe.plans.reduce((n, plan) => n + plan.prices.filter(p => p.provider === name).length, 0)
  return (
    <fieldset>
      <legend className="text-xs uppercase tracking-wide text-muted-foreground">Providers</legend>
      <div className="space-y-1.5 mt-2">
        {recipe.providers.map(name => (
          <label key={name} className="flex items-center gap-2 cursor-pointer">
            <Checkbox checked={chosen.includes(name)} onCheckedChange={(v) => onToggle(name, v === true)} />
            <span className="text-sm">{providerName(name)}</span>
            <span className="text-xs text-muted-foreground">{count(name)} prices</span>
          </label>
        ))}
      </div>
      {chosen.length === 0 && <p className="text-xs text-destructive mt-1">Tick at least one provider.</p>}
    </fieldset>
  )
}

// Friendly labels + hints for the known recipe settings (stable across all
// recipes). Falls back to a humanized key for anything unmapped. empty and
// form say what is wrong with an empty value and one in the wrong form.
const OVERRIDE_LABELS: Record<string, { label: string; hint?: string; empty?: string; form?: string }> = {
  currency: { label: 'Currency' },
  plan_name: { label: 'Plan name', hint: 'Shown to your customers', empty: 'Enter a plan name.' },
  plan_code: {
    label: 'Plan ID',
    hint: 'Used in links & the API — lowercase letters, numbers, underscores',
    empty: 'Enter a plan ID.',
    form: 'Use lowercase letters, numbers and underscores, starting with a letter.',
  },
  markup_percent: { label: 'Markup (%)', hint: 'Added to every list price: 30 puts each price 30% above list' },
}

// overrideProblem says what is wrong with a setting, in words, or returns
// null. It checks what the recipe declares, so the server's refusal in its
// own terms is not the first word. A decimal goes as the text typed, so the
// server reads it exactly and checks its range; here only its shape is
// checked.
function overrideProblem(schema: RecipeOverride, value: string | number): string | null {
  const v = String(value)
  const words = OVERRIDE_LABELS[schema.key]
  if (v.trim() === '') return words?.empty ?? 'Enter a value.'
  if (schema.type === 'decimal') return /^\d+(\.\d+)?$/.test(v.trim()) ? null : 'Enter a number, such as 30 or 12.5.'
  if (schema.enum?.length && !schema.enum.includes(v)) return `Enter one of ${schema.enum.join(', ')}.`
  if (schema.pattern && !matches(schema.pattern, v)) return words?.form ?? 'Not in the form this setting takes.'
  return null
}

// matches tests v against a pattern the server declared; one this browser
// cannot read passes, and the server decides.
function matches(pattern: string, v: string): boolean {
  try {
    return new RegExp(pattern).test(v)
  } catch {
    return true
  }
}

function overrideLabel(key: string): string {
  return OVERRIDE_LABELS[key]?.label ?? (key.charAt(0).toUpperCase() + key.slice(1).replace(/_/g, ' '))
}

function OverrideField({
  schema,
  value,
  onChange,
  disabled,
  problem,
}: {
  schema: RecipeOverride
  value: string | number
  onChange: (v: string) => void
  disabled?: boolean
  problem: string | null
}) {
  const id = `override-${schema.key}`
  const label = overrideLabel(schema.key)
  const hint = OVERRIDE_LABELS[schema.key]?.hint
  return (
    <div>
      <div className="flex items-center justify-between gap-3">
        <Label htmlFor={id} className="text-sm">{label}</Label>
        {hint && <span className="text-xs text-muted-foreground text-right">{hint}</span>}
      </div>
      <Input
        id={id}
        type="text"
        inputMode={schema.type === 'decimal' ? 'decimal' : undefined}
        value={String(value)}
        onChange={(e) => onChange(e.target.value)}
        aria-invalid={problem ? true : undefined}
        className="mt-1.5"
        maxLength={schema.max_length}
        pattern={schema.pattern}
        disabled={disabled}
      />
      {problem && <p className="text-xs text-destructive mt-1">{problem}</p>}
    </div>
  )
}

function ObjectsList({ preview }: { preview: RecipePreviewResult }) {
  // Each price renders in its meter's units (tokens, calls) and
  // its plan's currency.
  const plans = preview.objects.plans ?? []
  const unitByEventName = new Map((preview.objects.meters ?? []).map(m => [m.event_name, m.unit]))
  const labels = (m: Record<string, string> | undefined) =>
    Object.entries(m ?? {}).map(([k, v]) => `${k}=${v}`).join(', ')
  const prices = plans.flatMap(plan => (plan.prices ?? []).map(p =>
    `${p.meter}${labels(p.dimension_match) ? ` (${labels(p.dimension_match)})` : ''} — ` +
    priceRate({ ...p, currency: plan.currency }, unitByEventName.get(p.meter) ?? ''),
  ))

  const sections: { label: string; items: string[] }[] = []
  if (preview.objects.meters?.length) sections.push({ label: 'Meters', items: preview.objects.meters.map(m => `${m.name} (${m.unit})`) })
  if (prices.length) sections.push({ label: 'Prices', items: prices })
  if (plans.length) sections.push({
    label: 'Plan',
    items: plans.map(p =>
      `${p.name} — ${p.currency}`,
    ),
  })

  if (sections.length === 0) {
    return <p className="text-xs text-muted-foreground">No objects to preview.</p>
  }

  // Every item renders — review is this panel's whole job, so nothing is
  // truncated; long price lists scroll inside their own section instead.
  return (
    <div className="space-y-2.5">
      {sections.map(s => (
        <div key={s.label}>
          <p className="text-xs font-medium text-muted-foreground uppercase tracking-wide mb-1">
            {s.label}
            {s.items.length > 8 && <span className="ml-1.5 normal-case tracking-normal">({s.items.length})</span>}
          </p>
          <ScrollPane as="ul" className="text-xs text-foreground space-y-0.5 font-mono max-h-48 pr-1">
            {s.items.map((it, i) => <li key={i}>· {it}</li>)}
          </ScrollPane>
        </div>
      ))}
    </div>
  )
}
