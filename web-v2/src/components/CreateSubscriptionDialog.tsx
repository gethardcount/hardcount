import { useEffect, useState } from 'react'
import { useForm, useFieldArray, useWatch } from 'react-hook-form'
import { zodResolver } from '@hookform/resolvers/zod'
import { z } from 'zod'
import { useMutation } from '@tanstack/react-query'
import { Loader2, Plus, Trash2 } from 'lucide-react'

import { listAll, type Customer, type Plan } from '@/lib/api'
import { createSubscription, getCustomer, listCustomerPaymentMethods } from '@/lib/gen/queries.gen'
import type { Subscription } from '@/lib/gen/schemas/subscription'
import { applyApiError } from '@/lib/formErrors'
import { hasUsableCard } from '@/lib/paymentReadiness'
import { billingCycleChoice } from '@/lib/subscriptionCopy'
import { afterAnswer, alreadyOnPlanSentence, attemptHeld, chooseSubscriptionCode, HELD_ATTEMPT_LINE, isTakenCodeError, newSubscriptionNames, type PressState } from '@/lib/subscriptionCode'
import { toast } from 'sonner'

import { CustomerCombobox } from '@/components/CustomerCombobox'
import { Button } from '@/components/ui/button'
import { Separator } from '@/components/ui/separator'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  Form,
  FormControl,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
} from '@/components/ui/form'

// AlreadyOnPlan is the refusal before the create: the customer has a
// subscription on this plan that is not canceled.
class AlreadyOnPlan extends Error {}

// One create-subscription form for every entry point, with the parent ID
// pre-filled. It asks for the customer, the plans and the billing cycle;
// the name and code are made at submit (lib/subscriptionCode).
const schema = z.object({
  customer_id: z.string().min(1, 'Customer is required'),
  items: z.array(z.object({
    plan_id: z.string().min(1, 'Plan is required'),
  })).min(1, 'At least one item is required').refine(
    (items) => new Set(items.map(i => i.plan_id)).size === items.length,
    { message: 'Each plan can only appear once per subscription' },
  ),
  billing_time: z.enum(['calendar', 'anniversary']),
})

type FormData = z.infer<typeof schema>

function emptyDefaults(customerId: string): FormData {
  return {
    customer_id: customerId,
    items: [{ plan_id: '' }],
    billing_time: 'calendar',
  }
}

interface Props {
  open: boolean
  onOpenChange: (open: boolean) => void
  plans: Plan[]
  // When set, the customer picker is hidden and customer_id is locked
  // to this customer (CustomerDetail entry point). When unset, the
  // dialog renders its own server-searched picker.
  lockedCustomer?: Customer
  onCreated: (sub: Subscription) => void
}

export function CreateSubscriptionDialog({
  open,
  onOpenChange,
  plans,
  lockedCustomer,
  onCreated,
}: Props) {
  const form = useForm<FormData>({
    resolver: zodResolver(schema),
    defaultValues: emptyDefaults(lockedCustomer?.id ?? ''),
  })
  const itemsArray = useFieldArray({ control: form.control, name: 'items' })

  // Reset on close so the next open starts clean. Also re-sync the
  // locked customer in case the parent mounts before its customer
  // query resolves.
  useEffect(() => {
    if (!open) form.reset(emptyDefaults(lockedCustomer?.id ?? ''))
    else if (lockedCustomer) form.setValue('customer_id', lockedCustomer.id)
  }, [open, lockedCustomer, form])

  // One code and one Idempotency-Key per opening (lib/subscriptionCode). An
  // answer that could not be read keeps the attempt, so the next press
  // replays it; closing the dialog drops it. onPlan is the sentence for a
  // customer already on the plan.
  const fresh: PressState = { attempt: null, blocked: false }
  const [press, setPress] = useState<PressState>(fresh)
  const [onPlan, setOnPlan] = useState('')
  const close = (next: boolean) => {
    if (!next) { setPress(fresh); setOnPlan('') }
    onOpenChange(next)
  }

  // The subscription takes the first plan's name. Its code comes from the
  // customer's external ID and that plan's code: every subscription whose
  // code contains it is read first, all pages, and a customer already on the
  // plan is not put on it again.
  const mutation = useMutation({
    mutationFn: async (data: FormData) => {
      let attempt = press.attempt
      if (!attempt) {
        const plan = plans.find(p => p.id === data.items[0].plan_id)
        if (!plan) throw new Error('Choose a plan from the list.')
        const customer = lockedCustomer ?? await getCustomer(data.customer_id)
        const names = newSubscriptionNames(customer, plan)
        const sentence = alreadyOnPlanSentence(customer.display_name, plan.name)
        setOnPlan(sentence)
        const holders = await listAll<{ code: string; customer_id: string; status: string }>('/subscriptions', { search: names.code })
        const choice = chooseSubscriptionCode(names.code, holders.data, data.customer_id)
        if (choice.kind === 'already_on_plan') throw new AlreadyOnPlan(sentence)
        attempt = {
          key: crypto.randomUUID(),
          body: {
            code: choice.code,
            display_name: names.display_name,
            customer_id: data.customer_id,
            items: data.items.map(it => ({ plan_id: it.plan_id })),
            billing_time: data.billing_time,
          },
        }
        setPress({ attempt, blocked: false })
      }
      return createSubscription(attempt.body, { headers: { 'Idempotency-Key': attempt.key } })
    },
    onSuccess: (created) => {
      setPress(fresh)
      onCreated(created)
      // No card on file: warn, and never block the create. Without a card
      // no invoice is collected automatically.
      void listCustomerPaymentMethods(created.customer_id)
        .then(res => {
          if (!hasUsableCard(res.data ?? [])) {
            toast.warning('No payment method on file', {
              description: "This customer's invoices can't be collected automatically. Add a card to turn on automatic billing.",
            })
          }
        })
        .catch(() => { /* best-effort nudge — never block on the check */ })
    },
    // Already on the plan, read before the create or as its 409 on the code:
    // said plainly, and after the 409 nothing is created until the dialog
    // reopens. Every other answer is shown as the server gives it.
    onError: (err) => {
      setPress(prev => afterAnswer(prev, err))
      if (err instanceof AlreadyOnPlan || isTakenCodeError(err)) {
        form.setError('root', { type: 'server', message: err instanceof AlreadyOnPlan ? err.message : onPlan })
        return
      }
      applyApiError(form, err, ['customer_id', 'items', 'billing_time'])
    },
  })

  const held = attemptHeld(press, mutation.isPending)

  // The billing cycle's words follow the first plan's interval.
  const firstPlanId = useWatch({ control: form.control, name: 'items.0.plan_id' })
  const cycle = billingCycleChoice(plans.find(p => p.id === firstPlanId)?.billing_interval)

  const onSubmit = form.handleSubmit((data) => mutation.mutate(data))

  return (
    <Dialog open={open} onOpenChange={close}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Put on a plan</DialogTitle>
          <DialogDescription>
            Put a customer on a plan. It starts now and takes the plan&apos;s name.
          </DialogDescription>
        </DialogHeader>
        <Form {...form}>
          <form onSubmit={onSubmit} noValidate className="space-y-5">
            {/* The fields are disabled while a try runs, and while a try with
                a lost answer is held: a press resends that try, not what the
                fields show. */}
            <fieldset disabled={held || mutation.isPending} className="space-y-5">
              {!lockedCustomer && (
                <FormField
                  control={form.control}
                  name="customer_id"
                  render={({ field }) => (
                    <FormItem>
                      <FormLabel>Customer</FormLabel>
                      <FormControl>
                        {/* Server-searched picker (P11): the old native select
                            rendered from the page's display-ref customer list —
                            customers with no existing subscription (or past the
                            50-row page) were absent, so their FIRST subscription
                            was uncreatable from the dashboard. */}
                        <CustomerCombobox
                          value={field.value}
                          onChange={field.onChange}
                          placeholder="Search customers..."
                        />
                      </FormControl>
                      <FormMessage />
                    </FormItem>
                  )}
                />
              )}

              {/* Items — dynamic array. Backend rejects duplicate plan_ids
                  so we mirror that in zod. */}
              <div className="space-y-2">
                <div className="flex items-center justify-between">
                  <FormLabel>Plans</FormLabel>
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => itemsArray.append({ plan_id: '' })}
                  >
                    <Plus size={14} className="mr-1.5" />
                    Add item
                  </Button>
                </div>
                <div className="space-y-2">
                  {itemsArray.fields.map((field, idx) => (
                    <div key={field.id} className="flex items-start gap-2">
                      <FormField
                        control={form.control}
                        name={`items.${idx}.plan_id`}
                        render={({ field }) => (
                          <FormItem className="flex-1">
                            <FormControl>
                              <select
                                aria-label="Plan"
                                value={field.value}
                                onChange={field.onChange}
                                className="flex h-9 w-full rounded-md border border-input bg-transparent px-3 py-1 text-sm shadow-xs transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
                              >
                                <option value="">Select plan...</option>
                                {plans.map(p => (
                                  <option key={p.id} value={p.id}>{p.name}</option>
                                ))}
                              </select>
                            </FormControl>
                            <FormMessage />
                          </FormItem>
                        )}
                      />
                      {itemsArray.fields.length <= 1 ? (
                        <Tooltip>
                          <TooltipTrigger render={<span className="inline-block cursor-not-allowed" />}>
                            <Button
                              type="button"
                              size="sm"
                              variant="ghost"
                              className="h-9 px-2 text-muted-foreground hover:text-destructive"
                              disabled
                            >
                              <Trash2 size={14} />
                            </Button>
                          </TooltipTrigger>
                          <TooltipContent>A subscription requires at least one item.</TooltipContent>
                        </Tooltip>
                      ) : (
                        <Tooltip>
                          <TooltipTrigger
                            render={
                              <Button
                                type="button"
                                size="sm"
                                variant="ghost"
                                className="h-9 px-2 text-muted-foreground hover:text-destructive"
                                onClick={() => itemsArray.remove(idx)}
                              />
                            }
                          >
                            <Trash2 size={14} />
                          </TooltipTrigger>
                          <TooltipContent>Remove</TooltipContent>
                        </Tooltip>
                      )}
                    </div>
                  ))}
                </div>
                {form.formState.errors.items?.root && (
                  <p className="text-xs text-destructive">{form.formState.errors.items.root.message}</p>
                )}
                {form.formState.errors.items?.message && (
                  <p className="text-xs text-destructive">{form.formState.errors.items.message}</p>
                )}
              </div>

              {/* Billing config */}
              <Separator />
              <div className="grid grid-cols-2 gap-4">
                {cycle.kind === 'fixed' ? (
                  <div className="space-y-2">
                    <FormLabel>Billing cycle</FormLabel>
                    <p className="text-sm text-muted-foreground">{cycle.sentence}</p>
                  </div>
                ) : (
                  <FormField
                    control={form.control}
                    name="billing_time"
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel>Billing cycle</FormLabel>
                        <FormControl>
                          <select
                            value={field.value}
                            onChange={field.onChange}
                            className="flex h-9 w-full rounded-md border border-input bg-transparent px-3 py-1 text-sm shadow-xs transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
                          >
                            {cycle.options.map(o => <option key={o.value} value={o.value}>{o.label}</option>)}
                          </select>
                        </FormControl>
                      </FormItem>
                    )}
                  />
                )}
              </div>

            </fieldset>
            {held && <p role="status" className="text-sm text-muted-foreground">{HELD_ATTEMPT_LINE}</p>}
            {form.formState.errors.root?.message && (
              <p role="alert" className="text-sm text-destructive">{form.formState.errors.root.message}</p>
            )}
            <DialogFooter>
              <Button type="button" variant="outline" onClick={() => close(false)}>
                Cancel
              </Button>
              <Button type="submit" disabled={mutation.isPending || press.blocked}>
                {mutation.isPending ? (
                  <>
                    <Loader2 size={14} className="animate-spin mr-2" />
                    Putting on the plan…
                  </>
                ) : (
                  'Put on a plan'
                )}
              </Button>
            </DialogFooter>
          </form>
        </Form>
      </DialogContent>
    </Dialog>
  )
}
