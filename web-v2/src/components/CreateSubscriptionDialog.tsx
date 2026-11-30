import { useEffect, useRef } from 'react'
import { useForm, useFieldArray } from 'react-hook-form'
import { zodResolver } from '@hookform/resolvers/zod'
import { z } from 'zod'
import { useMutation } from '@tanstack/react-query'
import { Loader2, Plus, Trash2 } from 'lucide-react'

import type { Customer, Plan } from '@/lib/api'
import { createSubscription, getCustomer, listCustomerPaymentMethods, listSubscriptions } from '@/lib/gen/queries.gen'
import type { Subscription } from '@/lib/gen/schemas/subscription'
import { applyApiError } from '@/lib/formErrors'
import { hasUsableCard } from '@/lib/paymentReadiness'
import { firstFreeCode, isTakenCodeError, newSubscriptionNames } from '@/lib/subscriptionCode'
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

  // The code the last submit sent, for the taken-code message.
  const sentCode = useRef('')

  // The subscription takes the first plan's name. Its code comes from the
  // customer's external ID and that plan's code, the next free one in the
  // account and mode: every code containing it is read first, all pages.
  const mutation = useMutation({
    mutationFn: async (data: FormData) => {
      const plan = plans.find(p => p.id === data.items[0].plan_id)
      if (!plan) throw new Error('Choose a plan from the list.')
      const customer = lockedCustomer ?? await getCustomer(data.customer_id)
      const names = newSubscriptionNames(customer, plan)
      const taken: string[] = []
      for (let total = Infinity; taken.length < total;) {
        const page = await listSubscriptions({ search: names.code, limit: 100, offset: taken.length })
        taken.push(...page.data.map(sub => sub.code))
        total = page.data.length === 0 ? taken.length : page.total
      }
      sentCode.current = firstFreeCode(names.code, taken)
      return createSubscription({
        code: sentCode.current,
        display_name: names.display_name,
        customer_id: data.customer_id,
        items: data.items.map(it => ({ plan_id: it.plan_id })),
        billing_time: data.billing_time,
      })
    },
    onSuccess: (created) => {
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
    // A code taken between the read and the create (another create at the
    // same moment) is said plainly; pressing again reads the codes again.
    // Every other refusal is shown as the server gives it.
    onError: (err) => {
      if (isTakenCodeError(err)) {
        form.setError('root', {
          type: 'server',
          message: `Another subscription took the code "${sentCode.current}" just now. Press Create subscription again to use the next free code.`,
        })
        return
      }
      applyApiError(form, err, ['customer_id', 'items', 'billing_time'])
    },
  })

  const onSubmit = form.handleSubmit((data) => mutation.mutate(data))

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Create subscription</DialogTitle>
          <DialogDescription>
            Put a customer on a plan. It starts now and takes the plan&apos;s name.
          </DialogDescription>
        </DialogHeader>
        <Form {...form}>
          <form onSubmit={onSubmit} noValidate className="space-y-5">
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
                        <option value="calendar">Calendar (month start)</option>
                        <option value="anniversary">Anniversary (sub start)</option>
                      </select>
                    </FormControl>
                  </FormItem>
                )}
              />
            </div>

            {form.formState.errors.root?.message && (
              <p role="alert" className="text-sm text-destructive">{form.formState.errors.root.message}</p>
            )}
            <DialogFooter>
              <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
                Cancel
              </Button>
              <Button type="submit" disabled={mutation.isPending}>
                {mutation.isPending ? (
                  <>
                    <Loader2 size={14} className="animate-spin mr-2" />
                    Creating...
                  </>
                ) : (
                  'Create subscription'
                )}
              </Button>
            </DialogFooter>
          </form>
        </Form>
      </DialogContent>
    </Dialog>
  )
}
