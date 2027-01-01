import { useMemo, useState, type ReactNode } from 'react'
import { invoiceLabel } from '@/lib/invoiceDocument'
import { StaleNotice } from '@/components/StaleNotice'
import { usePageTitle } from '@/hooks/usePageTitle'
import { useNowFor } from '@/hooks/useNow'
import { useTenantTimezone } from '@/hooks/useTenantTimezone'
import { useSingleFlight } from '@/hooks/useSingleFlight'
import { useNavigate, useParams, Link } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { authApi } from '@/lib/auth'
import { useAuth } from '@/contexts/AuthContext'
import { sendConfirm } from '@/lib/invoiceNotice'
import { dollarsToWholeCents, wholeUnits } from '@/lib/priceInput'
import { useForm, Controller } from 'react-hook-form'
import { zodResolver } from '@hookform/resolvers/zod'
import { z } from 'zod'
import { toast } from 'sonner'
import { api, ApiError, amountsByCurrencyText, formatCents, formatDate, formatDateTime, getCurrencySymbol, type Customer, type BillingProfile, type Invoice, type Subscription, type CustomerPaymentMethod } from '@/lib/api'
import { applyApiError, showApiError } from '@/lib/formErrors'
import { emailStepAfterFinalize, isEmailNotConfigured, newInvoiceOutcome, type NewInvoiceResult } from '@/lib/actionOutcomes'
import { showOutcome } from '@/lib/outcomeToast'
import { billingProfileCard, profileOrAbsent } from '@/lib/billingProfileLoad'
import { startOfDayInTZ } from '@/lib/dates'
import { MarginCard } from '@/components/MarginCard'
import { SendSetupLinkDialog } from '@/components/SendSetupLinkDialog'
import { CostDashboard } from '@/components/CostDashboard'
import { Callout } from '@/components/Callout'
import { CustomerPlanDialog } from '@/components/CustomerPlanDialog'
import { TypedConfirmDialog } from '@/components/TypedConfirmDialog'
import { endCustomerPlan } from '@/lib/gen/queries.gen'
import { methodDetail, methodLabel, removeMethodSentence, unchargeableNotice } from '@/lib/paymentMethodCopy'
import { invalidateMoneySurfaces } from '@/lib/invalidateMoney'
import { NO_ANSWER_TITLE, outcomeUnknown, firstTryUnanswered } from '@/lib/errorCopy'
import { useCustomerCurrency, useCustomerSubscriptions } from '@/hooks/useCustomerCurrency'
import { useTenantSettings } from '@/hooks/useTenantSettings'
import { paymentTermOptions } from '@/lib/paymentTerms'
import { invoiceCurrencyPin, type CustomerCurrency } from '@/lib/customerCurrency'
import { invoiceCreditNote } from '@/lib/customerCredits'
import { CustomerCreditStat } from '@/components/customer/CustomerCreditStat'
import { CustomerCreditsSection } from '@/components/customer/CustomerCreditsSection'
import { genericStatus, invoiceStatus, sentEmailStatus, subscriptionStatus } from '@/lib/statusLabels'
import { StatusBadge } from '@/components/StatusBadge'

import { Button } from '@/components/ui/button'
import { LoadError } from '@/components/LoadError'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Separator } from '@/components/ui/separator'
import {
  Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import {
  Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
} from '@/components/ui/select'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent,
  AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle, AlertDialogTrigger,
} from '@/components/ui/alert-dialog'

import { Loader2, Pencil, CreditCard, Archive, Wand2, FilePlus2, Plus, Trash2, ChevronDown, ChevronRight, History, Wallet } from 'lucide-react'
import { Textarea } from '@/components/ui/textarea'
import { CopyButton } from '@/components/CopyButton'
import { DetailRow } from '@/components/DetailRow'
import { Checkbox } from '@/components/ui/checkbox'
import { DetailBreadcrumb } from '@/components/DetailBreadcrumb'
import { DetailSkeleton } from '@/components/ui/DetailSkeleton'
import { Combobox } from '@/components/Combobox'
import {
  COUNTRIES,
  COUNTRY_NAME,
  CURRENCIES as GEO_CURRENCIES,
  statesForCountry,
  stateLabelForCountry,
  postalPlaceholderForCountry,
} from '@/lib/geo'
import { TAX_ID_HINTS, taxIdTypeOptions } from '@/lib/taxIdTypes'
import { ScrollPane } from '@/components/ui/scroll-pane'
import { stripeKeyState } from '@/lib/stripeVerify'


const editCustomerSchema = z.object({
  display_name: z.string().min(1, 'Display name is required'),
  email: z.string().email('Invalid email address').or(z.literal('')),
  // One field in the form, with commas. The server checks each address, removes
  // duplicates and allows at most 10 (ADR-082).
  additional_emails: z.string(),
  stop_when_credit_runs_out: z.boolean(),
})
type EditCustomerData = z.infer<typeof editCustomerSchema>

// splitEmails turns the text with commas into the list for the API.
function splitEmails(value: string): string[] {
  return value.split(',').map(s => s.trim()).filter(Boolean)
}

const billingProfileSchema = z.object({
  legal_name: z.string(),
  phone: z.string().regex(/^[+\d\s()-]{7,20}$/, 'Invalid phone number').or(z.literal('')),
  address_line1: z.string(), address_line2: z.string(),
  city: z.string(), state: z.string(), postal_code: z.string(),
  country: z.string(), currency: z.string(),
  tax_status: z.enum(['standard', 'exempt', 'reverse_charge']),
  tax_exempt_reason: z.string().max(500, 'Must be at most 500 characters'),
  tax_id: z.string(), tax_id_type: z.string(),
}).refine(
  d => d.tax_status !== 'exempt' || d.tax_exempt_reason.trim().length > 0,
  { message: 'Exempt reason is required when tax status is Exempt', path: ['tax_exempt_reason'] }
)
type BillingProfileData = z.infer<typeof billingProfileSchema>

// sentEmailLabel names a kind of email in the "Sent emails" section. Use short
// words that people in finance and support know, and not the code.
function sentEmailLabel(emailType: string): string {
  switch (emailType) {
    case 'invoice': return 'Invoice'
    case 'payment_receipt': return 'Payment receipt'
    case 'payment_failed': return 'Payment failed'
    case 'payment_setup_request': return 'Payment method requested'
    case 'dunning_warning': return 'Payment retry — action required'
    case 'dunning_escalation': return 'Retries exhausted'
    case 'credit_note': return 'Credit note'
    case 'topup_offer': return 'Top-up link'
    default: return emailType
  }
}

// subMeta returns the date in a plan's row: when it renews or when it was
// canceled.
function subMeta(sub: Subscription): string {
  if (sub.status === 'active' && sub.current_billing_period_end) {
    return `Renews ${formatDate(sub.current_billing_period_end)}`
  }
  if (sub.status === 'canceled' && sub.canceled_at) {
    return `Ended ${formatDate(sub.canceled_at)}`
  }
  return ''
}

export default function CustomerDetailPage() {
  const { id } = useParams<{ id: string }>()
  const queryClient = useQueryClient()
  const navigate = useNavigate()

  const [showEditCustomer, setShowEditCustomer] = useState(false)
  const [showEditBilling, setShowEditBilling] = useState(false)
  const [showPlanDialog, setShowPlanDialog] = useState(false)
  const [showEndPlan, setShowEndPlan] = useState(false)
  const [showNewInvoice, setShowNewInvoice] = useState(false)
  // "Sent emails" shows the newest 5, and "Show all" opens a list that scrolls.
  // A customer with many emails would otherwise make the page very long.
  const [sentEmailsExpanded, setSentEmailsExpanded] = useState(false)
  const { data: customer, isLoading, error: loadError, refetch } = useQuery({
    queryKey: ['customer', id],
    queryFn: () => api.getCustomer(id!),
    enabled: !!id,
  })

  // The current time, for Past due on the recent invoices.
  const invoiceNow = useNowFor(customer)

  const { data: overview, error: overviewError, refetch: refetchOverview } = useQuery({
    queryKey: ['customer-overview', id],
    queryFn: () => api.customerOverview(id!),
    enabled: !!id,
  })
  // If a later load fails, keep the figures. If the first one fails, do not say
  // "No invoices" or that nothing is owed.
  const overviewFailed = !!overviewError && !overview

  const outstandingAmounts = amountsByCurrencyText(overview?.outstanding_balance?.by_currency ?? [])

  // Only a 404 means that there is no profile. After any other error do not
  // offer Set Up, because saving its empty form would replace a profile that
  // exists.
  const { data: billingProfile, isError: billingProfileError, refetch: refetchBillingProfile } = useQuery({
    queryKey: ['customer-billing-profile', id],
    queryFn: () => profileOrAbsent(
      () => api.getBillingProfile(id!),
      err => err instanceof ApiError && err.status === 404,
    ),
    enabled: !!id,
  })
  const profileCard = billingProfileCard({ data: billingProfile, isError: billingProfileError })

  // The currency for every figure that has none of its own. It comes from the
  // billing profile, then the plan, then the newest invoice, then the account's
  // default, in the order that the server uses for an invoice
  // (lib/customerCurrency). Credit does not need it, because each entry has its
  // own (ADR-129).
  //
  // Undefined while it loads or if it cannot be loaded. The figures then show
  // "—" and New invoice is disabled, because a guess could be wrong.
  const customerCurrency = useCustomerCurrency(id).currency
  const creditCurrency = customerCurrency?.currency

  const { data: metersData } = useQuery({
    queryKey: ['meters'],
    queryFn: () => api.listMeters(),
  })

  const meterMap: Record<string, { name: string; unit: string }> = {}
  metersData?.data?.forEach(m => { meterMap[m.id] = { name: m.name, unit: m.unit }; meterMap[m.event_name] = { name: m.name, unit: m.unit } })

  // useCustomerCurrency reads the same list, so a change of plan updates both.
  const { data: plans } = useQuery({
    queryKey: ['plans'],
    queryFn: () => api.listPlans(),
    select: r => r.data.filter(p => p.status === 'active'),
  })

  // The Plan card shows the customer's plan, and the plans before it behind a
  // button. A customer has at most one active subscription. The server sends
  // the ended ones with the newest first, at most 100, and total is how many
  // there are.
  const activeRead = useCustomerSubscriptions(id, 'active')
  const canceledRead = useCustomerSubscriptions(id, 'canceled')
  const activeSubs = activeRead.data?.data ?? []
  const activeSub = activeSubs[0]
  // The name of the plan. An archived plan is not in this list, so use the name
  // of the subscription.
  const planName = (sub: Subscription) => plans?.find(p => p.id === sub.plan_id)?.name ?? sub.display_name
  // A row opens the page of its plan. A subscription from an older release may
  // have no plan, and then opens nothing.
  const planRow = (sub: Subscription, className: string, children: ReactNode) => sub.plan_id
    ? <Link key={sub.id} to={`/plans/${sub.plan_id}`} className={className}>{children}</Link>
    : <div key={sub.id} className={className}>{children}</div>
  const currentPlan = activeSub && { id: activeSub.plan_id, name: planName(activeSub) }
  const failure = activeSub?.billing_failure
  const canceledSubs = canceledRead.data?.data ?? []
  const canceledTotal = canceledRead.data?.total ?? canceledSubs.length
  const subsLoaded = !!activeRead.data && !!canceledRead.data
  const subsFailed = [activeRead, canceledRead].filter(read => read.isError && !read.data)
  const subsShown = activeSubs.length + canceledSubs.length
  const subsTotal = (activeRead.data?.total ?? activeSubs.length) + canceledTotal
  const [showTerminalSubs, setShowTerminalSubs] = useState(false)

  // The customer's cards. A card is always added on Stripe's own page, so the
  // operator never sees the number.
  const { data: paymentMethodsList, error: paymentMethodsError, refetch: refetchPMs } = useQuery({
    queryKey: ['customer-payment-methods', id],
    queryFn: () => api.listCustomerPaymentMethods(id!),
    enabled: !!id,
  })
  const paymentMethods: CustomerPaymentMethod[] = paymentMethodsList?.data ?? []
  const unchargeable = unchargeableNotice(paymentMethods)
  const chargeableCount = paymentMethods.filter(pm => pm.chargeable).length
  const [pmActionLoading, setPmActionLoading] = useState<string | null>(null)
  const [setupLinkDialogOpen, setSetupLinkDialogOpen] = useState(false)

  const handleSetPMDefault = async (pmId: string) => {
    if (!id) return
    setPmActionLoading(pmId)
    try {
      await api.setDefaultCustomerPaymentMethod(id, pmId)
      await refetchPMs()
      toast.success('Default payment method updated')
    } catch (err) {
      showApiError(err, 'Failed to update default payment method')
    } finally {
      setPmActionLoading(null)
    }
  }
  const handleDetachPM = async (pmId: string) => {
    if (!id) return
    setPmActionLoading(pmId)
    try {
      await api.detachCustomerPaymentMethod(id, pmId)
      await refetchPMs()
      toast.success('Payment method removed')
    } catch (err) {
      showApiError(err, 'Failed to remove payment method')
    } finally {
      setPmActionLoading(null)
    }
  }

  // The emails of the last 30 days. If they cannot be loaded, say so. An empty
  // list would mean that none was sent.
  const { data: sentEmailsData, error: sentEmailsError, refetch: refetchSentEmails } = useQuery({
    queryKey: ['customer-sent-emails', id],
    queryFn: () => api.listCustomerSentEmails(id!),
    enabled: !!id,
  })
  const sentEmails = sentEmailsData?.data ?? []

  const isArchived = customer?.status === 'archived'

  const invalidateAll = () => {
    queryClient.invalidateQueries({ queryKey: ['customer', id] })
    queryClient.invalidateQueries({ queryKey: ['customer-overview', id] })
    queryClient.invalidateQueries({ queryKey: ['customer-balance', id] })
    queryClient.invalidateQueries({ queryKey: ['customer-billing-profile', id] })
    queryClient.invalidateQueries({ queryKey: ['customer-subs-upcoming', id] })
    queryClient.invalidateQueries({ queryKey: ['customer-usage', id] })
    queryClient.invalidateQueries({ queryKey: ['customer-payment-methods', id] })
    queryClient.invalidateQueries({ queryKey: ['customers'] })
    // An action here can bill and use credit, so load every figure with a
    // balance again, also on other pages.
    invalidateMoneySurfaces(queryClient, { customerId: id })
  }

  // A change of plan, archiving and restoring also change the lists of
  // subscriptions, the plan pages, and the count on Home of customers without a
  // plan.
  const invalidatePlanLists = () => {
    for (const key of ['subscriptions', 'subscription', 'plan-subscriptions', 'plan', 'home-attention']) {
      queryClient.invalidateQueries({ queryKey: [key] })
    }
  }

  // endPlan ends the customer's plan now and bills the usage so far on a last
  // invoice (DELETE /v1/customers/{id}/plan). The route ends whatever plan the
  // customer has. So read it again first. If it is not the one on this page,
  // send nothing and show the new one.
  const endPlan = useMutation({
    mutationFn: async () => {
      const active = await api.listSubscriptions(`customer_id=${encodeURIComponent(id!)}&status=active&limit=1`)
      if (active.data[0]?.id !== activeSub?.id) return null
      return endCustomerPlan(id!)
    },
    onSuccess: (change) => {
      setShowEndPlan(false)
      invalidateAll()
      invalidatePlanLists()
      if (!change) {
        toast.warning("This customer's plan changed since the page loaded", { description: 'Check it, then try again.' })
        return
      }
      toast.success('Plan ended', {
        description: change.final_invoice_id ? 'Its usage so far is billed on a final invoice.' : undefined,
      })
    },
    onError: (err) => showApiError(err, "Couldn't end the plan"),
  })

  const loading = isLoading
  const error = loadError instanceof Error ? loadError.message : loadError ? String(loadError) : null

  usePageTitle(customer?.display_name)

  if (loading) {
    return <DetailSkeleton to="/customers" parentLabel="Customers" />
  }

  // If a later load fails, keep the page and show StaleNotice. Show the error
  // only if the page never loaded.
  if (error && !customer) {
    return <LoadError what="this customer" error={loadError} onRetry={() => refetch()} className="py-16" />
  }

  if (!customer) {
    return <p className="text-sm text-muted-foreground py-16 text-center">Customer not found</p>
  }

  return (
    <>
      <DetailBreadcrumb to="/customers" parentLabel="Customers" currentLabel={customer.display_name} />
      {(loadError || (overviewError && overview)) && (
        <StaleNotice what="this customer" onRetry={() => { void refetch(); void refetchOverview() }} />
      )}

      {/* Header */}
      <div className="flex flex-wrap items-start justify-between gap-x-4 gap-y-3 mb-6">
        <div className="min-w-0">
          <div className="flex items-center gap-2">
            <h1 className="text-2xl font-semibold text-foreground">{customer.display_name}</h1>
          </div>
          <div className="flex items-center gap-1.5 mt-1">
            <span className="text-xs text-muted-foreground font-mono">{customer.id}</span>
            <CopyButton text={customer.id} />
          </div>
        </div>
        <div className="flex flex-wrap items-center gap-3">
          {!isArchived && (
            <Button size="sm" disabled={!customerCurrency} onClick={() => setShowNewInvoice(true)}>
              <FilePlus2 size={14} className="mr-1.5" />
              New invoice
            </Button>
          )}
          {!isArchived && (
            <Button variant="outline" size="sm" onClick={() => setShowEditCustomer(true)}>
              <Pencil size={14} className="mr-1.5" />
              Edit
            </Button>
          )}
          <Button variant="outline" size="sm"
            onClick={() => navigate(`/audit-log?resource_type=customer&resource_id=${customer.id}`)}>
            <History size={14} className="mr-1.5" />
            Audit log
          </Button>
          {customer.status === 'active' && (
            <AlertDialog>
              <AlertDialogTrigger render={<Button variant="outline" size="sm" className="text-destructive hover:text-destructive" />}>
                <Archive size={14} className="mr-1.5" />
                Archive
              </AlertDialogTrigger>
              <AlertDialogContent>
                <AlertDialogHeader>
                  <AlertDialogTitle>Archive {customer.display_name}?</AlertDialogTitle>
                  <AlertDialogDescription>
                    {/* Until the plan has loaded, say what archiving does to a
                        plan that the customer may have. */}
                    {currentPlan
                      ? `Hides the customer and ends ${currentPlan.name}: its usage so far is billed now on a final invoice, paid from credit. Unpaid invoices are still collected. Restoring the customer gives no plan back.`
                      : activeRead.isSuccess
                        ? 'Hides the customer. Unpaid invoices are still collected.'
                        : "Hides the customer and ends their plan, if they have one: its usage so far is billed now on a final invoice, paid from credit. Unpaid invoices are still collected. Restoring the customer gives no plan back."}
                  </AlertDialogDescription>
                </AlertDialogHeader>
                <AlertDialogFooter>
                  <AlertDialogCancel>Cancel</AlertDialogCancel>
                  <AlertDialogAction
                    className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
                    onClick={() => {
                      api.updateCustomer(customer.id, { status: 'archived' }).then(() => {
                        toast.success('Customer archived')
                        invalidatePlanLists()
                        // Also load the list of customers again, or this one
                        // would still be on it.
                        invalidateAll()
                      }).catch((err: Error) => showApiError(err, "Couldn't archive customer"))
                    }}
                  >
                    Archive customer
                  </AlertDialogAction>
                </AlertDialogFooter>
              </AlertDialogContent>
            </AlertDialog>
          )}
          <StatusBadge status={genericStatus(customer.status)} />
        </div>
      </div>

      {/* Archiving hides the customer, ends the plan and blocks changes. Unpaid
          invoices are still collected, so do not say that nothing happens any
          more. */}
      {isArchived && (
        <Callout
          className="mb-6"
          title="Customer archived"
          actions={
            <Button variant="outline" size="sm"
              onClick={() => {
                api.updateCustomer(customer.id, { status: 'active' }).then(() => {
                  toast.success('Customer restored')
                  invalidateAll()
                  invalidatePlanLists()
                }).catch((err: Error) => showApiError(err, "Couldn't restore customer"))
              }}>
              Restore customer
            </Button>
          }
        >
          Editing is off, but unpaid invoices are still collected; restore the customer to make changes.
        </Callout>
      )}

      {/* Key Metrics */}
      <Card>
        <CardContent className="p-0">
          <div className="flex flex-col divide-y divide-border md:flex-row md:divide-y-0 md:divide-x">
            <div className="flex-1 min-w-0 px-6 py-4">
              <p className="text-sm text-muted-foreground">Email</p>
              <p className="text-sm font-medium text-foreground mt-1 truncate" title={customer.email || undefined}>{customer.email || '—'}</p>
            </div>
            <CustomerCreditStat customerId={customer.id} zeroCurrency={creditCurrency} />
            {/* What the customer still owes on invoices. This is not the credit
                balance, which is theirs to use. It is hidden when nothing is
                owed, and opens the list of unpaid invoices. Show a figure for
                each currency, because total_cents adds different currencies
                together. */}
            {overviewFailed ? (
              <div className="flex-1 min-w-0 px-6 py-4">
                <p className="text-sm text-muted-foreground">Outstanding</p>
                <div className="flex items-center gap-2 mt-1">
                  <p className="text-sm font-medium text-foreground" title="Couldn't load the outstanding balance">—</p>
                  <Button variant="outline" size="xs" onClick={() => refetchOverview()}>Retry</Button>
                </div>
              </div>
            ) : outstandingAmounts && (
              <Link to={`/invoices?customer=${id}&status=finalized`} className="flex-1 min-w-0 px-6 py-4 hover:bg-accent/50 transition-colors">
                <p className="text-sm text-muted-foreground">Outstanding</p>
                <p className="text-sm font-medium mt-1 text-danger-foreground">
                  {outstandingAmounts}
                  <span className="text-xs text-muted-foreground ml-1.5 font-normal">
                    · {overview?.outstanding_balance?.unpaid_count} invoice{overview?.outstanding_balance?.unpaid_count === 1 ? '' : 's'}
                  </span>
                </p>
                {overview?.outstanding_balance?.credit_applied && (
                  <p className="text-xs text-muted-foreground mt-0.5">Amount due after credit applied</p>
                )}
              </Link>
            )}
            <div className="flex-1 min-w-0 px-6 py-4">
              <p className="text-sm text-muted-foreground">Plan</p>
              <p className="text-sm font-medium text-foreground mt-1">{currentPlan?.name ?? (activeRead.data ? 'None' : '…')}</p>
            </div>
            <div className="flex-1 min-w-0 px-6 py-4">
              <p className="text-sm text-muted-foreground">Created</p>
              <p className="text-sm font-medium text-foreground mt-1">{formatDateTime(customer.created_at)}</p>
            </div>
          </div>
        </CardContent>
      </Card>

      {/* On a wide screen, what the customer pays for and owes is on the left.
          The account is on the right, with the payment method first, because
          invoices that you make are charged to it. On a phone it is one column:
          the payment method, then the left column, then the rest. */}
      <div className="mt-6 grid grid-cols-1 gap-6 lg:grid-cols-3 lg:grid-rows-[auto_1fr] lg:items-start">
        <div className="min-w-0 space-y-6 lg:col-start-3 lg:row-start-1">
          {/* The customer's cards: add, remove, and choose the default. "Send
              setup link" makes a link to Stripe's page, where the customer
              enters the card. So card numbers never pass through Hardcount or
              the operator, which keeps the operator's PCI duties small (SAQ A). */}
          <Card>
            <CardHeader>
              <div className="flex items-center justify-between">
                <CardTitle className="text-sm">Payment methods</CardTitle>
                {!isArchived && (
                  <Button size="sm" onClick={() => setSetupLinkDialogOpen(true)}>
                    Add payment method
                  </Button>
                )}
              </div>
            </CardHeader>
            <CardContent className="p-0">
              {!paymentMethodsList ? (
                paymentMethodsError
                  ? <LoadError what="the payment methods" error={paymentMethodsError} onRetry={() => refetchPMs()} className="py-6" />
                  : <p className="px-6 py-6 text-sm text-muted-foreground text-center">Loading…</p>
              ) : paymentMethods.length === 0 ? (
                <div className="px-6 py-8 text-center">
                  <CreditCard size={28} className="text-muted-foreground mx-auto mb-2" />
                  <p className="text-sm text-foreground">No payment methods</p>
                  <p className="text-xs text-muted-foreground mt-1">
                    Use Add payment method to email or copy a secure setup link for the customer.
                  </p>
                </div>
              ) : (
                <>
                {unchargeable && <Callout tone="amber" className="mx-6 my-4">{unchargeable}</Callout>}
                <div className="divide-y divide-border">
                  {paymentMethods.map(pm => (
                    <div key={pm.id} className="flex items-center justify-between px-6 py-3">
                      <div className="flex items-center gap-3 min-w-0">
                        <div className="w-9 h-9 rounded-lg bg-muted flex items-center justify-center shrink-0">
                          {pm.chargeable
                            ? <CreditCard size={16} className="text-foreground" />
                            : <Wallet size={16} className="text-foreground" />}
                        </div>
                        <div className="min-w-0">
                          <div className="flex items-center gap-2">
                            <p className="text-sm font-medium text-foreground truncate">
                              {methodLabel(pm)}
                            </p>
                            {pm.is_default && <Badge variant="outline" className="shrink-0 text-[10px]">Default</Badge>}
                          </div>
                          <p className="text-xs text-muted-foreground">{methodDetail(pm)}</p>
                        </div>
                      </div>
                      {!isArchived && (
                        <div className="flex items-center gap-2 shrink-0">
                          {!pm.is_default && pm.chargeable && (
                            <Button
                              variant="ghost"
                              size="sm"
                              onClick={() => handleSetPMDefault(pm.id)}
                              disabled={pmActionLoading === pm.id}
                            >
                              {pmActionLoading === pm.id ? <><Loader2 size={14} className="animate-spin mr-1.5" />Updating…</> : 'Set as default'}
                            </Button>
                          )}
                          <AlertDialog>
                            <AlertDialogTrigger
                              render={
                                <Button
                                  variant="ghost"
                                  size="sm"
                                  disabled={pmActionLoading === pm.id}
                                />
                              }
                            >
                              {pmActionLoading === pm.id ? <Loader2 size={14} className="animate-spin" /> : <Trash2 size={14} />}
                            </AlertDialogTrigger>
                            <AlertDialogContent>
                              <AlertDialogHeader>
                                <AlertDialogTitle>Remove {methodLabel(pm)}?</AlertDialogTitle>
                                <AlertDialogDescription>
                                  {removeMethodSentence({ chargeable: pm.chargeable, hasCard: chargeableCount > 0, onlyCard: pm.chargeable && chargeableCount === 1, isDefault: pm.is_default })}
                                </AlertDialogDescription>
                              </AlertDialogHeader>
                              <AlertDialogFooter>
                                <AlertDialogCancel>Cancel</AlertDialogCancel>
                                <AlertDialogAction onClick={() => void handleDetachPM(pm.id)}>Remove</AlertDialogAction>
                              </AlertDialogFooter>
                            </AlertDialogContent>
                          </AlertDialog>
                        </div>
                      )}
                    </div>
                  ))}
                </div>
                </>
              )}
            </CardContent>
          </Card>

        </div>
        <div className="min-w-0 space-y-6 lg:col-span-2 lg:col-start-1 lg:row-span-2 lg:row-start-1">
          {/* The plan and the invoices come first. */}
          <div className="grid grid-cols-1 gap-6 xl:grid-cols-2">
            {/* The plan now, and the plans before it behind a button. If
                billing fails, it says so here. */}
            <Card>
              <CardHeader>
                <div className="flex items-center justify-between">
                  <CardTitle className="text-sm">Plan</CardTitle>
                  {/* Says "Move" for a customer with a plan and "Put" for one
                      without. If there never was a plan, only the button below
                      is shown. */}
                  {!isArchived && subsLoaded && subsTotal > 0 && (
                    <div className="flex items-center gap-2">
                      {currentPlan && (
                        <Button size="sm" variant="outline" className="border-destructive text-destructive hover:bg-destructive/10" onClick={() => setShowEndPlan(true)}>
                          End plan
                        </Button>
                      )}
                      <Button size="sm" variant={currentPlan ? 'outline' : 'default'} onClick={() => setShowPlanDialog(true)}>{currentPlan ? 'Move' : 'Put on a plan'}</Button>
                    </div>
                  )}
                </div>
              </CardHeader>
              <CardContent className="p-0">
                <div className="divide-y divide-border">
                  {failure && (
                    <Callout
                      tone="red"
                      className="mx-6 my-4"
                      title="Billing failed"
                      details={<p>Last failed {formatDateTime(failure.failed_at)}.</p>}
                    >
                      <p>{failure.last_error}</p>
                      <p>Hardcount tries again every hour. No invoice is created until billing succeeds.</p>
                    </Callout>
                  )}
                  {activeSub && (
                    // Wraps on a narrow screen, so that the date goes below and
                    // the name keeps its room.
                    planRow(activeSub, 'flex flex-wrap items-center justify-between gap-x-3 gap-y-1 px-6 py-2.5 hover:bg-accent/50 transition-colors', <>
                      <div className="flex items-center gap-2 min-w-0 grow">
                        <StatusBadge status={subscriptionStatus(activeSub)} className="shrink-0" />
                        <span className="text-sm font-medium text-foreground truncate">{planName(activeSub)}</span>
                      </div>
                      <span className="text-xs text-muted-foreground whitespace-nowrap">{subMeta(activeSub)}</span>
                    </>)
                  )}
                  {canceledSubs.length > 0 && (
                    <>
                      <button
                        type="button"
                        onClick={() => setShowTerminalSubs(v => !v)}
                        aria-expanded={showTerminalSubs}
                        className="flex items-center gap-1 w-full px-6 py-2 text-xs text-muted-foreground hover:bg-accent/50 hover:text-foreground transition-colors"
                      >
                        {showTerminalSubs ? <ChevronDown className="h-3 w-3" /> : <ChevronRight className="h-3 w-3" />}
                        {canceledTotal} past {canceledTotal === 1 ? 'plan' : 'plans'}
                      </button>
                      {showTerminalSubs && canceledSubs.map(sub => planRow(sub, 'flex items-center justify-between gap-3 px-6 py-2.5 hover:bg-accent/50 transition-colors', <>
                        <div className="flex items-center gap-2 min-w-0 flex-1">
                          <StatusBadge status={subscriptionStatus(sub)} className="shrink-0" />
                          <span className="text-sm font-medium text-muted-foreground truncate">{planName(sub)}</span>
                        </div>
                        <span className="text-xs text-muted-foreground whitespace-nowrap">{subMeta(sub)}</span>
                      </>))}
                    </>
                  )}
                  {subsFailed.length > 0 ? (
                    <LoadError what="this customer's plan" error={subsFailed[0].error} onRetry={() => { for (const read of subsFailed) void read.refetch() }} className="py-6" />
                  ) : !subsLoaded && (
                    <p className="px-6 py-6 text-sm text-muted-foreground text-center">Loading…</p>
                  )}
                  {subsLoaded && subsTotal === 0 && (isArchived ? (
                    <p className="px-6 py-6 text-sm text-muted-foreground text-center">No plan</p>
                  ) : (
                    // The first thing to do for a new customer, because without
                    // a plan nothing is billed.
                    <div className="flex flex-col items-center gap-3 px-6 py-6 text-center">
                      <p className="text-sm text-muted-foreground">Not on a plan yet.</p>
                      <Button size="sm" onClick={() => setShowPlanDialog(true)}>Put on a plan</Button>
                    </div>
                  ))}
                  {subsLoaded && subsTotal > subsShown && (
                    <p className="px-6 py-2 text-xs text-muted-foreground">Showing {subsShown} of {subsTotal}.</p>
                  )}
                </div>
              </CardContent>
            </Card>

            {/* Recent invoices */}
            <Card>
              <CardHeader>
                <CardTitle className="text-sm">Recent invoices</CardTitle>
              </CardHeader>
              <CardContent className="p-0">
                <div className="divide-y divide-border">
                  {overview?.recent_invoices.map(inv => {
                    return (
                      <Link key={inv.id} to={`/invoices/${inv.id}`} className="flex items-center justify-between px-6 py-3 hover:bg-accent/50 transition-colors">
                        <div>
                          <p className="text-sm font-medium text-foreground">{invoiceLabel(inv)}</p>
                          <p className="text-xs text-muted-foreground">
                            {formatDate(inv.created_at)}
                            {/* Says why less is due than the total. Outstanding
                                adds up what is due, after credit. */}
                            {invoiceCreditNote(inv) && <> · {invoiceCreditNote(inv)}</>}
                          </p>
                        </div>
                        <div className="flex items-center gap-3">
                          <StatusBadge status={invoiceStatus(inv, invoiceNow)} />
                          <span className="text-sm font-medium">{formatCents(inv.total_amount_cents, inv.currency)}</span>
                        </div>
                      </Link>
                    )
                  })}
                  {overviewFailed ? (
                    <LoadError what="the invoices" error={overviewError} onRetry={() => refetchOverview()} className="py-6" />
                  ) : !overview ? (
                    <p className="px-6 py-6 text-sm text-muted-foreground text-center">Loading…</p>
                  ) : overview.recent_invoices.length === 0 && (
                    <p className="px-6 py-4 text-sm text-muted-foreground">No invoices</p>
                  )}
                </div>
              </CardContent>
            </Card>

          </div>
          {/* The usage of this billing period, from GET
              /v1/customers/{id}/usage. */}
          <div>
            <CostDashboard customer={customer} currency={customerCurrency?.currency} />
          </div>

          {/* What the usage earned against what the providers charged
              (ADR-079). Only for operators. Never show it on a customer's page. */}
          <div>
            <MarginCard customer={customer} currency={customerCurrency?.currency} />
          </div>

          {/* The emails of the last 30 days. They answer a question such as
              "did the customer get the email about the failed payment?" */}
          <Card>
            <CardHeader>
              <div className="flex items-center justify-between">
                <CardTitle className="text-sm">
                  Sent emails {sentEmails.length > 0 && <span className="text-muted-foreground font-normal">({sentEmails.length})</span>}
                </CardTitle>
                <span className="text-xs text-muted-foreground">Last 30 days</span>
              </div>
            </CardHeader>
            <CardContent className="p-0">
              <ScrollPane className={sentEmailsExpanded && sentEmails.length > 5 ? 'max-h-96' : ''}>
                <div className="divide-y divide-border">
                  {(sentEmailsExpanded ? sentEmails : sentEmails.slice(0, 5)).map(em => (
                    <div key={em.id} className="px-6 py-3 flex items-start justify-between gap-3">
                      <div className="min-w-0 flex-1">
                        <div className="flex items-center gap-2 flex-wrap">
                          <p className="text-sm font-medium text-foreground">{sentEmailLabel(em.email_type)}</p>
                          {/* The Invoices page reads ?search= and not ?q=. */}
                          {em.invoice_number && (
                            <Link to={`/invoices?search=${encodeURIComponent(em.invoice_number)}`} className="text-xs text-muted-foreground hover:text-foreground underline-offset-2 hover:underline">
                              {em.invoice_number}
                            </Link>
                          )}
                        </div>
                        {/* Both can be cut, and neither is shown anywhere else,
                            so the tooltip has the full text. */}
                        <p className="text-xs text-muted-foreground truncate" title={em.recipient}>to {em.recipient}</p>
                        {em.status === 'failed' && em.last_error && (
                          <p className="mt-1 text-xs text-destructive truncate" title={em.last_error}>{em.last_error}</p>
                        )}
                      </div>
                      <div className="flex items-center gap-2 shrink-0">
                        <StatusBadge status={sentEmailStatus(em)} />
                        <span className="text-xs text-muted-foreground whitespace-nowrap">
                          {formatDateTime(em.dispatched_at ?? em.created_at)}
                        </span>
                      </div>
                    </div>
                  ))}
                  {!sentEmailsData ? (
                    sentEmailsError
                      ? <LoadError what="the sent emails" error={sentEmailsError} onRetry={() => { void refetchSentEmails() }} className="py-6" />
                      : <p className="px-6 py-4 text-sm text-muted-foreground">Loading…</p>
                  ) : sentEmails.length === 0 && (
                    <p className="px-6 py-4 text-sm text-muted-foreground">No emails sent in the last 30 days</p>
                  )}
                </div>
              </ScrollPane>
              {sentEmails.length > 5 && (
                <div className="border-t border-border px-6 py-2 flex justify-center">
                  <button
                    type="button"
                    className="text-xs text-muted-foreground hover:text-foreground transition-colors"
                    onClick={() => setSentEmailsExpanded(v => !v)}
                  >
                    {sentEmailsExpanded
                      ? 'Show recent only'
                      : `Show all (${sentEmails.length})`}
                  </button>
                </div>
              )}
            </CardContent>
          </Card>
        </div>
        <div className="min-w-0 space-y-6 lg:col-start-3 lg:row-start-2">
          {/* Details */}
          <Card>
            <CardHeader>
              <CardTitle className="text-sm">Details</CardTitle>
            </CardHeader>
            <CardContent className="p-0">
              <div className="divide-y divide-border">
                <DetailRow label="External ID">
                  <span className="min-w-0 font-mono">{customer.external_id}</span>
                  {/* Operators paste this ID into API calls and support
                      messages, so it can be copied like the one below. */}
                  <CopyButton text={customer.external_id} />
                </DetailRow>
                <DetailRow label="Email">
                  <span className="min-w-0">{customer.email || '—'}</span>
                </DetailRow>
                <DetailRow label="ID">
                  <span className="min-w-0 font-mono">{customer.id}</span>
                  <CopyButton text={customer.id} />
                </DetailRow>
                <DetailRow label="Stop when credit runs out">{customer.stop_when_credit_runs_out ? 'Yes' : 'No'}</DetailRow>
              </div>
            </CardContent>
          </Card>

          {/* Billing profile */}
          <Card>
            {profileCard === 'profile' && billingProfile ? (
              <>
                <CardHeader>
                  <div className="flex items-center justify-between">
                    <CardTitle className="text-sm">Billing profile</CardTitle>
                    {!isArchived && (
                      <Button variant="outline" size="sm" onClick={() => setShowEditBilling(true)}>
                        <Pencil size={12} className="mr-1.5" />
                        Edit
                      </Button>
                    )}
                  </div>
                </CardHeader>
                <CardContent className="space-y-6">
                  {/* Contact */}
                  <section>
                    <p className="text-xs font-medium uppercase tracking-wide text-muted-foreground mb-3">Contact</p>
                    <div className="grid grid-cols-1 md:grid-cols-2 gap-x-8 gap-y-4">
                      <div>
                        <p className="text-xs text-muted-foreground">Legal name</p>
                        <p className="text-sm text-foreground mt-1">{billingProfile.legal_name || '—'}</p>
                      </div>
                      <div>
                        <p className="text-xs text-muted-foreground">Phone</p>
                        <p className="text-sm text-foreground mt-1">{billingProfile.phone || '—'}</p>
                      </div>
                    </div>
                  </section>

                  <Separator />

                  {/* Address */}
                  <section>
                    <p className="text-xs font-medium uppercase tracking-wide text-muted-foreground mb-3">Address</p>
                    {billingProfile.address_line1 || billingProfile.city || billingProfile.country ? (
                      <div className="text-sm text-foreground leading-relaxed">
                        {billingProfile.address_line1 && <p>{billingProfile.address_line1}</p>}
                        {billingProfile.address_line2 && <p>{billingProfile.address_line2}</p>}
                        {(billingProfile.city || billingProfile.state || billingProfile.postal_code) && (
                          <p>
                            {[billingProfile.city, billingProfile.state].filter(Boolean).join(', ')}
                            {billingProfile.postal_code && ` ${billingProfile.postal_code}`}
                          </p>
                        )}
                        {billingProfile.country && <p>{COUNTRY_NAME[billingProfile.country] || billingProfile.country}</p>}
                      </div>
                    ) : (
                      <p className="text-sm text-muted-foreground">No address on file</p>
                    )}
                  </section>

                  <Separator />

                  {/* Tax */}
                  <section>
                    <div className="flex items-center justify-between mb-3">
                      <p className="text-xs font-medium uppercase tracking-wide text-muted-foreground">Tax</p>
                      {billingProfile.tax_status === 'exempt' && <Badge variant="warning">Exempt</Badge>}
                      {billingProfile.tax_status === 'reverse_charge' && <Badge variant="outline">Reverse charge</Badge>}
                    </div>
                    {billingProfile.tax_status === 'exempt' ? (
                      <div className="space-y-2">
                        <p className="text-sm text-muted-foreground">Tax-exempt — invoices issue with zero tax and an audit note.</p>
                        {billingProfile.tax_exempt_reason && (
                          <p className="text-sm text-foreground">
                            <span className="text-xs text-muted-foreground">Reason: </span>
                            {billingProfile.tax_exempt_reason}
                          </p>
                        )}
                      </div>
                    ) : billingProfile.tax_status === 'reverse_charge' ? (
                      <p className="text-sm text-muted-foreground">
                        Reverse charge: no tax on the invoice; the business customer pays the VAT/GST themselves.
                      </p>
                    ) : (
                      <div className="grid grid-cols-1 md:grid-cols-2 gap-x-8 gap-y-4">
                        <div>
                          <p className="text-xs text-muted-foreground">Tax ID type</p>
                          <p className="text-sm text-foreground mt-1 uppercase">{billingProfile.tax_id_type || '—'}</p>
                        </div>
                        <div>
                          <p className="text-xs text-muted-foreground">Tax ID</p>
                          <p className="text-sm text-foreground mt-1 font-mono">{billingProfile.tax_id || '—'}</p>
                        </div>
                      </div>
                    )}
                  </section>

                  <Separator />

                  {/* Currency */}
                  <section>
                    <p className="text-xs font-medium uppercase tracking-wide text-muted-foreground mb-3">Currency</p>
                    <p className="text-sm text-foreground">
                      {billingProfile.currency
                        ? billingProfile.currency.toUpperCase()
                        : <span className="text-muted-foreground">Use account default</span>}
                    </p>
                  </section>
                </CardContent>
              </>
            ) : profileCard !== 'absent' ? (
              // It is not known whether there is a profile, so offer neither
              // Set Up nor Edit.
              <>
                <CardHeader>
                  <CardTitle className="text-sm">Billing profile</CardTitle>
                </CardHeader>
                <CardContent className="text-center py-8">
                  {profileCard === 'error' ? (
                    <>
                      <p className="text-sm text-destructive mb-3">Couldn&apos;t load the billing profile</p>
                      <Button variant="outline" size="sm" onClick={() => refetchBillingProfile()}>Retry</Button>
                    </>
                  ) : (
                    <Loader2 size={16} className="animate-spin text-muted-foreground mx-auto" />
                  )}
                </CardContent>
              </>
            ) : (
              <>
                <CardHeader>
                  <CardTitle className="text-sm">Billing profile</CardTitle>
                </CardHeader>
                <CardContent className="text-center py-8">
                  <div className="w-10 h-10 rounded-full bg-muted flex items-center justify-center mx-auto mb-3">
                    <CreditCard size={18} className="text-muted-foreground" />
                  </div>
                  <p className="text-sm text-foreground">No billing profile</p>
                  <p className="text-sm text-muted-foreground mt-1 max-w-xs mx-auto">A billing profile holds the legal name, address and tax ID printed under Bill to on invoices and credit notes, the tax status, and the currency of plan invoices. Stripe Tax needs its address. Without one, documents print the customer&apos;s name and email.</p>
                  {!isArchived && (
                    <Button size="sm" className="mt-4" onClick={() => setShowEditBilling(true)}>
                      Set up billing profile
                    </Button>
                  )}
                </CardContent>
              </>
            )}
          </Card>

          {/* The credit: the balance in each currency, every grant with the
              used-up ones, the newest entries, and Grant credits. Each amount
              has its own currency. The customer's currency is only what the
              grant dialog starts with. */}
          <div>
            <CustomerCreditsSection
              customer={customer}
              currency={creditCurrency}
              readOnly={isArchived}
            />
          </div>

          {/* The link to the customer's cost page (ADR-031), which needs no API
              key. A new link stops the old one at once. */}
          <div>
            <PublicCostDashboardCard customerId={id!} readOnly={isArchived} />
          </div>

        </div>
      </div>

      <SendSetupLinkDialog
        open={setupLinkDialogOpen}
        onOpenChange={setSetupLinkDialogOpen}
        customerId={id || ''}
        customerEmail={customer?.email}
      />

      {/* Edit customer Dialog */}
      {showEditCustomer && (
        <EditCustomerDialog
          customer={customer}
          onClose={() => setShowEditCustomer(false)}
          onSaved={() => {
            setShowEditCustomer(false)
            queryClient.invalidateQueries({ queryKey: ['customer', id] })
            // The list shows the name and email too, so load it again.
            queryClient.invalidateQueries({ queryKey: ['customers'] })
            toast.success('Customer updated')
          }}
        />
      )}

      {plans && customer && (
        <CustomerPlanDialog
          open={showPlanDialog}
          onOpenChange={setShowPlanDialog}
          customer={customer}
          plans={plans}
          current={currentPlan}
          onChanged={(change) => {
            setShowPlanDialog(false)
            toast.success(currentPlan ? 'Customer moved to the plan' : 'Customer put on the plan', {
              description: change.final_invoice_id ? 'The old plan is billed on a final invoice.' : undefined,
            })
            invalidateAll()
            invalidatePlanLists()
          }}
        />
      )}

      {customer && currentPlan && (
        <TypedConfirmDialog
          open={showEndPlan}
          onOpenChange={setShowEndPlan}
          title="End plan now"
          description={`${customer.display_name} leaves ${currentPlan.name} now. Usage so far goes on a final invoice, paid from credit. Invoices already made stay as they are, and unpaid ones stay owed. Usage after this is not billed until they are put on a plan again.`}
          confirmWord="END"
          confirmLabel="End plan now"
          cancelLabel="Keep plan"
          onConfirm={() => endPlan.mutate()}
          loading={endPlan.isPending}
        />
      )}

      {/* Edit billing profile Dialog */}
      {showEditBilling && id && customer && (
        <EditBillingProfileDialog
          customerId={id}
          customer={customer}
          profile={billingProfile ?? null}
          onClose={() => setShowEditBilling(false)}
          onSaved={() => {
            setShowEditBilling(false)
            queryClient.invalidateQueries({ queryKey: ['customer-billing-profile', id] })
            toast.success('Billing profile saved')
          }}
        />
      )}

      {/* Makes an invoice by hand, as a draft or finalized and sent at once. */}
      {showNewInvoice && id && customer && customerCurrency && (
        <NewInvoiceDialog
          customerId={id}
          customer={customer}
          customerCurrency={customerCurrency}
          hasCard={paymentMethodsList === undefined ? undefined : paymentMethods.some(pm => pm.is_default)}
          onClose={() => setShowNewInvoice(false)}
          onFailed={() => invalidateMoneySurfaces(queryClient, { customerId: id })}
          onCreated={({ invoice, result }) => {
            setShowNewInvoice(false)
            // Save & send issues the invoice and can charge it, so load every
            // figure with money again.
            invalidateMoneySurfaces(queryClient, { customerId: id, invoiceId: invoice.id })
            showOutcome(newInvoiceOutcome(invoice.invoice_number, result), {
              label: 'View invoice',
              onClick: () => navigate(`/invoices/${invoice.id}`),
            })
          }}
        />
      )}

    </>
  )
}

/* ─── Edit customer ──────────────────────────────────────────── */

function EditCustomerDialog({ customer, onClose, onSaved }: {
  customer: Customer; onClose: () => void; onSaved: () => void
}) {
  const form = useForm<EditCustomerData>({
    resolver: zodResolver(editCustomerSchema),
    defaultValues: {
      display_name: customer.display_name,
      email: customer.email || '',
      additional_emails: (customer.additional_emails || []).join(', '),
      stop_when_credit_runs_out: customer.stop_when_credit_runs_out,
    },
  })
  const { register, handleSubmit, formState: { errors, isSubmitting, isDirty } } = form

  const onSubmit = handleSubmit(async (data) => {
    if (!isDirty) return
    try {
      await api.updateCustomer(customer.id, {
        display_name: data.display_name,
        email: data.email,
        additional_emails: splitEmails(data.additional_emails),
        // Send it only if it changed, so that the audit log does not name it
        // otherwise.
        ...(data.stop_when_credit_runs_out !== customer.stop_when_credit_runs_out && { stop_when_credit_runs_out: data.stop_when_credit_runs_out }),
      })
      onSaved()
    } catch (err) {
      applyApiError(form, err, ['display_name', 'email', 'additional_emails'], { toastTitle: 'Failed to update customer' })
    }
  })

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Edit customer</DialogTitle>
        </DialogHeader>
        <form onSubmit={onSubmit} noValidate className="space-y-4">
          <div className="space-y-2">
            <Label htmlFor="display_name">Display name</Label>
            <Input id="display_name" maxLength={255} {...register('display_name')} />
            {errors.display_name && <p className="text-xs text-destructive">{errors.display_name.message}</p>}
          </div>
          <div className="space-y-2">
            <Label htmlFor="email">Email</Label>
            <Input id="email" type="email" maxLength={254} {...register('email')} />
            {errors.email && <p className="text-xs text-destructive">{errors.email.message}</p>}
          </div>
          <div className="space-y-2">
            <Label htmlFor="additional_emails">Additional billing emails</Label>
            <Input id="additional_emails" placeholder="ap@customer.com, finance@customer.com" {...register('additional_emails')} />
            <p className="text-xs text-muted-foreground">
              CC&apos;d on invoices, receipts, credit notes and payment-issue emails. Separate with commas (up to 10).
            </p>
            {errors.additional_emails && <p className="text-xs text-destructive">{errors.additional_emails.message}</p>}
          </div>
          <div className="space-y-2">
            <div className="flex items-center gap-2">
              <Controller
                name="stop_when_credit_runs_out"
                control={form.control}
                render={({ field }) => (
                  <Checkbox id="stop_when_credit_runs_out" checked={field.value} onCheckedChange={(checked) => field.onChange(checked === true)} />
                )}
              />
              <Label htmlFor="stop_when_credit_runs_out">Stop when credit runs out</Label>
            </div>
            <p className="text-xs text-muted-foreground">
              A gateway that asks Hardcount before a call is told to refuse this customer once their prepaid credit is used up. Turn it off for a customer you bill by invoice.
            </p>
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" disabled={isSubmitting || !isDirty}>
              {isSubmitting ? <><Loader2 size={14} className="animate-spin mr-2" />Saving...</> : isDirty ? 'Save' : 'No changes'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}


/* ─── Edit billing profile ───────────────────────────────────── */

const TAX_STATUS_LABELS = { standard: 'Standard', exempt: 'Exempt', reverse_charge: 'Reverse charge' }

function EditBillingProfileDialog({ customerId, customer, profile, onClose, onSaved }: {
  customerId: string
  customer: Customer
  profile: BillingProfile | null
  onClose: () => void
  onSaved: () => void
}) {
  const defaultValues: BillingProfileData = {
    legal_name: profile?.legal_name || '',
    phone: profile?.phone || '',
    address_line1: profile?.address_line1 || '',
    address_line2: profile?.address_line2 || '',
    city: profile?.city || '',
    state: profile?.state || '',
    postal_code: profile?.postal_code || '',
    country: profile?.country || '',
    currency: profile?.currency || '',
    tax_status: profile?.tax_status || 'standard',
    tax_exempt_reason: profile?.tax_exempt_reason || '',
    tax_id: profile?.tax_id || '',
    tax_id_type: profile?.tax_id_type || '',
  }

  const formMethods = useForm<BillingProfileData>({
    resolver: zodResolver(billingProfileSchema),
    defaultValues,
  })
  const { register, handleSubmit, watch, setValue, control, formState: { errors: formErrors, isSubmitting, isDirty } } = formMethods
  const form = watch()
  // The server checks what the form cannot, such as the format of a tax ID. It
  // names the field, and applyApiError puts the message here.
  const fieldError = (name: keyof BillingProfileData) =>
    formErrors[name] ? <p className="text-xs text-destructive">{formErrors[name]?.message}</p> : null

  const onSubmit = handleSubmit(async (data) => {
    if (!isDirty) return
    try {
      await api.upsertBillingProfile(customerId, data)
      onSaved()
    } catch (err) {
      applyApiError(formMethods, err, [
        'legal_name', 'phone',
        'address_line1', 'address_line2', 'city', 'state', 'postal_code', 'country',
        'currency', 'tax_status', 'tax_exempt_reason', 'tax_id', 'tax_id_type',
      ], { toastTitle: 'Failed to save billing profile' })
    }
  })

  const fillFromCustomer = () => {
    if (!form.legal_name && customer.display_name) {
      setValue('legal_name', customer.display_name, { shouldDirty: true })
    }
  }

  const countryOptions = COUNTRIES.map(([code, name]) => ({
    value: code, label: name, keywords: [code],
  }))
  const statesList = statesForCountry(form.country)
  const stateLabel = stateLabelForCountry(form.country)
  const postalPlaceholder = postalPlaceholderForCountry(form.country)
  const stateOptions = statesList
    ? statesList.map(([code, name]) => ({ value: code, label: name, keywords: [code] }))
    : null

  const currencyOptions = [
    { value: '', label: 'Use account default', keywords: ['default', 'tenant', 'inherit'] },
    ...GEO_CURRENCIES.map(c => ({
      value: c.code.toLowerCase(),
      label: `${c.code} — ${c.label}`,
      keywords: [c.code, c.code.toLowerCase(), c.symbol, c.label],
      prefix: <span className="text-muted-foreground font-mono text-[11px] w-7 inline-block text-center">{c.symbol}</span>,
    })),
  ]

  const canFillFromCustomer = !profile && !form.legal_name && !!customer.display_name

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      {/* eslint-disable-next-line no-restricted-syntax -- DialogContent scrolls as ONE box including its own close button, so a content mask would fade that button. Giving dialogs a scrolling BODY inside a fixed shell is a redesign of every dialog; tracked, not bundled here. */}
      <DialogContent className="sm:max-w-2xl max-h-[85vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{profile ? 'Edit billing profile' : 'Set up billing profile'}</DialogTitle>
        </DialogHeader>
        <form onSubmit={onSubmit} noValidate className="space-y-6">

          {canFillFromCustomer && (
            <button
              type="button"
              onClick={fillFromCustomer}
              className="w-full flex items-center justify-between gap-3 px-3 py-2.5 rounded-md border border-dashed border-border bg-muted/30 hover:bg-muted text-sm text-foreground transition-colors"
            >
              <span className="flex items-center gap-2 min-w-0">
                <Wand2 size={14} className="shrink-0 text-muted-foreground" />
                <span>Use customer name as legal name</span>
              </span>
              <span className="text-xs text-muted-foreground truncate">
                {customer.display_name}
              </span>
            </button>
          )}

          {/* Contact */}
          <div className="space-y-3">
            <p className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">Contact</p>
            <div className="space-y-2">
              <Label>Legal name</Label>
              <Input maxLength={255} placeholder="Acme Corporation Inc." aria-invalid={!!formErrors.legal_name} {...register('legal_name')} />
              {fieldError('legal_name')}
            </div>
            <div className="space-y-2">
              <Label>Phone</Label>
              <Input type="tel" placeholder="+1 (555) 123-4567" maxLength={20} aria-invalid={!!formErrors.phone} {...register('phone')} />
              {fieldError('phone')}
            </div>
          </div>

          <Separator />

          {/* Address */}
          <div className="space-y-3">
            <p className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">Address</p>
            <div className="space-y-2">
              <Label>Country</Label>
              <Combobox
                value={form.country}
                onChange={(val) => {
                  setValue('country', val, { shouldDirty: true })
                  setValue('state', '', { shouldDirty: true })
                }}
                options={countryOptions}
                placeholder="Select country..."
                clearable
              />
              {fieldError('country')}
            </div>
            <div className="space-y-2">
              <Label>Street address</Label>
              <Input maxLength={200} placeholder="123 Main Street" aria-invalid={!!formErrors.address_line1} {...register('address_line1')} />
              {fieldError('address_line1')}
            </div>
            <div className="space-y-2">
              <Label>Apt / Suite / Floor <span className="text-muted-foreground font-normal">(optional)</span></Label>
              <Input maxLength={200} placeholder="Suite 100" aria-invalid={!!formErrors.address_line2} {...register('address_line2')} />
              {fieldError('address_line2')}
            </div>
            <div className="grid grid-cols-3 gap-4">
              <div className="space-y-2">
                <Label>City</Label>
                <Input maxLength={100} placeholder="San Francisco" aria-invalid={!!formErrors.city} {...register('city')} />
                {fieldError('city')}
              </div>
              <div className="space-y-2">
                <Label>{stateLabel}</Label>
                {stateOptions ? (
                  <Combobox
                    value={form.state}
                    onChange={(val) => setValue('state', val, { shouldDirty: true })}
                    options={stateOptions}
                    placeholder={`Select ${stateLabel.toLowerCase()}...`}
                    clearable
                  />
                ) : (
                  <Input placeholder={stateLabel} maxLength={100} aria-invalid={!!formErrors.state} {...register('state')} />
                )}
                {fieldError('state')}
              </div>
              <div className="space-y-2">
                <Label>Postal code</Label>
                <Input placeholder={postalPlaceholder} maxLength={20} aria-invalid={!!formErrors.postal_code} {...register('postal_code')} />
                {fieldError('postal_code')}
              </div>
            </div>
          </div>

          <Separator />

          {/* Tax. The status decides the fields: standard (tax ID), exempt (the
              reason) or reverse_charge (the buyer's tax ID). */}
          <div className="space-y-3">
            <p className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">Tax</p>

            <div className="space-y-2">
              <Label>Tax status</Label>
              <Controller
                name="tax_status"
                control={control}
                render={({ field }) => (
                  // items gives SelectValue the words. Without it, it shows the
                  // code ("reverse_charge").
                  <Select items={TAX_STATUS_LABELS} value={field.value} onValueChange={field.onChange}>
                    <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                    <SelectContent>
                      <SelectItem value="standard">Standard — tax applied per provider rules</SelectItem>
                      <SelectItem value="exempt">Exempt — no tax (certificate, non-profit, etc.)</SelectItem>
                      <SelectItem value="reverse_charge">Reverse charge — the business customer pays the VAT/GST</SelectItem>
                    </SelectContent>
                  </Select>
                )}
              />
              {fieldError('tax_status') ?? <p className="text-xs text-muted-foreground">
                {form.tax_status === 'exempt'
                  ? 'Forces zero tax with the exempt reason printed on the PDF audit trail. Use for a certificate or non-profit the tax provider can\'t see.'
                  : form.tax_status === 'reverse_charge'
                    ? 'No tax on the invoice, which notes that the business customer pays the VAT/GST themselves. For most business customers, pick Standard and add their tax ID instead: reverse charge then applies automatically, only where it\'s allowed. It never applies to a customer in your own country.'
                    : 'Tax is calculated by your provider. For a B2B customer, add their Tax ID below — reverse charge is then applied automatically where it applies (cross-border).'}
              </p>}
            </div>

            {form.tax_status === 'exempt' && (
              <div className="space-y-2">
                <Label>Exempt reason</Label>
                <Input
                  maxLength={500}
                  placeholder="e.g. 501(c)(3) non-profit — certificate on file"
                  aria-invalid={!!formErrors.tax_exempt_reason}
                  {...register('tax_exempt_reason')}
                />
                {fieldError('tax_exempt_reason')
                  ?? <p className="text-xs text-muted-foreground">Printed on every invoice for this customer as audit trail.</p>}
              </div>
            )}

            {form.tax_status !== 'exempt' && (
              <div className="grid grid-cols-2 gap-4">
                <div className="space-y-2">
                  <Label>Tax ID type</Label>
                  <Combobox
                    value={form.tax_id_type}
                    onChange={(val) => setValue('tax_id_type', val, { shouldDirty: true })}
                    options={taxIdTypeOptions(form.tax_id_type).map(t => ({
                      value: t.value,
                      label: t.label,
                      keywords: [t.value, t.country].filter(Boolean),
                      prefix: (
                        <span className="text-muted-foreground font-mono text-[11px] w-7 inline-block text-center">
                          {t.country || '—'}
                        </span>
                      ),
                    }))}
                    placeholder="Select type..."
                    clearable
                  />
                  {fieldError('tax_id_type')}
                </div>
                <div className="space-y-2">
                  <Label>Tax ID</Label>
                  <Input maxLength={50} className="font-mono" placeholder="Identifier" aria-invalid={!!formErrors.tax_id} {...register('tax_id')} />
                  {fieldError('tax_id') ?? <>
                    {form.tax_id_type && TAX_ID_HINTS[form.tax_id_type] && (
                      <p className="text-xs text-muted-foreground">{TAX_ID_HINTS[form.tax_id_type]}</p>
                    )}
                    {form.tax_status === 'reverse_charge' && (
                      <p className="text-xs text-muted-foreground">Required — reverse charge is only valid when the buyer has a registered tax ID.</p>
                    )}
                  </>}
                </div>
              </div>
            )}
          </div>

          <Separator />

          {/* Billing */}
          <div className="space-y-3">
            <p className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">Billing</p>
            <div className="space-y-2">
              <Label>Currency</Label>
              <Combobox
                value={form.currency}
                onChange={(val) => setValue('currency', val, { shouldDirty: true })}
                options={currencyOptions}
                placeholder="Select currency..."
              />
              {fieldError('currency') ?? <p className="text-xs text-muted-foreground">Overrides the account default for invoices on this customer.</p>}
            </div>
          </div>

          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" disabled={isSubmitting || !isDirty}>
              {isSubmitting ? <><Loader2 size={14} className="animate-spin mr-2" />Saving...</> : isDirty ? 'Save' : 'No changes'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

/* ─── One-off Invoice Composer ────────────────────────────────── */

type ComposerLine = {
  description: string
  quantity: string  // text from the input; becomes a number when it is sent
  unitAmount: string  // in units of the currency ("25.50"); see dollarsToWholeCents
}

const blankLine = (): ComposerLine => ({
  description: '',
  quantity: '1',
  unitAmount: '',
})

// The text for when the answer to creating the invoice is lost. Every try from
// one opening of the dialog has the same Idempotency-Key, so saving again
// returns the first invoice. With a changed form the server refuses (422), so
// ask for no changes.
const NEW_INVOICE_NO_ANSWER =
  "The server didn't answer, so the invoice may have been made. Save again without changes: that can't make a second invoice."
// The text for when the first try is still running (firstTryUnanswered).
const NEW_INVOICE_UNANSWERED =
  "The first try hasn't answered yet. Save again in a moment without changes: that can't make a second invoice."

function NewInvoiceDialog({ customerId, customer, customerCurrency, hasCard, onClose, onCreated, onFailed }: {
  customerId: string
  customer: Customer
  customerCurrency: CustomerCurrency
  // Whether the customer has a default card, for the question before Save &
  // send. Undefined while it loads.
  hasCard: boolean | undefined
  onClose: () => void
  onCreated: (result: { invoice: Invoice; result: NewInvoiceResult }) => void
  // Load the customer's invoices again. A try that failed may still have made
  // one, and the list must show it.
  onFailed: () => void
}) {
  // Start with the customer's currency (lib/customerCurrency). If it comes from
  // the billing profile or an active plan, the server refuses any other (409),
  // so it cannot be changed here.
  const currencyPin = invoiceCurrencyPin(customerCurrency)
  const [currency, setCurrency] = useState(customerCurrency.currency)
  const [memo, setMemo] = useState('')
  // The first and last day that the invoice covers, if the operator gives them.
  // Both count. The server stores the day after the last one as the end
  // (ADR-058).
  const [periodStart, setPeriodStart] = useState('')
  const [periodEnd, setPeriodEnd] = useState('')
  // The days from the invoice date to the due date. 0 means due on receipt.
  // Start with the account's own terms, which every automatic invoice has too.
  // Until they have loaded, send nothing, because a guess could be wrong.
  const settings = useTenantSettings()
  const accountTermDays = settings.data?.net_payment_terms
  const termOptions = accountTermDays === undefined ? [] : paymentTermOptions(accountTermDays)
  const [pickedTermDays, setPickedTermDays] = useState<number>()
  const paymentTermDays = pickedTermDays ?? accountTermDays
  // One Idempotency-Key each time the dialog opens. If the answer is lost and
  // the operator clicks again, the server returns the first invoice and makes
  // no second one. Opening the dialog again makes a new key.
  const [idemKey] = useState(() => crypto.randomUUID())
  const [lines, setLines] = useState<ComposerLine[]>([blankLine()])
  // The period is in days of the account's zone.
  const tz = useTenantTimezone()
  const [errors, setErrors] = useState<{
    lines?: Record<number, { description?: string; quantity?: string; unitAmount?: string }>
    form?: string
    // True when the invoice may exist, because the answer was lost or the first
    // try is still running.
    noAnswer?: boolean
    period?: string
  }>({})
  const [submitting, setSubmitting] = useState<null | 'draft' | 'send'>(null)
  // Save & send finalizes the invoice, which collects the payment at once, by
  // card if there is one. So ask first, with the same words as Finalize on the
  // invoice page.
  const [confirmSend, setConfirmSend] = useState(false)
  const { user } = useAuth()
  const { data: whoami } = useQuery({ queryKey: ['whoami'], queryFn: () => authApi.whoami(), staleTime: Infinity })
  const { data: stripeCreds } = useQuery({
    queryKey: ['stripe-credentials'],
    queryFn: () => api.listStripeCredentials(),
    enabled: !!user,
  })
  // Stripe refused this key, so nothing can be charged. Count it as not
  // connected.
  const stripeConnected = stripeCreds && user ? stripeKeyState(stripeCreds.data, user.livemode) === 'connected' : undefined

  const currencySymbol = getCurrencySymbol(currency)

  const subtotalCents = useMemo(() => {
    return lines.reduce((acc, l) => {
      const q = wholeUnits(l.quantity)
      const u = dollarsToWholeCents(l.unitAmount)
      if (q === null || u === null) return acc
      return acc + q * u
    }, 0)
  }, [lines])

  const updateLine = (idx: number, patch: Partial<ComposerLine>) => {
    setLines(prev => prev.map((l, i) => (i === idx ? { ...l, ...patch } : l)))
    // Remove the error from the field as soon as it is edited.
    setErrors(prev => {
      if (!prev.lines?.[idx]) return prev
      const lineErrs = { ...prev.lines[idx] }
      for (const k of Object.keys(patch)) delete lineErrs[k as keyof typeof lineErrs]
      return { ...prev, lines: { ...prev.lines, [idx]: lineErrs } }
    })
  }

  const addLine = () => setLines(prev => [...prev, blankLine()])
  const removeLine = (idx: number) => setLines(prev => prev.filter((_, i) => i !== idx))

  // validate returns the lines for the API, or null after it has shown the
  // errors.
  const validate = (): { description: string; quantity: number; unit_amount_cents: number }[] | null => {
    const lineErrors: Record<number, { description?: string; quantity?: string; unitAmount?: string }> = {}
    const cleaned: { description: string; quantity: number; unit_amount_cents: number }[] = []
    if (lines.length === 0) {
      setErrors({ form: 'Add at least one line item.' })
      return null
    }
    lines.forEach((l, i) => {
      const errs: { description?: string; quantity?: string; unitAmount?: string } = {}
      const desc = l.description.trim()
      if (!desc) errs.description = 'Description is required'
      // Only digits. Number("1e3") would be a whole number too.
      const qty = wholeUnits(l.quantity)
      if (qty === null) {
        errs.quantity = 'Whole number greater than 0'
      }
      const unit = dollarsToWholeCents(l.unitAmount)
      if (unit === null) {
        errs.unitAmount = 'Enter a price like 25 or 25.50'
      } else if (unit === 0) {
        // The server refuses a price of 0 as well.
        errs.unitAmount = 'Must be greater than 0'
      }
      if (Object.keys(errs).length > 0 || qty === null || unit === null) {
        lineErrors[i] = errs
      } else {
        cleaned.push({
          description: desc,
          quantity: qty,
          unit_amount_cents: unit,
        })
      }
    })
    if (Object.keys(lineErrors).length > 0) {
      setErrors({ lines: lineErrors })
      return null
    }
    setErrors({})
    return cleaned
  }

  // validatePeriod returns the period for the API: nothing if both dates are
  // empty, and null after it has shown an error. The operator enters the first
  // and the last day. The API gets the start of the first day and the start of
  // the day after the last one, in the account's zone (ADR-058).
  const validatePeriod = (): { billing_period_start?: string; billing_period_end?: string } | null => {
    if (!periodStart && !periodEnd) return {}
    if (!periodStart || !periodEnd) {
      setErrors({ period: 'Enter both a start and end date, or leave both blank.' })
      return null
    }
    if (periodStart > periodEnd) {
      setErrors({ period: 'The start date must be on or before the end date.' })
      return null
    }
    const [ey, em, ed] = periodEnd.split('-').map(Number)
    const next = new Date(ey, em - 1, ed + 1)
    const endExclusive = `${next.getFullYear()}-${String(next.getMonth() + 1).padStart(2, '0')}-${String(next.getDate()).padStart(2, '0')}`
    return {
      billing_period_start: startOfDayInTZ(periodStart, tz),
      billing_period_end: startOfDayInTZ(endExclusive, tz),
    }
  }

  // askToSend checks the form and then asks before the invoice is finalized.
  const askToSend = () => {
    if (paymentTermDays === undefined || !validate() || validatePeriod() === null) return
    setConfirmSend(true)
  }

  // submit creates the draft with all its lines in one request, so there is
  // never an invoice without its lines. For Save & send it then finalizes and
  // emails it. If finalizing fails, the draft stays. If the email fails, the
  // invoice is finalized already. The message below says which.
  //
  // It must not run twice at the same time (useSingleFlight). The server allows
  // several invoices for one customer and period. The Idempotency-Key returns
  // the first invoice for a second create, but a double click could still
  // finalize and email it twice. isBusy changes only with the next render,
  // which is too late.
  const submit = useSingleFlight(async (action: 'draft' | 'send') => {
    if (paymentTermDays === undefined) return
    const cleaned = validate()
    if (!cleaned) return
    const period = validatePeriod()
    if (period === null) return
    setConfirmSend(false)
    setSubmitting(action)
    let invoice: Invoice | null = null
    try {
      invoice = await api.createInvoice({
        customer_id: customerId,
        currency: currency,
        ...period,
        net_payment_term_days: paymentTermDays,
        memo: memo.trim() || undefined,
        line_items: cleaned,
      }, idemKey)

      // Show one message for the whole action (onCreated). If only the email
      // fails, the invoice stays finalized, so do not call it a draft.
      let result: NewInvoiceResult = { kind: 'draft' }
      if (action === 'send') {
        invoice = await api.finalizeInvoice(invoice.id)
        const recipient = customer.email
        // Without Stripe, finalizing has already sent the invoice to the
        // customer. Do not send it a second time.
        const step = emailStepAfterFinalize(invoice, recipient)
        if (step === 'send' && recipient && whoami?.smtp_configured === false) {
          // The question said that no email is sent. Sending would give a 409.
          result = { kind: 'email_not_configured' }
        } else if (step === 'already_emailed') {
          result = { kind: 'sent' }
        } else if (step === 'send' && recipient) {
          try {
            await api.sendInvoiceEmail(invoice.id, recipient)
            result = { kind: 'sent' }
          } catch (err) {
            result = isEmailNotConfigured(err) ? { kind: 'email_not_configured' } : { kind: 'email_failed', recipient }
          }
        } else {
          result = { kind: 'no_email' }
        }
      }

      onCreated({ invoice, result })
    } catch (err) {
      // A try that failed may still have made the invoice, for example when the
      // answer was lost. Load the invoices again, so that the list shows it.
      onFailed()
      const message = err instanceof Error ? err.message : 'Failed to create invoice'
      // If there is an invoice, the create worked and a later step failed. Say
      // that the draft exists, so that the operator can go on from its page.
      if (invoice) {
        setErrors({
          form: `Draft ${invoice.invoice_number} created, but a later step failed: ${message}. Open the invoice detail page to continue.`,
        })
      } else if (outcomeUnknown(err)) {
        setErrors({ form: NEW_INVOICE_NO_ANSWER, noAnswer: true })
      } else if (firstTryUnanswered(err)) {
        setErrors({ form: NEW_INVOICE_UNANSWERED, noAnswer: true })
      } else {
        setErrors({ form: message })
      }
    } finally {
      setSubmitting(null)
    }
  })

  const isBusy = submitting !== null
  const send = sendConfirm({ email: customer.email, canSendEmail: whoami?.smtp_configured, stripeConnected, hasCard })

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !isBusy) onClose() }}>
      {/* eslint-disable-next-line no-restricted-syntax -- DialogContent scrolls as ONE box including its own close button, so a content mask would fade that button. Giving dialogs a scrolling BODY inside a fixed shell is a redesign of every dialog; tracked, not bundled here. */}
      <DialogContent className="sm:max-w-3xl max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>New invoice</DialogTitle>
        </DialogHeader>

        <div className="space-y-6">
          {/* The customer, so that the operator sees whom the invoice is for. */}
          <div className="rounded-md border border-border bg-muted/40 px-4 py-3 flex items-center justify-between">
            <div className="min-w-0">
              <p className="text-sm font-medium text-foreground">{customer.display_name}</p>
              <p className="text-xs text-muted-foreground truncate">{customer.email || 'No email on file'}</p>
            </div>
            <Badge variant="outline">{customer.external_id}</Badge>
          </div>

          {/* Currency + payment terms */}
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div className="space-y-2">
              <Label htmlFor="composer-currency">Currency</Label>
              <Select
                items={GEO_CURRENCIES.map(c => ({ value: c.code, label: `${c.symbol} ${c.code} — ${c.label}` }))}
                value={currency}
                onValueChange={(v) => { if (v) setCurrency(v) }}
                disabled={currencyPin !== null}
              >
                <SelectTrigger id="composer-currency" className="w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {GEO_CURRENCIES.map(c => (
                    <SelectItem key={c.code} value={c.code}>
                      {c.symbol} {c.code} — {c.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              {currencyPin && (
                <p className="text-xs text-muted-foreground">{currencyPin}</p>
              )}
            </div>

            <div className="space-y-2">
              <Label htmlFor="composer-terms">Payment terms</Label>
              <Select
                items={termOptions}
                value={paymentTermDays === undefined ? null : String(paymentTermDays)}
                onValueChange={(v) => { if (v) setPickedTermDays(Number(v)) }}
                disabled={paymentTermDays === undefined}
              >
                <SelectTrigger id="composer-terms" className="w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {termOptions.map(o => (
                    <SelectItem key={o.value} value={o.value}>{o.label}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
              {paymentTermDays === undefined && settings.isError ? (
                <LoadError what="the account's payment terms" error={settings.error} onRetry={() => { void settings.refetch() }} className="py-2" />
              ) : (
                <p className="text-xs text-muted-foreground">
                  {paymentTermDays === undefined
                    ? "Loading the account's payment terms…"
                    : paymentTermDays === 0
                      ? 'Payable on receipt.'
                      : `Due ${paymentTermDays} days after the invoice is issued.`}
                </p>
              )}
            </div>
          </div>

          {/* Line items */}
          <div className="space-y-3">
            <div className="flex items-center justify-between">
              <Label>Line items</Label>
              <Button type="button" variant="outline" size="sm" onClick={addLine} disabled={isBusy}>
                <Plus size={14} className="mr-1.5" />
                Add line
              </Button>
            </div>

            <div className="rounded-md border border-border overflow-hidden">
              {/* On a wide screen the lines have columns. On a phone each line
                  is a small block with its own labels, so that the dialog never
                  scrolls sideways. */}
              <div className="hidden sm:grid grid-cols-[minmax(0,1fr)_140px_160px_44px] gap-0 bg-muted/40 text-[11px] font-medium uppercase tracking-wide text-muted-foreground">
                <div className="px-3 py-2">Description</div>
                <div className="px-3 py-2">Qty</div>
                <div className="px-3 py-2">Unit price ({currencySymbol.trim() || currency})</div>
                <div className="px-3 py-2"></div>
              </div>
              <div className="divide-y divide-border">
                {lines.map((line, idx) => {
                  const lineErrs = errors.lines?.[idx] || {}
                  const qty = wholeUnits(line.quantity)
                  const unit = dollarsToWholeCents(line.unitAmount)
                  const totalCents = qty !== null && unit !== null ? qty * unit : 0
                  return (
                    <div key={idx}>
                    <div className="grid grid-cols-2 sm:grid-cols-[minmax(0,1fr)_140px_160px_44px] items-start gap-0">
                      <div className="col-span-2 sm:col-span-1 px-3 py-2 space-y-1">
                        <span className="text-xs text-muted-foreground sm:hidden">Description</span>
                        <Input
                          placeholder="Implementation services"
                          value={line.description}
                          onChange={e => updateLine(idx, { description: e.target.value })}
                          aria-invalid={!!lineErrs.description}
                          maxLength={500}
                          disabled={isBusy}
                        />
                        {lineErrs.description && <p className="text-xs text-destructive">{lineErrs.description}</p>}
                      </div>
                      <div className="px-3 py-2 space-y-1">
                        <span className="text-xs text-muted-foreground sm:hidden">Qty</span>
                        <Input
                          type="number"
                          inputMode="numeric"
                          min={1}
                          step={1}
                          placeholder="1"
                          value={line.quantity}
                          onChange={e => updateLine(idx, { quantity: e.target.value })}
                          aria-invalid={!!lineErrs.quantity}
                          disabled={isBusy}
                        />
                        {lineErrs.quantity && <p className="text-xs text-destructive">{lineErrs.quantity}</p>}
                      </div>
                      <div className="px-3 py-2 space-y-1">
                        <span className="text-xs text-muted-foreground sm:hidden">Unit price ({currencySymbol.trim() || currency})</span>
                        {/* Use a text box. Some browsers read "9,50" in a
                            number box as 950, and the mouse wheel changes the
                            number. The amount is in units of the currency. */}
                        <Input
                          type="text"
                          inputMode="decimal"
                          placeholder="25.00"
                          aria-label={`Line ${idx + 1} unit price in ${currency}`}
                          value={line.unitAmount}
                          onChange={e => updateLine(idx, { unitAmount: e.target.value })}
                          aria-invalid={!!lineErrs.unitAmount}
                          disabled={isBusy}
                        />
                        {lineErrs.unitAmount
                          ? <p className="text-xs text-destructive">{lineErrs.unitAmount}</p>
                          : <p className="text-xs text-muted-foreground">= {formatCents(totalCents, currency)}</p>}
                      </div>
                      <div className="col-span-2 sm:col-span-1 px-3 py-2 flex justify-end sm:justify-center">
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon"
                          aria-label={`Remove line ${idx + 1}`}
                          onClick={() => removeLine(idx)}
                          disabled={isBusy || lines.length === 1}
                        >
                          <Trash2 size={14} />
                        </Button>
                      </div>
                    </div>
                    </div>
                  )
                })}
              </div>
            </div>
            <p className="text-xs text-muted-foreground">
              Tax is worked out from your tax settings when the invoice is finalized.
            </p>
          </div>

          {/* Service period (optional). Both days count, and the invoice shows
              them as its period. Leave both empty for a charge without one. */}
          <div className="space-y-2">
            <Label>Service period (optional)</Label>
            <div className="flex flex-wrap items-center gap-2">
              <Input
                type="date"
                aria-label="Service period start"
                className="w-auto"
                value={periodStart}
                onChange={e => setPeriodStart(e.target.value)}
                disabled={isBusy}
              />
              <span className="text-sm text-muted-foreground">to</span>
              <Input
                type="date"
                aria-label="Service period end"
                className="w-auto"
                value={periodEnd}
                onChange={e => setPeriodEnd(e.target.value)}
                disabled={isBusy}
              />
            </div>
            <p className="text-xs text-muted-foreground">Both dates inclusive. Leave blank for a one-off charge with no period.</p>
            {errors.period && <p className="text-xs text-destructive">{errors.period}</p>}
          </div>

          {/* Memo */}
          <div className="space-y-2">
            <Label htmlFor="composer-memo">Memo (optional)</Label>
            <Textarea
              id="composer-memo"
              placeholder="Notes for the customer — appears on the invoice PDF."
              value={memo}
              onChange={e => setMemo(e.target.value)}
              maxLength={2000}
              disabled={isBusy}
            />
          </div>

          <Separator />

          {/* The sum of the lines, without tax. Tax is worked out when the
              invoice is finalized, and depends on the account's settings. Do
              not show an estimate here, because it could be wrong. */}
          <div className="space-y-2">
            <div className="flex items-center justify-between">
              <span className="text-sm text-muted-foreground">Subtotal</span>
              <span className="text-sm font-medium text-foreground">{formatCents(subtotalCents, currency)}</span>
            </div>
            <div className="flex items-center justify-between">
              <span className="text-sm text-muted-foreground">Tax</span>
              <span className="text-sm text-muted-foreground">Calculated at finalize</span>
            </div>
            <div className="flex items-center justify-between border-t border-border pt-2">
              <span className="text-sm font-semibold text-foreground">Total (before tax)</span>
              <span className="text-sm font-semibold text-foreground">{formatCents(subtotalCents, currency)}</span>
            </div>
          </div>

          {errors.form && (errors.noAnswer ? (
            // The invoice may have been made, so do not show this as an error
            // (lib/errorCopy).
            <Callout tone="amber" title={NO_ANSWER_TITLE} role="status">{errors.form}</Callout>
          ) : (
            <div className="rounded-md border border-destructive/30 bg-destructive/5 px-3 py-2 text-sm text-destructive">
              {errors.form}
            </div>
          ))}
        </div>

        <DialogFooter>
          <Button type="button" variant="outline" onClick={onClose} disabled={isBusy}>
            Cancel
          </Button>
          <Button
            type="button"
            variant="outline"
            onClick={() => submit('draft')}
            disabled={isBusy || paymentTermDays === undefined}
          >
            {submitting === 'draft'
              ? <><Loader2 size={14} className="animate-spin mr-2" />Saving draft...</>
              : 'Save draft'}
          </Button>
          <Button type="button" onClick={askToSend} disabled={isBusy || paymentTermDays === undefined}>
            {submitting === 'send'
              ? <><Loader2 size={14} className="animate-spin mr-2" />Finalizing...</>
              : send.button}
          </Button>
        </DialogFooter>
      </DialogContent>

      <AlertDialog open={confirmSend} onOpenChange={(open) => { if (!open && !isBusy) setConfirmSend(false) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{send.title}</AlertDialogTitle>
            <AlertDialogDescription>
              {formatCents(subtotalCents, currency)} before tax to {customer.display_name}.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <div className="space-y-2 text-sm text-muted-foreground">
            {send.lines.map(line => <p key={line}>{line}</p>)}
          </div>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={isBusy}>Back</AlertDialogCancel>
            <AlertDialogAction onClick={() => submit('send')} disabled={isBusy}>
              {submitting === 'send' ? <><Loader2 size={14} className="animate-spin mr-1.5" />Finalizing…</> : send.action}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </Dialog>
  )
}

// PublicCostDashboardCard makes the link to the customer's cost page (ADR-031).
// The customer can open it, or put it into their own app, without an API key.
// Making a new link stops the old one at once.
//
// readOnly is set for an archived customer. A new link would stop the one that
// the customer uses, so it is a change like any other.
function PublicCostDashboardCard({ customerId, readOnly = false }: { customerId: string; readOnly?: boolean }) {
  const [latest, setLatest] = useState<{ token: string; public_url: string; page_url: string } | null>(null)
  const [rotating, setRotating] = useState(false)
  // Ask first. The page cannot tell whether there is a link already, because
  // only its hash is stored. A new one stops it at once, also where the
  // customer has put it into their app.
  const [confirmRotate, setConfirmRotate] = useState(false)

  const onRotate = async () => {
    setConfirmRotate(false)
    setRotating(true)
    try {
      const res = await api.rotateCostDashboardToken(customerId)
      setLatest(res)
      toast.success('Cost-dashboard URL rotated')
    } catch (err) {
      showApiError(err, 'Failed to rotate cost-dashboard token')
    } finally {
      setRotating(false)
    }
  }

  const copy = (s: string) => {
    void navigator.clipboard.writeText(s)
    toast.success('Copied')
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">Public cost-dashboard URL</CardTitle>
      </CardHeader>
      <CardContent className="space-y-3">
        <p className="text-xs text-muted-foreground">
          Generate a shareable URL the customer can embed in their own app to view their cycle cost
          breakdown without an API key, and a page to send them with their credit left. Rotation
          invalidates any previous URL immediately.
        </p>
        {latest ? (
          <div className="rounded-md border border-border bg-muted/50 p-3 space-y-2">
            <div className="flex items-center justify-between gap-2">
              <span className="text-xs text-muted-foreground">Credit page</span>
              <Button size="sm" variant="outline" onClick={() => copy(latest.page_url)} aria-label="Copy the credit page URL">Copy</Button>
            </div>
            <code className="block text-[11px] font-mono break-all text-foreground">{latest.page_url}</code>
            <p className="text-[11px] text-muted-foreground">
              Their credit left, and Buy credit when <strong>Smallest purchase from the credit page</strong> is set under Settings → Invoicing and Stripe is connected.
            </p>
            {/* Without an address for the customer's pages, the server sends
                only a path, as with the link below. */}
            {!/^https?:\/\//i.test(latest.page_url) && (
              <p className="text-[11px] text-amber-700 dark:text-amber-400">
                This is a path, not a full URL — your customer can't open it as-is. Set{' '}
                <code className="font-mono">HOSTED_INVOICE_BASE_URL</code> to your hosted invoice page's address and
                re-generate.
              </p>
            )}
            <div className="flex items-center justify-between gap-2 pt-2">
              <span className="text-xs text-muted-foreground">JSON URL</span>
              <Button size="sm" variant="outline" onClick={() => copy(latest.public_url)} aria-label="Copy the JSON URL">Copy</Button>
            </div>
            <code className="block text-[11px] font-mono break-all text-foreground">{latest.public_url}</code>
            {/* Without HARDCOUNT_API_BASE_URL the server sends only a path,
                which the customer cannot open. Say so here, where the operator
                copies it. Do not put this page's own address in front. The API
                usually has another one, and the link would look right but not
                work. */}
            {!/^https?:\/\//i.test(latest.public_url) && (
              <p className="text-[11px] text-amber-700 dark:text-amber-400">
                This is a path, not a full URL — your customer can't open it as-is. Set{' '}
                <code className="font-mono">HARDCOUNT_API_BASE_URL</code> to your public API origin and
                re-generate, or prefix the path with that origin yourself.
              </p>
            )}
            <p className="text-[11px] text-amber-700 dark:text-amber-400">
              Save these URLs now — Hardcount doesn't show them again after navigation. Re-rotate to mint new ones.
            </p>
          </div>
        ) : null}
        {!readOnly && (
          <Button onClick={() => setConfirmRotate(true)} disabled={rotating} size="sm">
            {rotating ? <><Loader2 size={14} className="animate-spin mr-2" />Rotating…</> : (latest ? 'Rotate again' : 'Generate URL')}
          </Button>
        )}
        <AlertDialog open={confirmRotate} onOpenChange={setConfirmRotate}>
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>Generate a new cost-dashboard URL?</AlertDialogTitle>
              <AlertDialogDescription>
                Any URL generated before for this customer stops working at once, including one embedded in their app. Send them the new one.
              </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel>Cancel</AlertDialogCancel>
              <AlertDialogAction onClick={onRotate}>Generate URL</AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>
      </CardContent>
    </Card>
  )
}
