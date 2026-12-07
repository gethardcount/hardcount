import { useState, useMemo } from 'react'
import { StaleNotice } from '@/components/StaleNotice'
import { usePageTitle } from '@/hooks/usePageTitle'
import { useParams, Link, useNavigate } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useForm } from 'react-hook-form'
import { zodResolver } from '@hookform/resolvers/zod'
import { z } from 'zod'
import { toast } from 'sonner'
import { api, formatDate, formatDateTime, type PlanDetail, type Customer } from '@/lib/api'
import { applyApiError, showApiError } from '@/lib/formErrors'
import { LoadError } from '@/components/LoadError'
import { genericStatus, subscriptionStatus } from '@/lib/statusLabels'
import { StatusBadge } from '@/components/StatusBadge'

import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent,
  AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import {
  Table, TableBody, TableCell, TableHead, TableHeader, TableRow,
} from '@/components/ui/table'
import {
  Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
} from '@/components/ui/select'

import { Loader2, Pencil } from 'lucide-react'
import { PlanPricesCard } from '@/components/PlanPricesCard'
import { CopyButton } from '@/components/CopyButton'
import { DetailBreadcrumb } from '@/components/DetailBreadcrumb'
import { DetailSkeleton } from '@/components/ui/DetailSkeleton'
import { NextStep } from '@/components/NextStep'
import { useOnboardingSteps } from '@/hooks/useOnboardingSteps'


// Static option sets — single source of truth for both the dropdown
// <SelectItem>s and the Base UI `items` prop that lets <SelectValue>
// render the selected option's label (Base UI shows the raw value
// otherwise).
const PLAN_STATUS_OPTIONS = [
  { value: 'active', label: 'Active' },
  { value: 'archived', label: 'Archived' },
]

const editPlanSchema = z.object({
  // Trimmed first: the server keeps the old name when it gets a blank one,
  // so "   " saved as "Plan updated" with nothing changed.
  name: z.string().trim().min(1, 'Name is required'),
})
type EditPlanData = z.infer<typeof editPlanSchema>

export default function PlanDetailPage() {
  const { id } = useParams<{ id: string }>()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [showEdit, setShowEdit] = useState(false)
  // The setup list: once a plan has a usage price, a customer is next.
  const { stepLeft } = useOnboardingSteps()

  const { data: plan, isLoading, error: loadError, refetch } = useQuery({
    queryKey: ['plan', id],
    queryFn: () => api.getPlan(id!),
    enabled: !!id,
  })

  const { data: meters } = useQuery({
    queryKey: ['meters'],
    queryFn: () => api.listMeters(),
    select: (res) => res.data,
  })

  const { data: subsPage } = useQuery({
    queryKey: ['plan-subscriptions', id],
    // The plan's active subscriptions, filtered by the server: in one list
    // with canceled ones, newer canceled ones would push an active one off the
    // page. The server returns at most 100; `total` is the real count.
    queryFn: () => api.listSubscriptions(`plan_id=${encodeURIComponent(id!)}&status=active&limit=100`),
    enabled: !!id,
  })
  const subsData = subsPage?.data

  // ids= of the subscribers actually shown — the old bare 50-row page
  // rendered raw customer ids for anyone past the 50th (P11).
  const planSubCustomerIds = useMemo(
    () => Array.from(new Set((Array.isArray(subsData) ? subsData : []).map(s => s.customer_id).filter(Boolean))),
    [subsData],
  )
  const { data: customersData } = useQuery({
    queryKey: ['customers-map', planSubCustomerIds],
    queryFn: () =>
      api.listCustomers(
        planSubCustomerIds.length > 0
          ? `ids=${planSubCustomerIds.join(',')}&limit=${planSubCustomerIds.length}`
          : '',
      ),
    enabled: planSubCustomerIds.length > 0,
  })
  const customerMap = useMemo(() => {
    const map: Record<string, Customer> = {}
    ;(customersData?.data ?? []).forEach(c => { map[c.id] = c })
    return map
  }, [customersData])

  const subscriptions = Array.isArray(subsData) ? subsData : []
  const subsTotal = subsPage?.total ?? subscriptions.length
  const allMeters = Array.isArray(meters) ? meters : []

  const loading = isLoading

  usePageTitle(plan?.name)

  if (loading) {
    return <DetailSkeleton to="/pricing" parentLabel="Plans" />
  }

  // A failed refresh after a load keeps the page (StaleNotice below);
  // only a page that never loaded becomes the error screen.
  if (loadError && !plan) {
    return <LoadError what="this plan" error={loadError} onRetry={() => refetch()} className="py-16" />
  }

  if (!plan) {
    return <p className="text-sm text-muted-foreground py-16 text-center">Plan not found</p>
  }

  return (
    <>
      <DetailBreadcrumb to="/pricing" parentLabel="Plans" currentLabel={plan.name} />
      {loadError && <StaleNotice what="this plan" onRetry={() => refetch()} />}

      {/* Header */}
      <div className="flex flex-wrap items-start justify-between gap-x-4 gap-y-3 mb-6">
        <div className="min-w-0">
          <h1 className="text-2xl font-semibold text-foreground">{plan.name}</h1>
          <div className="flex flex-wrap items-center gap-2 mt-1">
            <span className="text-xs text-muted-foreground font-mono bg-muted px-2 py-0.5 rounded">{plan.id}</span>
            <CopyButton text={plan.id} />
            <span className="text-xs text-muted-foreground font-mono bg-muted px-2 py-0.5 rounded">{plan.code}</span>
            <span className="text-xs text-muted-foreground">Created {formatDateTime(plan.created_at)}</span>
          </div>
        </div>
        <div className="flex flex-wrap items-center gap-3">
          <StatusBadge status={genericStatus(plan.status)} />
          <Button variant="outline" size="sm" onClick={() => setShowEdit(true)}>
            <Pencil size={14} className="mr-1.5" />
            Edit
          </Button>
        </div>
      </div>

      {/* Key metrics. The plan's settings once each: the Properties card
          below them repeated currency, status, code and ID, and
          pushed the prices down (L-08). */}
      <Card>
        <CardContent className="p-0">
          <div className="grid grid-cols-2 divide-border md:flex md:divide-x">
            <div className="min-w-0 px-6 py-4 md:flex-1">
              <p className="text-sm text-muted-foreground">Currency</p>
              <p className="text-lg font-semibold text-foreground mt-1">{plan.currency.toUpperCase()}</p>
            </div>
            <div className="min-w-0 px-6 py-4 md:flex-1">
              <p className="text-sm text-muted-foreground">Active subscriptions</p>
              <p className="text-lg font-semibold text-foreground mt-1">{subsPage ? subsTotal : '…'}</p>
            </div>
          </div>
        </CardContent>
      </Card>

      <NewCustomersCard plan={plan} />

      <PlanPricesCard plan={plan} meters={allMeters} />
      {plan.prices.length > 0 && stepLeft('subscription') && (
        <NextStep to="/customers" className="mt-3">add a customer</NextStep>
      )}

      {/* Subscriptions */}
      <Card className="mt-6">
        <CardHeader>
          <div className="flex items-center justify-between">
            {/* No count until the list arrives: "(0)" read as "none" (W-17). */}
            <CardTitle className="text-sm">Active subscriptions{subsPage ? ` (${subsTotal})` : ''}</CardTitle>
            {subscriptions.length > 0 && (
              <Link to="/subscriptions" className="text-sm text-muted-foreground hover:text-foreground transition-colors">
                View all
              </Link>
            )}
          </div>
        </CardHeader>
        <CardContent className="p-0">
          {subscriptions.length > 0 ? (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Name</TableHead>
                  <TableHead>Customer</TableHead>
                  <TableHead>Status</TableHead>
                  <TableHead>Current period</TableHead>
                  <TableHead>Created</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {subscriptions.map(sub => (
                  <TableRow
                    key={sub.id}
                    className="cursor-pointer hover:bg-muted/50 transition-colors"
                    onClick={(e) => {
                      const target = e.target as HTMLElement
                      if (target.closest('button, a, input, select')) return
                      navigate(`/subscriptions/${sub.id}`)
                    }}
                  >
                    <TableCell>
                      <span className="inline-flex items-center gap-2">
                        <Link to={`/subscriptions/${sub.id}`} className="text-sm font-medium text-foreground hover:text-primary transition-colors">
                          {sub.display_name}
                        </Link>
                      </span>
                      <p className="text-xs text-muted-foreground font-mono">{sub.code}</p>
                    </TableCell>
                    <TableCell>
                      <Link to={`/customers/${sub.customer_id}`} className="text-sm text-primary hover:underline">
                        {customerMap?.[sub.customer_id]?.display_name || sub.customer_id.slice(0, 8) + '...'}
                      </Link>
                    </TableCell>
                    <TableCell>
                      <StatusBadge status={subscriptionStatus(sub)} />
                    </TableCell>
                    <TableCell className="text-sm text-muted-foreground">
                      {sub.current_billing_period_display || '\u2014'}
                    </TableCell>
                    <TableCell className="text-sm text-muted-foreground">{formatDate(sub.created_at)}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          ) : subsPage ? (
            <p className="text-sm text-muted-foreground text-center py-8">
              {plan.used ? 'No subscription is on this plan now.' : 'No subscriptions are using this plan yet'}
            </p>
          ) : (
            <p className="text-sm text-muted-foreground text-center py-8">Loading…</p>
          )}
          {subsTotal > subscriptions.length && (
            <p className="px-6 py-2 text-xs text-muted-foreground border-t border-border">Showing the first {subscriptions.length} of {subsTotal}.</p>
          )}
        </CardContent>
      </Card>

      {/* Edit Plan Dialog */}
      {showEdit && (
        <EditPlanDialog
          plan={plan}
          onClose={() => setShowEdit(false)}
          onSaved={() => {
            setShowEdit(false)
            queryClient.invalidateQueries({ queryKey: ['plan', id] })
            queryClient.invalidateQueries({ queryKey: ['plans'] })
            toast.success('Plan updated')
          }}
        />
      )}
    </>
  )
}

// Whether new customers start on this plan, with the one write that moves
// that role. Taking it from another plan names that plan first.
function NewCustomersCard({ plan }: { plan: PlanDetail }) {
  const queryClient = useQueryClient()
  const { data: plans } = useQuery({ queryKey: ['plans'], queryFn: api.listPlans })
  const other = plans?.data.find(p => p.default_for_new_customers && p.id !== plan.id)
  const [confirming, setConfirming] = useState(false)
  const [saving, setSaving] = useState(false)

  const save = async (on: boolean) => {
    setSaving(true)
    try {
      await api.updatePlan(plan.id, { default_for_new_customers: on })
      // Every plan page: the plan that lost the role has its own.
      queryClient.invalidateQueries({ queryKey: ['plan'] })
      queryClient.invalidateQueries({ queryKey: ['plans'] })
      toast.success(on ? `New customers now start on ${plan.name}` : 'New customers now start with no plan')
    } catch (err) {
      showApiError(err, 'Failed to update plan')
    } finally {
      setSaving(false)
      setConfirming(false)
    }
  }

  // The card needs the plan list to name the plan that has the role.
  if (!plans) return null

  let line: string
  if (plan.default_for_new_customers) line = 'New customers start on this plan.'
  else if (other) line = `New customers start on ${other.name}.`
  else line = 'No plan is set for new customers: they start with no plan.'

  return (
    <Card className="mt-6">
      <CardContent className="flex flex-wrap items-center justify-between gap-3 py-4">
        <p className="text-sm text-foreground">{line}</p>
        {plan.default_for_new_customers ? (
          <Button variant="outline" size="sm" disabled={saving} onClick={() => save(false)}>
            Stop giving new customers this plan
          </Button>
        ) : plan.status === 'active' && (
          <Button variant="outline" size="sm" disabled={saving} onClick={() => (other ? setConfirming(true) : save(true))}>
            Give new customers this plan
          </Button>
        )}
      </CardContent>
      {confirming && other && (
        <AlertDialog open onOpenChange={(open) => { if (!open) setConfirming(false) }}>
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>Give new customers {plan.name}?</AlertDialogTitle>
              <AlertDialogDescription>
                New customers will start on {plan.name} instead of {other.name}. Customers already on {other.name} stay on it.
              </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel>Cancel</AlertDialogCancel>
              <AlertDialogAction onClick={() => save(true)} disabled={saving}>
                {saving ? 'Saving…' : `Give new customers ${plan.name}`}
              </AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>
      )}
    </Card>
  )
}

function EditPlanDialog({ plan, onClose, onSaved }: {
  plan: PlanDetail; onClose: () => void; onSaved: () => void
}) {
  const [status, setStatus] = useState(plan.status)

  const form = useForm<EditPlanData>({
    resolver: zodResolver(editPlanSchema),
    defaultValues: { name: plan.name },
  })
  const { register, handleSubmit, watch, formState: { errors, isSubmitting } } = form

  const name = watch('name')
  const hasChanges = name !== plan.name || status !== plan.status
  // The server refuses to archive the plan new customers start on.
  const archivingDefault = plan.default_for_new_customers && status === 'archived'

  const onSubmit = handleSubmit(async (data) => {
    try {
      await api.updatePlan(plan.id, { name: data.name, status })
      onSaved()
    } catch (err) {
      applyApiError(form, err, ['name'], { toastTitle: 'Failed to update plan' })
    }
  })

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Edit plan</DialogTitle>
        </DialogHeader>
        <form onSubmit={onSubmit} noValidate className="space-y-4">
          <div className="bg-muted rounded-lg px-4 py-3">
            <p className="text-xs text-muted-foreground">Code</p>
            <p className="text-sm text-foreground font-mono mt-0.5">{plan.code}</p>
          </div>

          <div className="space-y-2">
            <Label htmlFor="name">Plan Name</Label>
            <Input id="name" maxLength={255} {...register('name')} />
            {errors.name && <p className="text-xs text-destructive">{errors.name.message}</p>}
          </div>

          <div className="space-y-2">
            <Label>Status</Label>
            <Select items={PLAN_STATUS_OPTIONS} value={status} onValueChange={(v) => setStatus(v ?? '')}>
              <SelectTrigger className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {PLAN_STATUS_OPTIONS.map(o => (
                  <SelectItem key={o.value} value={o.value}>{o.label}</SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground mt-1">Archived plans keep billing their existing subscriptions but can't be picked for new ones.</p>
            {archivingDefault && (
              <p className="text-xs text-destructive">New customers start on this plan. Give another plan that role before you archive this one.</p>
            )}
          </div>

          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" disabled={isSubmitting || !hasChanges || archivingDefault}>
              {isSubmitting ? (
                <><Loader2 size={14} className="animate-spin mr-2" />Saving...</>
              ) : hasChanges ? 'Save' : 'No changes'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
