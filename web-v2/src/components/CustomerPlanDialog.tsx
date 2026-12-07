import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Loader2 } from 'lucide-react'
import { toast } from 'sonner'

import { api, type Customer, type Plan } from '@/lib/api'
import { moveCustomerPlan } from '@/lib/gen/queries.gen'
import type { CustomerPlanChange } from '@/lib/gen/schemas/customerPlanChange'
import { showApiError } from '@/lib/formErrors'

import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'

interface Props {
  open: boolean
  onOpenChange: (open: boolean) => void
  customer: Customer
  // The active plans; the customer's own is left out of the picker.
  plans: Plan[]
  // The plan the customer is on, undefined when they have none.
  current?: { id?: string; name: string }
  onChanged: (change: CustomerPlanChange) => void
}

// CustomerPlanDialog puts a customer on a plan, or moves them to another
// one (POST /v1/customers/{id}/plan). A move bills the old plan's usage so
// far on a final invoice first. A resend after a lost answer finds the
// customer on the plan and changes nothing, so it needs no Idempotency-Key.
//
// The route moves whatever plan the customer is on, so the dialog first
// reads it again: when it is not the plan the dialog named, it sends
// nothing, warns, and refreshes the page's read.
export function CustomerPlanDialog({ open, onOpenChange, customer, plans, current, onChanged }: Props) {
  // The plan picked; cleared when the dialog closes, so it opens empty.
  const [planId, setPlanId] = useState('')
  const close = (next: boolean) => {
    if (!next) setPlanId('')
    onOpenChange(next)
  }

  const queryClient = useQueryClient()
  const choices = plans.filter(p => p.id !== current?.id)
  const mutation = useMutation({
    mutationFn: async () => {
      const active = await api.listSubscriptions(`customer_id=${encodeURIComponent(customer.id)}&status=active&limit=1`)
      if (active.data[0]?.plan_id !== current?.id) return null
      return moveCustomerPlan(customer.id, { plan_id: planId })
    },
    onSuccess: (change) => {
      if (!change) {
        toast.warning("This customer's plan changed since the page loaded", { description: 'Check it, then try again.' })
        void queryClient.invalidateQueries({ queryKey: ['customer-subs-upcoming', customer.id] })
        return
      }
      setPlanId('')
      onChanged(change)
    },
    onError: (err) => showApiError(err, current ? "Couldn't move the customer" : "Couldn't put the customer on the plan"),
  })
  const action = current ? 'Move' : 'Put on a plan'

  return (
    <Dialog open={open} onOpenChange={close}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{current ? 'Move to another plan' : 'Put on a plan'}</DialogTitle>
          <DialogDescription>
            {current
              ? `${customer.display_name} leaves ${current.name} now, and its usage so far is billed on a final invoice at its prices, paid from credit. The new plan bills usage from now, and a meter only it prices from the start of today.`
              : `${customer.display_name} starts on the plan now. It bills their usage from the start of today, or from when a plan of theirs ended today.`}
          </DialogDescription>
        </DialogHeader>
        <form
          className="space-y-5"
          onSubmit={(e) => {
            e.preventDefault()
            if (planId) mutation.mutate()
          }}
        >
          <div className="space-y-2">
            <Label htmlFor="customer-plan">Plan</Label>
            <select
              id="customer-plan"
              value={planId}
              disabled={mutation.isPending}
              onChange={(e) => setPlanId(e.target.value)}
              className="flex h-9 w-full rounded-md border border-input bg-transparent px-3 py-1 text-sm shadow-xs transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
            >
              <option value="">{choices.length ? 'Select plan...' : 'No other active plan'}</option>
              {choices.map(p => (
                <option key={p.id} value={p.id}>{p.name}</option>
              ))}
            </select>
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => close(false)}>
              Cancel
            </Button>
            <Button type="submit" disabled={!planId || mutation.isPending}>
              {mutation.isPending && <Loader2 size={14} className="animate-spin mr-2" />}
              {action}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
