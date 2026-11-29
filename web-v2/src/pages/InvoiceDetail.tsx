import { useState, useEffect, useMemo } from 'react'
import { StaleNotice } from '@/components/StaleNotice'
import { usePageTitle } from '@/hooks/usePageTitle'
import { useTenantSettings } from '@/hooks/useTenantSettings'
import { useParams, useNavigate, useSearchParams, Link } from 'react-router-dom'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { useForm } from 'react-hook-form'
import { zodResolver } from '@hookform/resolvers/zod'
import { z } from 'zod'
import { toast } from 'sonner'
import { invalidateMoneySurfaces } from '@/lib/invalidateMoney'
import { invoiceLineRate } from '@/lib/priceDisplay'
import { api, downloadPDF, formatCents, formatRate, formatLineQuantity, formatDateTime, formatTaxRate, getCurrencySymbol, dunningFinalStepNext, type DunningRun, type Invoice as ApiInvoice, type CreditNote } from '@/lib/api'
import { formatCivilPeriod, formatInvoiceDate, formatYMDInTZ, usageFilterEndYMD } from '@/lib/dates'
import { canIssueCreditNote, canRefundUnusedCredit } from '@/lib/creditNoteCeilings'
import { IssueCreditDialog } from '@/components/IssueCreditDialog'
import { RefundUnusedCreditDialog } from '@/components/RefundUnusedCreditDialog'
import { RecordLossAction } from '@/components/RecordLossAction'
import { CardRefundActions } from '@/components/CardRefundActions'
import { adjustmentNotes, cardPartState, returnedAnotherWayBadge } from '@/lib/creditNoteRefunds'
import { refundOutcome } from '@/lib/topupRefund'
import { newRetryKeys } from '@/lib/retryKeys'
import { pollIntervalForInvoice } from '@/lib/invoicePolling'
import { amountInputError, dollarsToWholeCents, wholeUnits } from '@/lib/priceInput'
import { collectOutcome, invoicePageOutcome, writeOffOutcome } from '@/lib/actionOutcomes'
import { showOutcome } from '@/lib/outcomeToast'
import { arrivalConfirm } from '@/lib/sellCredit'
import { InvoiceAttention } from '@/components/InvoiceAttention'
import { RecordedFromStripeTag, StripeRefundActions, StripeRefundLine } from '@/components/StripeRefundActions'
import { flaggedStripeRefunds } from '@/lib/stripeRefunds'
import { ActivityList, ActivityZone } from '@/components/ActivityList'
import { Callout } from '@/components/Callout'
import { collectionPausedNow, finalizeConfirmLines, genericActions, pickInvoiceNotice, writtenOffCardLine, writtenOffSubscriptionLine } from '@/lib/invoiceNotice'
import { creditLastsText, hasDocument, invoiceLabel, isUnpaidTopup, issueDates, paidCreditLastsText, sellerBlock, sellerMissing, showsActivity, topupCredit, SELLER_SETTINGS_PATH } from '@/lib/invoiceDocument'
import { authApi } from '@/lib/auth'
import { useAuth } from '@/contexts/AuthContext'
import { useNowResolver } from '@/hooks/useNow'
import { classifyError } from '@/lib/errorCopy'
import { useGetInvoice, useListInvoiceStripeRefunds } from '@/lib/gen/queries.gen'
import type { Invoice } from '@/lib/gen/schemas/invoice'
import type { InvoiceLineItem as LineItem } from '@/lib/gen/schemas/invoiceLineItem'
import { applyApiError, showApiError } from '@/lib/formErrors'
import { taxReasonLabel } from '@/lib/taxReasons'
import { DueBadge } from '@/components/DueBadge'
import { invoiceStatus } from '@/lib/statusLabels'
import { StatusBadge } from '@/components/StatusBadge'
import { cn } from '@/lib/utils'
import { creditNoteReasonLabel } from '@/lib/status'
import { cardLabel } from '@/lib/paymentMethodCopy'
import { invoiceAwaitingPayment, invoiceCanCollect, invoiceDueCents, invoicePaymentInFlight, invoiceShowsCollect, openForPayment } from '@/lib/invoiceTerminal'

import { Button } from '@/components/ui/button'
import { LoadError } from '@/components/LoadError'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Checkbox } from '@/components/ui/checkbox'
import { Separator } from '@/components/ui/separator'
import {
  Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import { TypedConfirmDialog } from '@/components/TypedConfirmDialog'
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

import { Loader2, Mail, CreditCard, Link2, RotateCw, RotateCcw, MoreHorizontal, Download, Eye, XCircle, Receipt, AlertOctagon, History, ArrowRight, FileX, ChevronRight } from 'lucide-react'
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem,
  DropdownMenuSeparator, DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { CopyButton } from '@/components/CopyButton'
import { DetailBreadcrumb } from '@/components/DetailBreadcrumb'
import { DetailSkeleton } from '@/components/ui/DetailSkeleton'
import { stripeKeyState } from '@/lib/stripeVerify'

// taxTerms is the one wording for whether an invoice's prices include tax,
// fixed when the invoice was created. It makes the amounts readable after the
// account's setting is switched.
function taxTerms(taxInclusive: boolean): string {
  return taxInclusive ? 'Prices include tax' : 'Prices exclude tax'
}

// showTaxTerms: on a draft, where lines are still added, and on any invoice
// whose summary shows a tax row (tax charged, reverse charge, or exempt): the
// same conditions as those rows. An invoice that charges no tax, such as one
// of an account on the default manual 0%, leaves it out.
function showTaxTerms(inv: {
  status: string; tax_amount_cents: number; tax_reverse_charge?: boolean; tax_exempt_reason?: string
}): boolean {
  const showsTaxRow = inv.tax_amount_cents > 0 || !!inv.tax_reverse_charge || !!inv.tax_exempt_reason
  return inv.status === 'draft' || showsTaxRow
}

// TaxReversedLine renders the "↳ Tax reversed $X (Stripe Tax)" sub-fact for a
// credit note, shared by the pre-payment and post-payment settlement blocks so
// the disclosure can't drift (pre-fix it lived only in the post-payment block,
// so unpaid-invoice adjustment CNs reversed tax with no on-screen disclosure).
function TaxReversedLine({ cn, currency }: { cn: CreditNote; currency: string }) {
  const taxReversed = cn.tax_amount_cents ?? 0
  if (taxReversed <= 0) return null
  const taxTxID = cn.tax_transaction_id
  return (
    <div
      className="text-[11px] mt-0.5 leading-snug pl-3 text-muted-foreground"
      title={taxTxID ? `Stripe Tax reversal: ${taxTxID}` : undefined}
    >
      {taxTxID
        ? `↳ Tax reversed ${formatCents(taxReversed, currency)} (Stripe Tax)`
        : `↳ Tax: ${formatCents(taxReversed, currency)} (no upstream provider)`}
    </div>
  )
}

const LINE_TYPE_LABELS: Record<string, string> = {
  base_fee: 'Base fee',
  usage: 'Usage',
  add_on: 'Add-on',
}

function formatLineType(raw: string): string {
  return LINE_TYPE_LABELS[raw] || raw.replace(/_/g, ' ').replace(/\b\w/g, c => c.toUpperCase())
}

// aggregateTaxByJurisdiction rolls up per-line-item tax amounts into a single
// row per jurisdiction, preserving insertion order so the UI is deterministic
// when two jurisdictions have identical contributions. Mirrors the PDF
// breakdown so invoice totals match between web view and PDF.
function aggregateTaxByJurisdiction(items: LineItem[]): { label: string; amount: number }[] {
  const order: string[] = []
  const totals = new Map<string, number>()
  for (const item of items) {
    const amount = item.tax_amount_cents || 0
    // Skip only zero-tax lines; INCLUDE negative-tax lines (the credit line of
    // a two-line plan-change invoice an earlier release wrote reverses tax on
    // the unused old slice — ADR-048 Phase C). Mirrors the PDF's `== 0` skip so the per-jurisdiction rows sum
    // to invoice.tax_amount_cents on both surfaces.
    if (amount === 0) continue
    const label = item.tax_jurisdiction || ''
    if (!label) continue
    if (!totals.has(label)) order.push(label)
    totals.set(label, (totals.get(label) || 0) + amount)
  }
  return order.map(label => ({ label, amount: totals.get(label) || 0 }))
}

const emailSchema = z.object({
  email: z.string().min(1, 'Email is required').email('Invalid email address'),
  // Comma-separated CC list (ADR-082). Cleared field = primary only;
  // server validates each address and caps at 10.
  additional_emails: z.string(),
})
type EmailFormData = z.infer<typeof emailSchema>

// Operator-readable names for the timeline's degraded-lane codes.
// One entry per lane the server can name (degrade() in
// internal/invoice/handler.go).
const LANE_LABELS: Record<string, string> = {
  audit: 'action history',
  credit_notes: 'credit notes',
  emails: 'customer notifications',
  dunning: 'payment recovery',
  disputes: 'disputes',
  charge_attempts: 'payment attempts',
  stripe_refunds: 'refunds made in Stripe',
  credit: 'the credit a top-up added',
}
const laneLabel = (lane: string): string => LANE_LABELS[lane] ?? lane

export default function InvoiceDetailPage() {
  const { id } = useParams<{ id: string }>()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [showVoidConfirm, setShowVoidConfirm] = useState(false)
  const [showFinalizeConfirm, setShowFinalizeConfirm] = useState(false)
  const [showCollectConfirm, setShowCollectConfirm] = useState(false)
  const [showRotatePublicTokenConfirm, setShowRotatePublicTokenConfirm] = useState(false)
  const [showEmailModal, setShowEmailModal] = useState(false)
  const [showCreditModal, setShowCreditModal] = useState(false)
  const [showRefundCredit, setShowRefundCredit] = useState(false)
  // Issue credit note's Idempotency-Keys. They live here, not in the dialog,
  // so closing and reopening it after a result unknown keeps the key.
  const [creditNoteKeys] = useState(newRetryKeys)
  // The refund's keys, kept as Issue credit note's are: a try after a result
  // unknown, from the dialog opened again, sends the same key.
  const [refundCreditKeys] = useState(newRetryKeys)
  const [showAddLineItem, setShowAddLineItem] = useState(false)
  const [pdfPreviewUrl, setPdfPreviewUrl] = useState<string | null>(null)

  useEffect(() => {
    return () => { if (pdfPreviewUrl) URL.revokeObjectURL(pdfPreviewUrl) }
  }, [pdfPreviewUrl])

  // Escape closes the PDF preview overlay (it is a hand-rolled modal, not
  // a base-ui Dialog, so it gets no focus/keyboard handling for free).
  useEffect(() => {
    if (!pdfPreviewUrl) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') { URL.revokeObjectURL(pdfPreviewUrl); setPdfPreviewUrl(null) }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [pdfPreviewUrl])

  // Generated react-query hook from api/openapi.yaml. The hook key is
  // `getGetInvoiceQueryKey(id)` (also exported), but we keep the
  // existing `['invoice', id]` shape for invalidations elsewhere in
  // this file. Both work — react-query keys are content-addressed.
  //
  // refetchInterval polls based on transient invoice state — see
  // pollIntervalForInvoice. Operator stays on this page after clicking
  // Pay/Retry; webhook arrives → next tick refetches → UI flips
  // "Processing" → "Paid" without manual refresh. Returns false on
  // terminal states so paid/voided invoices don't keep polling
  // forever.
  const { data: invoiceData, isLoading, error: loadError, refetch } = useGetInvoice(id!, {
    query: {
      queryKey: ['invoice', id],
      refetchInterval: (query) => pollIntervalForInvoice(query.state.data?.invoice as ApiInvoice | undefined),
    },
  })

  const invoice = invoiceData?.invoice
  const lineItems: LineItem[] = invoiceData?.line_items ?? []

  // Lines sharing a meter mean the drill-down cannot be exact: the filter
  // scopes to customer + meter + period, so when several prices rate
  // the same meter (the multi-dimensional case — input vs output tokens) every
  // one of those lines resolves to the same event set. Counting them lets the
  // link say which it is instead of hedging on every invoice.
  const linesPerMeter = useMemo(() => {
    const n: Record<string, number> = {}
    for (const l of lineItems) {
      if (l.line_type === 'usage' && l.meter_id) n[l.meter_id] = (n[l.meter_id] ?? 0) + 1
    }
    return n
  }, [lineItems])

  // usageEventsHref deep-links a usage line to the events that produced it.
  //
  // Only usage lines qualify: meter_id is stamped by the billing engine on
  // those alone, and a base fee or tax line has no events behind it to show.
  //
  // Scope is meter + customer + period, not the labels of the line's price
  // (its dimension_match). That makes the link exact for a meter with one
  // price and a superset otherwise.
  const usageEventsHref = (item: LineItem): string | null => {
    if (item.line_type !== 'usage' || !item.meter_id || !invoice) return null
    const startISO = item.billing_period_start || invoice.billing_period_start
    const endISO = item.billing_period_end || invoice.billing_period_end
    if (!startISO || !endISO) return null
    const tz = invoice.billing_timezone
    const params = new URLSearchParams({
      customer: invoice.customer_id,
      meter: item.meter_id,
      range: 'custom',
      from: formatYMDInTZ(startISO, tz),
      to: usageFilterEndYMD(startISO, endISO, tz),
    })
    return `/usage?${params.toString()}`
  }

  const { data: customer } = useQuery({
    queryKey: ['customer', invoice?.customer_id],
    queryFn: () => api.getCustomer(invoice!.customer_id),
    enabled: !!invoice?.customer_id,
  })

  const { data: subscription } = useQuery({
    queryKey: ['subscription', invoice?.subscription_id],
    queryFn: () => api.getSubscription(invoice!.subscription_id),
    enabled: !!invoice?.subscription_id,
  })

  // The invoice's "now", for Due in N days, Past due and "since X ago". It is
  // asked again on each render, so an invoice left open turns Past due when
  // its due time passes. While it is not known (the invoice has not loaded),
  // the badges show the stored status only.
  const now = useNowResolver()(invoice)

  const { data: creditNotesData } = useQuery({
    queryKey: ['invoice-credit-notes', id],
    queryFn: async () => {
      // Every note of the invoice, all pages.
      const cn = await api.listInvoiceCreditNotes(id!)
      // Fetch unfiltered: the money SUMMARY wants issued-only (a draft has
      // reduced nothing yet), but the allocation CAPS must count every
      // non-voided note, because that is what the server counts. Filtering
      // to issued here made the dialog's ceilings disagree with the API —
      // a draft holding a card refund was invisible to `max` while the
      // server was already subtracting it.
      return cn.data || []
    },
    enabled: !!id,
  })
  const allCreditNotes = creditNotesData ?? []
  // Money summary: only notes that actually took effect.
  const creditNotes = allCreditNotes.filter(n => n.status === 'issued')
  // Allocation ceilings: mirrors the server, which skips only voided.
  const capCreditNotes = allCreditNotes.filter(n => n.status !== 'voided')

  // Timeline shares the invoice's polling cadence — both surfaces
  // change in lock-step (webhook lands → invoice state flips +
  // timeline gains a row). Polling the invoice without polling the
  // timeline would surface "Paid" in the header while the activity
  // log still shows the older state.
  const { data: timelineData } = useQuery({
    queryKey: ['invoice-timeline', id],
    queryFn: () => api.getPaymentTimeline(id!),
    enabled: !!id && !!invoice && showsActivity(invoice),
    refetchInterval: pollIntervalForInvoice(invoice as ApiInvoice | undefined),
  })
  // ONE lane (ADR-104): every row is dated when its fact took effect.
  const timeline = timelineData?.events ?? []
  // Each row as the activity line standard words it (ADR-128), in the
  // server's order.
  const timelineLines = timeline.flatMap(e => (e.line ? [e.line] : []))
  // Lane-degradation disclosure: the server names any side-source
  // (credit notes, emails, payment events, payment recovery) whose
  // fetch failed — without the banner, a timeline missing its dunning
  // rows is indistinguishable from an invoice that never saw dunning.
  const timelineDegraded = timelineData?.degraded ?? []
  const timelineTruncated = timelineData?.truncated ?? false

  // Payment-method snapshot serves three purposes on this page:
  //   1. The success-state card on paid invoices (brand •••• last4).
  //   2. The Collect payment button's disabled state — when no PM is
  //      ready, charging will fail, so the button gates on
  //      paymentSetup.setup_status === 'ready'. Mirrors the disable-
  //      with-tooltip pattern Hardcount uses for Finalize-on-tax-failure.
  //   3. The Finalize confirmation on a draft, which says whether the
  //      card on file is charged or the customer is emailed for one.
  //
  // Fetched whenever the invoice exists so the button and the
  // confirmation have data before render. v1 caveat on the success card: uses
  // the customer's CURRENT default method, which may differ from what
  // was actually charged (deferred — needs a schema migration to
  // snapshot brand+last4 onto the invoice at payment time).
  // Canonical PM check post-cleanup: list payment_methods for the
  // customer and look for a default-flagged row. Replaces the legacy
  // setup_status='ready' check that polled the dropped
  // customer_payment_setups summary table.
  const { data: paymentMethodsList } = useQuery({
    queryKey: ['customer-payment-methods', invoice?.customer_id],
    queryFn: () => api.listCustomerPaymentMethods(invoice!.customer_id),
    enabled: !!invoice?.customer_id,
  })
  const defaultCard = (paymentMethodsList?.data ?? []).find(pm => pm.is_default)
  const hasPaymentMethod = !!defaultCard

  // Dunning runs + operator-context (diagnosis/resolution) card. Shown
  // only when the invoice is in an actionable mid-flight state — the
  // operator can still influence outcome by retrying tax, attaching a
  // PM, or charging. Hidden on:
  //   - draft (no PaymentIntent exists; diagnosis is a category error)
  //   - paid (resolved)
  //   - voided (operator cancelled — no further collection context)
  //   - uncollectible (operator wrote off as bad debt — Stripe parity
  //     says further diagnosis/resolution framing contradicts the
  //     terminal decision and confuses the page)
  // Tax pending always shows (independent of status — tax can
  // block finalize on draft, or appear on a finalized invoice).
  const showOperatorContext =
    invoice?.tax_status === 'pending' ||
    (!!invoice && invoiceAwaitingPayment(invoice))
  const { data: dunningRunsData } = useQuery({
    queryKey: ['invoice-dunning-runs', id],
    queryFn: () => api.listDunningRuns(`invoice_id=${id}`).then(r => r.data || []),
    enabled: !!id && !!showOperatorContext,
  })
  // Active run when one exists; otherwise the ESCALATED run — hiding the
  // run the moment recovery gives up made the Diagnostic row vanish at
  // exactly the point the operator most needs to see it (2026-07-22
  // audit, P1-4). Resolved runs stay hidden: the invoice settled.
  const activeDunningRun =
    (dunningRunsData ?? []).find(r => r.state === 'active') ??
    (dunningRunsData ?? []).find(r => r.state === 'escalated')

  const { data: settings, isSuccess: settingsLoaded } = useTenantSettings()

  // Server config (SMTP + PAYMENT_UPDATE_URL): whether "Email a payment-method
  // link" on a written-off invoice can really send, and whether the Finalize
  // confirmation on a draft may promise the no-card email. Read only for those.
  const { data: whoami } = useQuery({
    queryKey: ['whoami'],
    queryFn: () => authApi.whoami(),
    enabled: invoice?.status === 'uncollectible' || invoice?.status === 'draft',
    staleTime: Infinity,
  })

  // Whether Stripe is connected in this mode, for the Finalize confirmation:
  // without it no card is charged and none can be added online. Same query
  // key as Settings, so connecting Stripe there refreshes it.
  const { user } = useAuth()
  const { data: stripeCreds } = useQuery({
    queryKey: ['stripe-credentials'],
    queryFn: () => api.listStripeCredentials(),
    enabled: invoice?.status === 'draft' && !!user,
  })
  // A key Stripe refused charges nothing, so it isn't connected.
  const stripeConnected = stripeCreds && user ? stripeKeyState(stripeCreds.data, user.livemode) === 'connected' : undefined

  // Refunds made in Stripe outside Hardcount (ADR-134), for the notice's
  // Record / Attach / Dismiss buttons. Read only when the notice can carry
  // one: its own reason, or a payment anomaly, whose notice names a flagged
  // refund but keeps the anomaly's reason (withRefundedInStripe).
  const attentionReason = invoice?.attention?.reason
  const { data: stripeRefundsData } = useListInvoiceStripeRefunds(id!, undefined, {
    query: {
      queryKey: ['invoice-stripe-refunds', id],
      enabled: !!id && (attentionReason === 'refunded_in_stripe' || attentionReason === 'payment_anomaly'),
    },
  })
  const flaggedRefunds = flaggedStripeRefunds(stripeRefundsData?.data)
  const lossAction = invoice?.attention?.actions?.find(a => a.code === 'record_dispute_loss')

  const invalidateAll = () => {
    queryClient.invalidateQueries({ queryKey: ['invoice', id] })
    queryClient.invalidateQueries({ queryKey: ['invoice-stripe-refunds', id] })
    queryClient.invalidateQueries({ queryKey: ['credit-notes'] })
    queryClient.invalidateQueries({ queryKey: ['invoice-credit-notes', id] })
    queryClient.invalidateQueries({ queryKey: ['invoice-timeline', id] })
    queryClient.invalidateQueries({ queryKey: ['invoices'] })
    // Cross-page caches that surface this invoice. Dashboard recent
    // invoices renders status/payment_status/amount for the most
    // recent rows; CustomerDetail's overview returns recent_invoices
    // for the same set; SubscriptionDetail's invoices tab is keyed
    // per-sub. Without these, finalizing or voiding here left the
    // dashboard / customer / sub pages on stale state.
    queryClient.invalidateQueries({ queryKey: ['dashboard-recent-invoices'] })
    queryClient.invalidateQueries({ queryKey: ['dashboard-overview'] })
    if (invoice?.customer_id) {
      queryClient.invalidateQueries({ queryKey: ['customer-overview', invoice.customer_id] })
    }
    if (invoice?.subscription_id) {
      queryClient.invalidateQueries({ queryKey: ['subscription-invoices', invoice.subscription_id] })
    }
    // Credits issued from this page land on the customer's balance —
    // refresh every balance-bearing family too (2026-07-21 audit).
    invalidateMoneySurfaces(queryClient, { customerId: invoice?.customer_id, invoiceId: id })
  }

  const finalizeMutation = useMutation({
    mutationFn: () => api.finalizeInvoice(id!),
    onSuccess: () => { invalidateAll(); setShowFinalizeConfirm(false); toast.success(`Invoice ${invoice?.invoice_number} finalized`) },
    onError: (err) => { setShowFinalizeConfirm(false); showApiError(err, 'Failed to finalize') },
  })

  const voidMutation = useMutation({
    mutationFn: () => api.voidInvoice(id!),
    onSuccess: () => {
      invalidateAll()
      setShowVoidConfirm(false)
      if (invoice) showOutcome(invoicePageOutcome('voided', invoice))
    },
    onError: (err) => showApiError(err, 'Failed to void'),
  })

  const collectMutation = useMutation({
    mutationFn: () => api.collectPayment(id!),
    // The returned invoice says what happened — paid outright (card or
    // credit), still confirming, or an outcome recorded during the call.
    onSuccess: (updated) => { invalidateAll(); setShowCollectConfirm(false); showOutcome(collectOutcome(updated)) },
    // A refusal means nothing was charged; "Couldn't charge" says that and
    // no more. No answer, a bare 5xx, or Stripe never answering gets "result
    // unknown" from errorToast, since the card may have been charged.
    // The page reloads either way: a failed request can still leave a change,
    // such as the credit applied before a settle that answered 409
    // concurrent_change, so the amount due shown may be stale.
    onError: (err) => { invalidateAll(); setShowCollectConfirm(false); showApiError(err, "Couldn't charge") },
  })

  // No-payment-method nudge: re-send the SAME setup-link email the engine sent
  // at finalize (Stripe Checkout in setup mode → add a card → engine
  // auto-charges). Goes straight to the customer's email — no recipient modal,
  // unlike the hosted-invoice "pay" email behind setShowEmailModal.
  //
  // Two buttons send it — "Resend setup link" on the payment notice and
  // "Email a payment-method link" on the written-off notice — so the caller
  // passes the failure title that matches the button the operator pressed.
  // The variable is the failure title; the request itself needs nothing.
  const resendSetupLinkMutation = useMutation<Awaited<ReturnType<typeof api.resendSetupLink>>, Error, string>({
    mutationFn: () => api.resendSetupLink(id!),
    onSuccess: () => toast.success('Setup link emailed to the customer'),
    onError: (err, failureTitle) => showApiError(err, failureTitle),
  })

  // Stripe-parity operator actions on finalized / uncollectible invoices.
  // markUncollectibleMutation halts dunning + flips status to bad debt.
  // recordPaymentMutation accepts an operator-recorded out-of-band payment
  // (cheque, wire, cash) — works on both finalized-unpaid AND uncollectible
  // (the Stripe "we wrote it off but they paid after all" recovery path).
  const [showMarkUncollectibleConfirm, setShowMarkUncollectibleConfirm] = useState(false)
  const [showRecordPaymentDialog, setShowRecordPaymentDialog] = useState(false)
  const [recordPaymentNote, setRecordPaymentNote] = useState('')

  // Sell credit lands here with the confirm for the way the customer pays
  // already open (?next=, lib/sellCredit): that confirm is the one place
  // money or an email moves. Read once, then dropped from the address. The
  // email form needs the customer's address, so it waits for the customer.
  const [searchParams, setSearchParams] = useSearchParams()
  const next = searchParams.get('next')
  useEffect(() => {
    if (next === null || !invoice) return
    const confirm = arrivalConfirm(next, invoice)
    if (confirm === 'email' && !customer) return
    if (confirm === 'email') setShowEmailModal(true)
    if (confirm === 'collect') setShowCollectConfirm(true)
    if (confirm === 'record') setShowRecordPaymentDialog(true)
    setSearchParams(p => { p.delete('next'); return p }, { replace: true })
  }, [next, invoice, customer, setSearchParams])
  // Writing an invoice off and stopping the subscription are two decisions,
  // not one (ADR-112 — the same split the dunning policy now makes). The
  // dialog offers both; this is the second, defaulted OFF because a write-off
  // must not silently change what a live subscription bills.
  const [pauseSubOnWriteOff, setPauseSubOnWriteOff] = useState(false)
  // Only offerable when there IS a subscription still collecting: a one-off
  // invoice has none, a canceled sub refuses the pause outright
  // (SetPauseCollection rejects terminal rows), and an already-paused one has
  // nothing to pause.
  const canPauseSubOnWriteOff = Boolean(
    subscription &&
    subscription.status !== 'canceled' &&
    !subscription.pause_collection
  )
  const markUncollectibleMutation = useMutation({
    mutationFn: async () => {
      await api.markInvoiceUncollectible(id!)
      if (!(pauseSubOnWriteOff && canPauseSubOnWriteOff && invoice?.subscription_id)) {
        return 'not_requested' as const
      }
      // Sequential, not parallel: the write-off is the decision being
      // confirmed, and pausing a subscription whose write-off failed would
      // stop billing for nothing. A pause failure is not thrown: the
      // write-off HAS happened by then, so onError's "failed" would misstate
      // it. writeOffOutcome reports both facts in one warning instead.
      try {
        await api.pauseSubscriptionCollection(invoice.subscription_id, { behavior: 'keep_as_draft' })
        return 'paused' as const
      } catch {
        return 'failed' as const
      }
    },
    onSuccess: (pause) => {
      invalidateAll()
      const subId = invoice?.subscription_id
      // The pause changed the subscription. This page's written-off notice
      // and the subscription page both read ['subscription', id]; without
      // this they kept showing it as still billing.
      if (pause === 'paused' && subId) {
        queryClient.invalidateQueries({ queryKey: ['subscription', subId] })
        queryClient.invalidateQueries({ queryKey: ['subscription-preview', subId] })
        queryClient.invalidateQueries({ queryKey: ['subscription-activity-timeline', subId] })
        queryClient.invalidateQueries({ queryKey: ['subscriptions'] })
      }
      setShowMarkUncollectibleConfirm(false)
      setPauseSubOnWriteOff(false)
      const outcome = writeOffOutcome(invoice?.invoice_number ?? '', pause)
      showOutcome(outcome, outcome.openSubscription && subId
        ? { label: 'Open subscription', onClick: () => navigate(`/subscriptions/${subId}`) }
        : undefined)
    },
    onError: (err) => showApiError(err, 'Failed to mark uncollectible'),
  })
  const recordPaymentMutation = useMutation({
    mutationFn: () => api.recordOfflineInvoicePayment(id!, { note: recordPaymentNote.trim() || undefined }),
    onSuccess: () => {
      invalidateAll()
      setShowRecordPaymentDialog(false)
      setRecordPaymentNote('')
      if (invoice) showOutcome(invoicePageOutcome('payment_recorded', invoice))
    },
    onError: (err) => showApiError(err, 'Failed to record payment'),
  })

  const rotatePublicTokenMutation = useMutation({
    mutationFn: () => api.rotateInvoicePublicToken(id!),
    onSuccess: () => {
      invalidateAll()
      setShowRotatePublicTokenConfirm(false)
      toast.success('Public link rotated — previous URL no longer works')
    },
    onError: err => showApiError(err, 'Failed to rotate public link'),
  })

  const retryTaxMutation = useMutation({
    mutationFn: () => api.retryInvoiceTax(id!),
    onSuccess: (updated) => {
      invalidateAll()
      if (updated.tax_status === 'ok') {
        toast.success('Tax recalculated successfully')
      } else {
        toast.message('Tax still not calculated', {
          description: 'The notice above the invoice shows why.',
        })
      }
    },
    // A failed retry saves no tax, but it can still change the page: a try
    // whose finalize failed is counted (the retry count and the next retry
    // time move), and a 409 can mean another retry finalized the invoice
    // meanwhile. Reload so the page shows the invoice as it is now.
    onError: err => { invalidateAll(); showApiError(err, 'Failed to retry tax') },
  })

  const acting = finalizeMutation.isPending || voidMutation.isPending || collectMutation.isPending || rotatePublicTokenMutation.isPending

  // Build the shareable hosted-invoice URL for clipboard copy. Uses the
  // dashboard origin — deployments that serve the dashboard and the
  // hosted page on separate domains should set VITE_HOSTED_INVOICE_BASE_URL.
  const hostedInvoiceBase = import.meta.env.VITE_HOSTED_INVOICE_BASE_URL || window.location.origin
  const publicInvoiceURL = invoice?.public_token ? `${hostedInvoiceBase}/invoice/${invoice.public_token}` : ''

  const copyPublicLink = async () => {
    if (!publicInvoiceURL) return
    try {
      await navigator.clipboard.writeText(publicInvoiceURL)
      toast.success('Public link copied to clipboard')
    } catch {
      toast.error('Failed to copy — you can select the URL manually')
    }
  }

  const loading = isLoading
  const error = loadError instanceof Error ? loadError.message : loadError ? String(loadError) : null

  // An unpaid top-up has no number until its payment issues it, and keeps
  // none once withdrawn.
  const pageTitle = invoice ? invoiceLabel(invoice) : undefined
  usePageTitle(pageTitle)

  if (loading) {
    return <DetailSkeleton to="/invoices" parentLabel="Invoices" />
  }

  // Not found is an answer, not a failure: no Retry (it would find nothing
  // again) and not the server's raw "invoice could not be found".
  if (error && classifyError(loadError) === 'notfound') {
    return (
      <div className="flex flex-col items-center px-6 py-16 text-center">
        <FileX size={20} className="mb-2 text-muted-foreground" aria-hidden />
        <p className="text-sm font-medium text-foreground">Invoice not found</p>
        <p className="mt-1 max-w-sm text-sm text-muted-foreground">
          It may be in the other mode (test or live), or the link may be wrong.
        </p>
        <Button size="sm" variant="outline" className="mt-3" render={<Link to="/invoices" />}>
          Go to Invoices
        </Button>
      </div>
    )
  }

  // A failed refresh after a load keeps the page (StaleNotice below);
  // only a page that never loaded becomes the error screen.
  if (error && !invoiceData) {
    return <LoadError what="this invoice" error={loadError} onRetry={() => refetch()} className="py-16" />
  }

  if (!invoice) {
    return <p className="text-sm text-muted-foreground py-16 text-center">Invoice not found</p>
  }

  const seller = sellerBlock(invoice, settings)
  const noSeller = sellerMissing(invoice, settings, settingsLoaded)
  const dates = issueDates(invoice, (iso) => formatInvoiceDate(iso, invoice.billing_timezone))
  const notice = pickInvoiceNotice(invoice)
  // The two recovery items in the actions menu. Record offline payment also
  // serves a write-off (ADR-110: money that already arrived is recorded).
  // Mark uncollectible is also shown while a charge is unclear (payment_status
  // unknown: Stripe has not confirmed the charge yet), the one action allowed
  // then.
  const showRecordOffline = invoiceCanCollect(invoice) || invoice.status === 'uncollectible'
  const showMarkUncollectible = invoiceAwaitingPayment(invoice)
  const showRetryTax = invoice.status === 'draft' && !!invoice.tax_calculation_id && !invoice.tax_transaction_id
  // Hidden on a draft (not issued yet) and a voided invoice (cancelled), and
  // while the payment is unresolved: the server refuses all three, because
  // the email asks the customer to pay (and while the payment is unresolved
  // the hosted page shows no Pay button). Offering it is discovery-by-failure.
  // An unpaid top-up is the one draft that is sent: its email is its pay link.
  const sendable = invoice.status !== 'draft' || openForPayment(invoice)
  const showEmailInvoice = sendable && invoice.status !== 'voided' && invoicePaymentInFlight(invoice) === null
  const showCopyLink = !!invoice.public_token && sendable
  // An unpaid top-up is a draft its payment issues. Voiding it withdraws the
  // offer (same request, its own words), and it has no PDF until it is paid.
  const unpaidTopup = isUnpaidTopup(invoice)
  // While its charge is being confirmed the server refuses every action on
  // a top-up, Withdraw included.
  const topupChargeInFlight = unpaidTopup && invoicePaymentInFlight(invoice) !== null
  // What a top-up sells: its credit and how long it lasts.
  const credit = invoice.billing_reason === 'topup' ? topupCredit(lineItems) : null

  return (
    <>
      <DetailBreadcrumb to="/invoices" parentLabel="Invoices" currentLabel={pageTitle} />
      {loadError && <StaleNotice what="this invoice" onRetry={() => refetch()} />}

      {/* Header */}
      <div className="flex flex-wrap items-start justify-between gap-x-4 gap-y-3 mb-6">
        <div className="min-w-0">
          <div className="flex items-center gap-2">
            <h1 className="text-2xl font-semibold text-foreground">{pageTitle}</h1>
          </div>
          <div className="flex items-center gap-1.5 mt-1">
            <span className="text-xs font-mono text-muted-foreground">{invoice.id}</span>
            <CopyButton text={invoice.id} />
          </div>
          {/* Draft hint — orients operators on the next step. Drafts have
              no PaymentIntent yet, so payment_status is misleading; the
              page hides that pill (see status-badge block below) and
              points at Finalize as the next action. */}
          {invoice.status === 'draft' && (
            <p className="text-xs text-muted-foreground mt-1">
              {topupChargeInFlight
                ? "Top-up — Hardcount is checking its charge with Stripe. Nothing else can be done to it until Stripe answers."
                : unpaidTopup
                  ? 'Top-up — issued when it is paid.'
                  : 'Draft invoice — finalize to issue and begin collection.'}
            </p>
          )}
        </div>
        {/* Action surface — Stripe / Linear / Vercel dashboard pattern.
            One primary CTA per state + an overflow menu ⋯ for everything
            else. Replaces the prior 8-10 buttons flowing across the
            header which crowded the page and obscured the next action.

            Draft is the exception: Add line item is an inline EDIT
            action (mutating the line items table just below); keeping
            it as a flat header button preserves the "you're editing
            this draft" affordance. Everything else sits in the
            overflow. */}
        <div className="flex flex-wrap items-center gap-2">
          <Button variant="outline" size="sm"
            onClick={() => navigate(`/audit-log?resource_type=invoice&resource_id=${invoice.id}`)}>
            <History size={14} className="mr-1.5" />
            Audit log
          </Button>
          {/* Only a draft you created takes lines. A subscription's draft
              keeps billing's lines and tax, and the server refuses a line
              on it (409 invoice_not_manual). */}
          {invoice.status === 'draft' && (!invoice.billing_reason || invoice.billing_reason === 'manual') && (
            <Button variant="outline" size="sm" onClick={() => setShowAddLineItem(true)} disabled={acting}>
              Add line item
            </Button>
          )}

          {/* Primary CTA — the state-specific "next step." Operators
              should see one obvious green action. Other actions
              (including secondary destructive ones like Void) live
              behind the overflow menu. */}
          {/* A top-up is issued by its payment: the server refuses Finalize. */}
          {invoice.status === 'draft' && !unpaidTopup && (() => {
            // Server gates Finalize when tax_status != 'ok'. Mirror
            // the gate on the UI so operators see the constraint
            // before clicking. Stripe Dashboard does the same.
            const taxBlocked = invoice.tax_status === 'pending'
            if (!taxBlocked) {
              return (
                <Button size="sm" onClick={() => setShowFinalizeConfirm(true)} disabled={acting}>
                  {finalizeMutation.isPending ? <><Loader2 size={14} className="animate-spin mr-1.5" />Finalizing…</> : 'Finalize'}
                </Button>
              )
            }
            const reason = invoice.tax_status === 'pending'
              ? 'Tax is still being calculated, and Hardcount keeps retrying. You can finalize once it\'s done.'
              : 'Tax calculation has failed after retries. Resolve the customer billing profile or retry tax before finalizing.'
            return (
              <Tooltip>
                <TooltipTrigger render={<span className="inline-block cursor-not-allowed" />}>
                  <Button size="sm" disabled>Finalize</Button>
                </TooltipTrigger>
                <TooltipContent>{reason}</TooltipContent>
              </Tooltip>
            )
          })()}

          {/* No card → no collect. A greyed-out primary next to the
              banner's active primary was competing noise; the banner owns
              the next step (2026-07-22 audit, P3-2 — Stripe hides the
              collect action when it cannot run). A below-minimum invoice
              keeps it: Collect applies the credit balance there, which
              needs no card. */}
          {/* Not on a card the bank refused for good: the server refuses that
              charge (#966), and the notice offers Update payment method. */}
          {invoiceShowsCollect(invoice, hasPaymentMethod, invoice.attention?.reason) && invoice.attention?.code !== 'payment.card_refused' && (
            <Button size="sm" onClick={() => setShowCollectConfirm(true)} disabled={acting}>
              {collectMutation.isPending ? <><Loader2 size={14} className="animate-spin mr-1.5" />Collecting…</> : 'Collect payment'}
            </Button>
          )}

          {/* Terminal states default to Download PDF as the visible
              primary — the most common operator action when the
              invoice is settled is "give me the receipt." Keeps the
              header from collapsing to a single ⋯ trigger which
              feels empty. */}
          {(invoice.status === 'paid' || invoice.status === 'voided' || invoice.status === 'uncollectible') && hasDocument(invoice) && (
            <Button size="sm" onClick={() => downloadPDF(invoice.id, invoiceLabel(invoice))}>
              <Download size={14} className="mr-1.5" />
              Download PDF
            </Button>
          )}

          {/* Overflow menu — everything else. Ordered by frequency of
              use within each group, with the destructive Void at the
              bottom under a separator (Stripe / Linear / GitHub
              convention for destructive actions in menus).

              Items are grouped by intent:
                1. Recovery / state-change (Record payment, Mark
                   Uncollectible) — operator drives the invoice
                   toward a terminal state.
                2. Customer-facing (Email, Copy Link, Rotate) —
                   surfaces or sends to the customer.
                3. Document (Preview PDF, Download PDF, Issue Credit) —
                   reference + bookkeeping actions.
                4. Destructive (Void) — last, separated.

              The menu always renders (even on draft where most rows
              are hidden) so the trigger position stays stable. */}
          <DropdownMenu>
            <DropdownMenuTrigger render={<Button variant="outline" size="sm" disabled={acting} aria-label="More invoice actions" />}>
              <MoreHorizontal size={16} />
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-56">
              {/* Drafts with a tax calculation can refresh it here. The
                  attention banner offers Retry tax only while tax is
                  pending/failed — but finalize also refuses a draft whose
                  SUCCESSFUL calculation has expired at the provider (90 days),
                  with "retry tax to refresh, then finalize". That draft has
                  no banner, so without this item the toast names a remedy
                  the page nowhere offers. The server gates misuse: a fresh
                  calculation answers with a clear 409. */}
              {showRetryTax && (
                <DropdownMenuItem onClick={() => retryTaxMutation.mutate()} disabled={acting || retryTaxMutation.isPending}>
                  <RotateCw size={14} className="mr-2" />
                  Retry tax
                </DropdownMenuItem>
              )}
              {showRecordOffline && (
                <DropdownMenuItem onClick={() => setShowRecordPaymentDialog(true)} disabled={acting}>
                  <Receipt size={14} className="mr-2" />
                  Record offline payment
                </DropdownMenuItem>
              )}
              {/* Mark uncollectible is also offered while a charge is unclear
                  (payment_status unknown: Stripe has not confirmed the charge
                  yet). It is the one action the server allows then, once the
                  charge's hold has ended: for a customer who paid another way,
                  and the exit when Stripe cannot be asked. A payment that is
                  processing is excluded. */}
              {showMarkUncollectible && (
                <DropdownMenuItem onClick={() => setShowMarkUncollectibleConfirm(true)} disabled={acting} className="text-amber-700 dark:text-amber-400">
                  <AlertOctagon size={14} className="mr-2" />
                  Mark uncollectible
                </DropdownMenuItem>
              )}
              {(showRetryTax || showRecordOffline || showMarkUncollectible) && <DropdownMenuSeparator />}

              {showEmailInvoice && (
                <DropdownMenuItem onClick={() => setShowEmailModal(true)} disabled={acting}>
                  <Mail size={14} className="mr-2" />
                  {unpaidTopup ? 'Email top-up link' : 'Email invoice'}
                </DropdownMenuItem>
              )}
              {showCopyLink && (
                <DropdownMenuItem onClick={copyPublicLink} disabled={acting}>
                  <Link2 size={14} className="mr-2" />
                  Copy public link
                </DropdownMenuItem>
              )}
              {invoice.public_token && sendable && invoice.status !== 'paid' && (
                <DropdownMenuItem onClick={() => setShowRotatePublicTokenConfirm(true)} disabled={acting}>
                  <RotateCw size={14} className="mr-2" />
                  Rotate public link
                </DropdownMenuItem>
              )}
              {(showEmailInvoice || showCopyLink) && <DropdownMenuSeparator />}

              {/* A top-up has no document until it is paid. */}
              {hasDocument(invoice) && (<>
              <DropdownMenuItem
                onClick={async () => {
                  try {
                    const res = await fetch(`/v1/invoices/${invoice.id}/pdf`, { credentials: 'same-origin' })
                    // Same guard as api.ts downloadPDF: without it the error
                    // body renders in the preview frame as if it were the PDF.
                    if (!res.ok) throw new Error(`preview failed (${res.status})`)
                    const blob = await res.blob()
                    const url = URL.createObjectURL(blob)
                    setPdfPreviewUrl(url)
                  } catch {
                    toast.error('Failed to load PDF preview')
                  }
                }}
                disabled={acting}
              >
                <Eye size={14} className="mr-2" />
                Preview PDF
              </DropdownMenuItem>
              <DropdownMenuItem onClick={() => downloadPDF(invoice.id, invoiceLabel(invoice))} disabled={acting}>
                <Download size={14} className="mr-2" />
                Download PDF
              </DropdownMenuItem>
              </>)}
              {/* The server's rule: finalized or paid, and refused while the
                  payment is unresolved — crediting could refund money that
                  was never collected. */}
              {canIssueCreditNote(invoice) && (
                <DropdownMenuItem onClick={() => setShowCreditModal(true)} disabled={acting}>
                  <CreditCard size={14} className="mr-2" />
                  Issue credit note
                </DropdownMenuItem>
              )}
              {/* A paid top-up refunds its unused credit instead. */}
              {canRefundUnusedCredit(invoice) && (
                <DropdownMenuItem onClick={() => setShowRefundCredit(true)} disabled={acting}>
                  <RotateCcw size={14} className="mr-2" />
                  Refund unused credit
                </DropdownMenuItem>
              )}

              {/* Refused while the payment is unresolved: voiding an invoice
                  whose charge may have succeeded would annul something that was
                  in fact paid. Mark uncollectible stays available above: it is
                  the one action allowed while a charge is unclear (unknown). */}
              {invoice.status !== 'voided' && invoice.status !== 'paid' &&
                invoicePaymentInFlight(invoice) === null && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    onClick={() => setShowVoidConfirm(true)}
                    disabled={acting}
                    className="text-destructive focus:text-destructive focus:bg-destructive/10"
                  >
                    <XCircle size={14} className="mr-2" />
                    {unpaidTopup ? 'Withdraw' : 'Void invoice'}
                  </DropdownMenuItem>
                </>
              )}
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </div>

      {/* Summary strip (L-03): the invoice's state, what is owed and by when,
          and whose it is, above the fold. The totals sat at the bottom of the
          document, below every line. The document below stays as the PDF
          reads. */}
      <Card className="mb-6" data-testid="invoice-summary">
        <CardContent className="p-0">
          <div className="grid grid-cols-2 divide-border md:flex md:divide-x">
            <div className="min-w-0 px-6 py-4 md:flex-1">
              <p className="text-sm text-muted-foreground">Status</p>
              <div className="mt-1 flex flex-wrap items-center gap-2">
                <StatusBadge status={invoiceStatus(invoice, now)} />
                {/* Bare date: the badge already says Paid or Void. */}
                {invoice.status === 'voided' && invoice.voided_at && (
                  <span className="text-xs text-muted-foreground">{formatInvoiceDate(invoice.voided_at, invoice.billing_timezone)}</span>
                )}
                {invoice.status === 'paid' && invoice.paid_at && (
                  <span className="text-xs text-muted-foreground">{formatInvoiceDate(invoice.paid_at, invoice.billing_timezone)}</span>
                )}
              </div>
            </div>
            <div className="min-w-0 px-6 py-4 md:flex-1">
              <p className="text-sm text-muted-foreground">{unpaidTopup ? 'Price' : 'Amount due'}</p>
              <p className="mt-1 text-lg font-semibold tabular-nums text-foreground">{formatCents(invoiceDueCents(invoice), invoice.currency)}</p>
            </div>
            {/* A top-up's total is its price; what it sells is the credit. */}
            {credit ? (
              <div className="min-w-0 px-6 py-4 md:flex-1">
                <p className="text-sm text-muted-foreground">Credit</p>
                <p className="mt-1 text-sm font-medium tabular-nums text-foreground">{formatCents(credit.creditCents, invoice.currency)}</p>
                <p className="text-xs text-muted-foreground">
                  {invoiceData?.credit_grant
                    ? paidCreditLastsText(invoiceData.credit_grant.expires_at ?? null, invoice.billing_timezone, now)
                    : creditLastsText(credit.validDays)}
                </p>
              </div>
            ) : (
              <div className="min-w-0 px-6 py-4 md:flex-1">
                <p className="text-sm text-muted-foreground">Total</p>
                <p className="mt-1 text-sm font-medium tabular-nums text-foreground">{formatCents(invoice.total_amount_cents, invoice.currency)}</p>
              </div>
            )}
            <div className="min-w-0 px-6 py-4 md:flex-1">
              <p className="text-sm text-muted-foreground">Due</p>
              <div className="mt-1 flex flex-wrap items-center gap-2">
                {/* The document's own wording (issueDates), so a draft reads
                    "Net 30 from finalizing" in both places. */}
                <p className="text-sm font-medium text-foreground">{dates.dueHint ?? dates.due}</p>
                {invoice.due_at && invoice.status === 'finalized' && (
                  <DueBadge dueAt={invoice.due_at} warningDays={3} now={now} />
                )}
              </div>
            </div>
            <div className="col-span-2 min-w-0 px-6 py-4 md:col-span-1 md:flex-1">
              <p className="text-sm text-muted-foreground">Customer</p>
              <Link to={`/customers/${invoice.customer_id}`} className="mt-1 block truncate text-sm font-medium text-primary hover:underline">
                {customer?.display_name || invoice.bill_to_snapshot?.display_name || invoice.customer_id}
              </Link>
            </div>
          </div>
        </CardContent>
      </Card>

      {/* At most one notice above the invoice: the most urgent of the
          server's attention notice and the written-off notice
          (pickInvoiceNotice says why attention wins). Supporting facts sit
          in "Payment details" below the invoice. */}
      {notice === 'written_off' && (() => {
        const subLine = writtenOffSubscriptionLine(subscription)
        // A card serves new invoices only (ADR-113: a written-off invoice is
        // never charged), so this line exists to set up future collection.
        const showCardLine = invoiceDueCents(invoice) > 0 && !hasPaymentMethod
        const cardLine = writtenOffCardLine(customer?.email, whoami?.can_email_setup_links)
        return (
          <Callout
            tone="neutral"
            icon={FileX}
            className="mb-6"
            title="Written off"
            details={
              <>
                <p>
                  To collect by card, create a new invoice for the amount. It can be paid on the
                  payment page or charged to a saved card, and this invoice stays written off.
                </p>
                <p>To record it as cancelled rather than bad debt, void it from the ⋯ menu.</p>
              </>
            }
          >
            {/* The main action sits with the main sentence; the subscription
                and card lines below are secondary. */}
            <div className="space-y-2">
              <p className="text-foreground">
                Recorded as bad debt, so Hardcount won&apos;t collect it; if the customer pays later, record the payment.
              </p>
              <Button size="sm" variant="outline" onClick={() => setShowRecordPaymentDialog(true)} disabled={acting}>
                <Receipt size={14} className="mr-1.5" />
                Record payment
              </Button>
            </div>
            {subLine && (
              <p className="flex flex-wrap items-center gap-x-2">
                {subLine.text}
                {subLine.openSubscription && subscription && (
                  <Link to={`/subscriptions/${subscription.id}`} className="inline-flex items-center text-primary hover:underline">
                    Open subscription <ChevronRight size={14} aria-hidden />
                  </Link>
                )}
              </p>
            )}
            {showCardLine && (
              <div className="flex flex-wrap items-center gap-x-3 gap-y-2 pt-1">
                <span>
                  No card on file. A card the customer adds is used for new invoices, never this one.
                  {cardLine.note && <> {cardLine.note}</>}
                </span>
                {/* Emailed only when it can really go out (writtenOffCardLine
                    says when); otherwise the customer page can copy the link
                    or add an address. */}
                {cardLine.action === 'email_link' ? (
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={acting || resendSetupLinkMutation.isPending}
                    onClick={() => resendSetupLinkMutation.mutate("Couldn't email the payment-method link")}
                  >
                    {resendSetupLinkMutation.isPending ? 'Sending…' : 'Email a payment-method link'}
                  </Button>
                ) : (
                  <Button size="sm" variant="outline" render={<Link to={`/customers/${invoice.customer_id}`} />}>
                    Open customer page
                  </Button>
                )}
              </div>
            )}
          </Callout>
        )
      })()}

      {/* Unified attention notice — typed reason + prescribed actions,
          computed server-side (ADR-009). */}
      {notice === 'attention' && (
        <InvoiceAttention
          invoice={invoice as unknown as ApiInvoice}
          onRetryTax={() => retryTaxMutation.mutate()}
          onChargeNow={() => setShowCollectConfirm(true)}
          // send_reminder is state-aware. At the no_payment_method stage the
          // matching action is to re-send the payment-METHOD setup link the
          // engine already emailed (Checkout setup mode → add a card → engine
          // auto-charges); that goes straight to the customer, no recipient
          // modal. Every other reason (awaiting_payment, payment_failed,
          // overdue) opens the email dialog to send the hosted-invoice "pay"
          // link, where the operator confirms the recipient.
          onSendReminder={() =>
            invoice?.attention?.reason === 'no_payment_method' ||
            invoice?.attention?.reason === 'dunning_exhausted'
              ? resendSetupLinkMutation.mutate("Couldn't resend the setup link")
              : setShowEmailModal(true)
          }
          // Reuses the page's existing void confirmation rather than voiding
          // straight from the notice: void is irreversible, and the dialog is
          // where the consequences are spelled out.
          onVoidInvoice={() => setShowVoidConfirm(true)}
          // Record as credit note / Attach / Dismiss for each refund made in
          // Stripe that Hardcount flagged, and Record the loss for a lost
          // dispute: the notice's record actions name what they act on.
          extraActions={flaggedRefunds.length > 0 || lossAction ? (
            <>
              {lossAction?.target_id && (
                <RecordLossAction
                  invoiceId={invoice.id}
                  disputeId={lossAction.target_id}
                  primary={genericActions(invoice.attention?.actions).length === 0}
                  onChanged={invalidateAll}
                />
              )}
              {flaggedRefunds.length > 0 && (
                <StripeRefundActions
                  invoice={invoice}
                  refunds={flaggedRefunds}
                  creditNotes={allCreditNotes}
                  noticeActions={invoice.attention?.actions ?? []}
                  primary={genericActions(invoice.attention?.actions).length === 0 && !lossAction}
                  onChanged={invalidateAll}
                />
              )}
            </>
          ) : undefined}
          retrying={retryTaxMutation.isPending}
          charging={collectMutation.isPending}
          sending={resendSetupLinkMutation.isPending}
          now={now}
        />
      )}

      {/* Invoice Document */}
      <Card className={cn(
        'relative overflow-hidden',
        invoice.status === 'voided' && 'border-destructive/30'
      )}>
        {/* Same mark the PDF carries: a draft is a preview, not an invoice
            anyone owes on. Smaller on a phone so the whole word fits. An
            unpaid top-up is finished, waiting for money: no mark. */}
        {invoice.status === 'draft' && !unpaidTopup && (
          <span aria-hidden data-testid="draft-watermark" className="pointer-events-none absolute inset-0 flex items-center justify-center select-none text-[4.5rem] sm:text-[7rem] font-bold tracking-widest text-foreground/[0.04] -rotate-12">
            DRAFT
          </span>
        )}
        <CardContent className="relative p-8 sm:p-10">
          {/* Document Header */}
          <div className="flex items-start justify-between">
            <div>
              {/* The tenant's company name, or nothing: never a placeholder
                  seller (the PDF used to print "Velox", this page "VELOX"). */}
              {seller.name && (
                <p className="text-2xl font-bold tracking-tight text-foreground">{seller.name}</p>
              )}
              {seller.addressLines.map((line, i) => (
                <p key={i} className="text-sm text-muted-foreground mt-1">{line}</p>
              ))}
            </div>
            <div className="text-right">
              {/* An unpaid top-up is not an invoice until its payment issues it. */}
              <p className="text-sm font-medium uppercase tracking-widest text-muted-foreground">{unpaidTopup ? 'Top-up' : 'Invoice'}</p>
              <p className="text-xl font-semibold text-foreground mt-0.5">{invoiceLabel(invoice)}</p>
            </div>
          </div>

          {/* The status, and the date it was paid or voided, are in the summary
              strip above; the document carries only the seller-details nudge. */}
          {noSeller && (
            <div className="flex items-center gap-2 mt-5">
              <Link
                to={SELLER_SETTINGS_PATH}
                className="inline-flex items-center gap-1 rounded-md bg-warning-subtle px-2 py-0.5 text-xs font-medium text-warning-foreground hover:underline"
              >
                Missing seller details <ArrowRight size={11} aria-hidden /> Settings
              </Link>
            </div>
          )}

          <Separator className="my-6" />

          {/* FROM / BILL TO */}
          <div className="grid grid-cols-2 gap-8">
            <div>
              <p className="text-xs font-semibold uppercase tracking-wider text-muted-foreground mb-2">From</p>
              {seller.name ? (
                <p className="text-sm font-medium text-foreground">{seller.name}</p>
              ) : noSeller ? (
                <p className="text-sm text-warning-foreground">
                  No business name set. <Link to={SELLER_SETTINGS_PATH} className="underline">Add it in Settings</Link> so
                  the PDF and payment page name who is billing.
                </p>
              ) : null}
              {seller.addressLines.map((line, i) => (
                <p key={i} className="text-sm text-muted-foreground mt-0.5">{line}</p>
              ))}
              {seller.email && (
                <p className="text-sm text-muted-foreground mt-0.5">{seller.email}</p>
              )}
              {seller.phone && (
                <p className="text-sm text-muted-foreground mt-0.5">{seller.phone}</p>
              )}
            </div>
            <div>
              <p className="text-xs font-semibold uppercase tracking-wider text-muted-foreground mb-2">Bill to</p>
              {/* An issued invoice shows the buyer it was issued to (ADR-109);
                  a draft or a pre-copy invoice shows the current customer.
                  Both print the display name, so finalizing does not change
                  the name shown here. */}
              {invoice.bill_to_snapshot ? (
                <>
                  <Link to={`/customers/${invoice.customer_id}`} className="text-sm font-medium text-primary hover:underline">
                    {invoice.bill_to_snapshot.display_name}
                  </Link>
                  {invoice.bill_to_snapshot.email && (
                    <p className="text-sm text-muted-foreground mt-0.5">{invoice.bill_to_snapshot.email}</p>
                  )}
                </>
              ) : customer ? (
                <>
                  <Link to={`/customers/${customer.id}`} className="text-sm font-medium text-primary hover:underline">
                    {customer.display_name}
                  </Link>
                  {customer.email && (
                    <p className="text-sm text-muted-foreground mt-0.5">{customer.email}</p>
                  )}
                </>
              ) : (
                <p className="text-sm font-mono text-muted-foreground">{invoice.customer_id}</p>
              )}
              {subscription && (
                <p className="text-sm text-muted-foreground mt-0.5">
                  Sub: <Link to={`/subscriptions/${subscription.id}`} className="text-primary hover:underline">{subscription.display_name}</Link>
                </p>
              )}
            </div>
          </div>

          <Separator className="my-6" />

          {/* Dates row */}
          <div className="grid grid-cols-2 sm:grid-cols-4 gap-4">
            <div>
              <p className="text-xs font-semibold uppercase tracking-wider text-muted-foreground mb-1">Issued</p>
              <p className="text-sm text-foreground">{dates.issued}</p>
            </div>
            <div>
              <p className="text-xs font-semibold uppercase tracking-wider text-muted-foreground mb-1">Due</p>
              <div className="flex items-center gap-2">
                <p className="text-sm text-foreground">{dates.due}</p>
                {/* Due-date countdown only applies while the invoice
                    is open (finalized). status='paid' or 'voided'
                    are terminal — countdown becomes meaningless. The
                    pre-fix gate checked payment_status !== 'paid'
                    but payment_status uses 'succeeded' for paid
                    invoices ('paid' is never the value), so the
                    badge leaked onto paid rows. */}
                {invoice.due_at && invoice.status === 'finalized' && (
                  <DueBadge dueAt={invoice.due_at} warningDays={3} now={now} />
                )}
              </div>
              {dates.dueHint && <p className="text-xs text-muted-foreground mt-0.5">{dates.dueHint}</p>}
            </div>
            {/* A billing period is a subscription-cycle concept. A manual
                one-off invoice has no cycle, so the backend defaults
                start==end (now→now) to satisfy the NOT NULL columns — which
                renders as a confusing same-day "Jan 14 – Jan 14". Industry
                (Stripe/Chargebee/Lago) omit an invoice-level period for
                one-off charges; show it only when there's a real span. */}
            {invoice.billing_period_display && (
              <div>
                <p className="text-xs font-semibold uppercase tracking-wider text-muted-foreground mb-1">Period</p>
                <p className="text-sm text-foreground">
                  {invoice.billing_period_display}
                </p>
              </div>
            )}
            <div>
              <p className="text-xs font-semibold uppercase tracking-wider text-muted-foreground mb-1">Terms</p>
              {/* Render the terms THIS invoice was issued with (its own
                  net_payment_term_days \u2014 the value that produced due_at),
                  not the current tenant default. The tenant setting only
                  seeds new invoices; an already-issued invoice keeps the
                  term it was created with, and Due = Issued + that term.
                  Reading the live setting here made Terms disagree with
                  the Due date whenever the default had since changed. */}
              <p className="text-sm text-foreground">
                {/* A top-up has no terms: it is issued when it is paid. */}
                {invoice.net_payment_term_days == null || invoice.billing_reason === 'topup'
                  ? '\u2014'
                  : invoice.net_payment_term_days === 0
                    ? 'Due on receipt'
                    : `Net ${invoice.net_payment_term_days}`}
              </p>
            </div>
          </div>

          <Separator className="my-6" />

          {/* Line Items Table */}
          <div className="-mx-2">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="sm:w-[50%]">Item</TableHead>
                  {/* On a phone, quantity and unit price go under the item
                      so Amount stays on screen (plan 1.14, L-04). */}
                  <TableHead className="text-right hidden sm:table-cell">Qty</TableHead>
                  <TableHead className="text-right hidden sm:table-cell">Unit price</TableHead>
                  <TableHead className="text-right">Amount</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {lineItems.map(item => {
                  // Surface the Stripe-canonical tax reason as a small badge
                  // when it's non-trivial (issue #4). standard_rated and
                  // empty reasons would just be noise — the Tax column
                  // already conveys the default-path case.
                  const reasonLabel = taxReasonLabel(item.tax_reason)
                  // Operators occasionally see "prorated 20/31 days" and
                  // wonder why the count is what it is. The tooltip
                  // surfaces the day-grade math: period boundaries snap
                  // to 00:00 in tenant TZ, days counted inclusive of
                  // signup day. Makes the *why* one hover away without
                  // bloating the line description.
                  const prorationMatch = /prorated (\d+)\/(\d+) days/.exec(item.description)
                  const qty = formatLineQuantity(item.quantity)
                  const rate = invoiceLineRate(item, invoice.currency, formatRate(item.unit_amount_decimal, invoice.currency))
                  return (
                    <TableRow key={item.id} className={cn(invoice.status === 'voided' && 'opacity-50')}>
                      {/* A long description wraps rather than push Amount off a phone. */}
                      <TableCell className="whitespace-normal">
                        <div className="flex items-center gap-2 flex-wrap">
                          {prorationMatch ? (
                            <Tooltip>
                              <TooltipTrigger render={<span className="text-sm text-foreground cursor-help underline decoration-dotted underline-offset-2" />}>
                                {item.description}
                              </TooltipTrigger>
                              <TooltipContent className="max-w-xs">
                                {`Started mid-period, so this charge covers ${prorationMatch[1]} of ${prorationMatch[2]} days. Days count in your account's timezone, including the start day.`}
                              </TooltipContent>
                            </Tooltip>
                          ) : (
                            <span className="text-sm text-foreground">{item.description}</span>
                          )}
                          {invoice.billing_reason !== 'topup' && (
                            <span className="text-xs text-muted-foreground">({formatLineType(item.line_type)})</span>
                          )}
                          {reasonLabel && (
                            <Badge variant="outline" className="text-[10px] font-normal px-1.5 py-0 h-4">
                              {reasonLabel}
                            </Badge>
                          )}
                        </div>
                        {/* ADR-031: surface the line's own period when it
                            differs from the invoice header. Period mismatch
                            has multiple causes (in_advance base on a mixed
                            invoice, partial cycle from mid-period activation,
                            segment-aware billing under plan changes) — the
                            explicit dates convey what the line covers without
                            us guessing the cause. */}
                        {credit && (
                          <div className="text-xs text-muted-foreground mt-0.5">{formatCents(credit.creditCents, invoice.currency)} of prepaid credit</div>
                        )}
                        <div className="sm:hidden text-xs text-muted-foreground font-mono tabular-nums mt-0.5">{qty} × {rate}</div>
                        {item.billing_period_start && item.billing_period_end && (
                          item.billing_period_start !== invoice.billing_period_start ||
                          item.billing_period_end !== invoice.billing_period_end
                        ) && (
                          <div className="text-xs text-muted-foreground mt-0.5">
                            Covers {formatCivilPeriod(item.billing_period_start, item.billing_period_end, invoice.billing_timezone)}
                          </div>
                        )}
                        {/* Dispute drill-down: the first question about any
                            usage line is "which events add up to this?", and
                            reconstructing the filter by hand (customer, meter,
                            exact period) is the step people get wrong. The
                            period end is stamped HALF-OPEN while the usage
                            filter's end day is INCLUSIVE, so the bound is
                            converted rather than passed through — otherwise
                            the drill-down shows a day of events this invoice
                            never billed. */}
                        {usageEventsHref(item) && (
                          <Link
                            to={usageEventsHref(item)!}
                            className="text-xs text-primary hover:underline mt-0.5 inline-flex items-center gap-1"
                          >
                            {item.meter_id && (linesPerMeter[item.meter_id] ?? 0) > 1
                              ? 'View all events on this meter'
                              : 'View the events behind this line'}
                            <ArrowRight size={11} />
                          </Link>
                        )}
                      </TableCell>
                      <TableCell className="text-right font-mono tabular-nums text-sm hidden sm:table-cell">
                        {qty}
                      </TableCell>
                      <TableCell className="text-right font-mono tabular-nums text-sm hidden sm:table-cell">{rate}</TableCell>
                      <TableCell className="text-right font-mono tabular-nums text-sm font-medium">{formatCents(item.amount_cents, invoice.currency)}</TableCell>
                    </TableRow>
                  )
                })}
              </TableBody>
            </Table>
          </div>

          {/* Summary section */}
          <div className="flex justify-end mt-4">
            <div className="w-72 space-y-2">
              {/* Subtotal */}
              <div className={cn('flex justify-between text-sm', invoice.status === 'voided' && 'text-muted-foreground')}>
                <span>Subtotal</span>
                <span className="font-mono tabular-nums">{formatCents(invoice.subtotal_cents, invoice.currency)}</span>
              </div>

              {/* Discount */}
              {invoice.discount_cents > 0 && (
                <div className={cn('flex justify-between text-sm', invoice.status === 'voided' && 'text-muted-foreground')}>
                  <span>Discount</span>
                  <span className="font-mono tabular-nums">-{formatCents(invoice.discount_cents, invoice.currency)}</span>
                </div>
              )}

              {/* Tax — three states: standard (amount), reverse charge (legend row), exempt (legend row) */}
              {invoice.tax_amount_cents > 0 && (
                <>
                  <div className={cn('flex justify-between text-sm', invoice.status === 'voided' && 'text-muted-foreground')}>
                    <span>{invoice.tax_name || 'Tax'}{invoice.tax_rate > 0 ? ` (${formatTaxRate(invoice.tax_rate)}%)` : ''}</span>
                    <span className="font-mono tabular-nums">{formatCents(invoice.tax_amount_cents, invoice.currency)}</span>
                  </div>
                  {(() => {
                    const jurisdictionRows = aggregateTaxByJurisdiction(lineItems)
                    if (jurisdictionRows.length < 2) return null
                    return (
                      <div className="pl-4 space-y-0.5">
                        {jurisdictionRows.map(row => (
                          <div key={row.label} className="flex justify-between text-xs text-muted-foreground">
                            <span>{row.label}</span>
                            <span className="font-mono tabular-nums">{formatCents(row.amount, invoice.currency)}</span>
                          </div>
                        ))}
                      </div>
                    )
                  })()}
                </>
              )}
              {invoice.tax_reverse_charge && invoice.tax_amount_cents === 0 && (
                <div className={cn('flex justify-between text-sm text-muted-foreground', invoice.status === 'voided' && 'opacity-60')}>
                  <span>Tax (reverse charge)</span>
                  <span className="font-mono tabular-nums">{formatCents(0, invoice.currency)}</span>
                </div>
              )}
              {invoice.tax_exempt_reason && invoice.tax_amount_cents === 0 && !invoice.tax_reverse_charge && (
                <div className={cn('flex justify-between text-sm text-muted-foreground', invoice.status === 'voided' && 'opacity-60')}>
                  <span>Tax (exempt)</span>
                  <span className="font-mono tabular-nums">{formatCents(0, invoice.currency)}</span>
                </div>
              )}

              {showTaxTerms(invoice) && (
                <div className="text-right text-xs text-muted-foreground">
                  {taxTerms(invoice.tax_inclusive)}
                </div>
              )}

              {/* Total */}
              {(invoice.discount_cents > 0 || invoice.tax_amount_cents > 0) && (
                <div className={cn('flex justify-between text-sm font-medium', invoice.status === 'voided' && 'text-muted-foreground')}>
                  <span>Total</span>
                  <span className="font-mono tabular-nums">{formatCents(invoice.total_amount_cents, invoice.currency)}</span>
                </div>
              )}

              {/* Settlement waterfall */}
              {invoice.status === 'voided' ? (
                <>
                  <Separator />
                  <div className="flex justify-between text-sm font-semibold">
                    <span>{invoice.billing_reason === 'topup' ? 'Price' : 'Amount due'}</span>
                    <span className="font-mono tabular-nums">{formatCents(invoiceDueCents(invoice), invoice.currency)}</span>
                  </div>
                </>
              ) : (() => {
                // Post-payment CNs route the refund somewhere: PM, credit balance, or out-of-band.
                // Pre-payment CNs (unpaid invoice flow) just reduce amount_due and have all three zero.
                const isPostPaymentCN = (cn: CreditNote) =>
                  cn.refund_amount_cents > 0 || cn.credit_amount_cents > 0 || (cn.out_of_band_amount_cents ?? 0) > 0
                const prePaymentCNs = invoice.status === 'paid'
                  ? creditNotes.filter(cn => !isPostPaymentCN(cn))
                  : creditNotes
                const postPaymentCNs = invoice.status === 'paid'
                  ? creditNotes.filter(isPostPaymentCN)
                  : []

                return (
                  <>
                    {prePaymentCNs.map(cn => (
                      <div key={cn.id} className="text-sm text-success-foreground">
                        <div className="flex justify-between gap-2">
                          <span className="truncate mr-2">
                            Credit {cn.credit_note_number}
                            {cn.reason ? <span className="text-muted-foreground"> · {creditNoteReasonLabel(cn.reason)}</span> : null}
                          </span>
                          <span className="font-mono tabular-nums shrink-0">-{formatCents(cn.total_cents, invoice.currency)}</span>
                        </div>
                        <TaxReversedLine cn={cn} currency={invoice.currency} />
                      </div>
                    ))}

                    {invoice.credits_applied_cents > 0 && (
                      <div className="flex justify-between text-sm text-success-foreground">
                        <span>Credits applied</span>
                        <span className="font-mono tabular-nums">-{formatCents(invoice.credits_applied_cents, invoice.currency)}</span>
                      </div>
                    )}

                    {invoice.amount_paid_cents > 0 && (
                      <div className="flex justify-between text-sm text-muted-foreground">
                        <span>Amount paid</span>
                        <span className="font-mono tabular-nums">-{formatCents(invoice.amount_paid_cents, invoice.currency)}</span>
                      </div>
                    )}

                    <Separator />
                    <div className="flex justify-between font-semibold text-base pt-1">
                      <span>{unpaidTopup ? 'Price' : 'Amount due'}</span>
                      <span className="font-mono tabular-nums">{formatCents(invoiceDueCents(invoice), invoice.currency)}</span>
                    </div>

                    {/* Post-payment adjustments: notes that settled a part, and
                        notes whose card refund has a button, with it. */}
                    {(() => {
                      const completedCNs = adjustmentNotes(postPaymentCNs, now)
                      const channelDescription = (cn: CreditNote): string => {
                        const parts: string[] = []
                        // A mixed-allocation CN reaches this list via its settled
                        // credit/out-of-band leg, so its card leg can be here in any
                        // state — say so instead of printing "→ card" for cash that
                        // failed or hasn't moved.
                        if (cn.refund_amount_cents > 0) {
                          parts.push(`${formatCents(cn.refund_amount_cents, invoice.currency)} → card${cardPartState(cn, now)}`)
                        }
                        if (cn.credit_amount_cents > 0) parts.push(`${formatCents(cn.credit_amount_cents, invoice.currency)} → credit`)
                        if ((cn.out_of_band_amount_cents ?? 0) > 0) parts.push(`${formatCents(cn.out_of_band_amount_cents ?? 0, invoice.currency)} returned another way`)
                        return parts.join(' · ')
                      }
                      return completedCNs.length > 0 ? (
                        <div className="mt-3 pt-3 border-t border-dashed border-border space-y-2">
                          <p className="text-[10px] font-medium text-muted-foreground uppercase tracking-wider">Post-payment adjustments</p>
                          {completedCNs.map(cn => {
                            return (
                              <div key={cn.id} className="text-xs text-muted-foreground">
                                <div className="flex justify-between gap-2">
                                  <span className="truncate">
                                    {cn.credit_note_number} -- {creditNoteReasonLabel(cn.reason)}
                                  </span>
                                  <span className="font-mono tabular-nums shrink-0">{formatCents(cn.total_cents, invoice.currency)}</span>
                                </div>
                                <div className="text-[11px] mt-0.5 leading-snug">
                                  {channelDescription(cn)}
                                </div>
                                {/* A refund made in Stripe that this note records
                                    (ADR-134): Hardcount sent no refund for it. A
                                    recorded refund is always of this invoice's own
                                    payment, so the link opens that payment. */}
                                {cn.recorded_from_stripe && (
                                  <div className="text-[11px] mt-1 leading-snug space-y-0.5">
                                    <RecordedFromStripeTag note={cn} />
                                    <StripeRefundLine refundId={cn.stripe_refund_id} paymentIntentId={invoice.stripe_payment_intent_id} />
                                  </div>
                                )}
                                <TaxReversedLine cn={cn} currency={invoice.currency} />
                                {returnedAnotherWayBadge(cn) && (
                                  <Badge variant="info" className="mt-1">{returnedAnotherWayBadge(cn)}</Badge>
                                )}
                                <div className="mt-1 flex flex-wrap gap-2 empty:hidden">
                                  <CardRefundActions note={cn} onChanged={invalidateAll} />
                                </div>
                              </div>
                            )
                          })}
                        </div>
                      ) : null
                    })()}
                  </>
                )
              })()}
            </div>
          </div>

          {/* Memo: the note printed on the PDF and the payment page. */}
          {invoice.memo && (
            <div className="mt-6 pt-4 border-t border-dashed border-border">
              <p className="text-xs font-semibold uppercase tracking-wider text-muted-foreground mb-1">Memo</p>
              <p className="text-sm text-foreground whitespace-pre-line">{invoice.memo}</p>
            </div>
          )}

          {/* Tax treatment legend — shown when invoice carries a non-standard tax disposition */}
          {(invoice.tax_reverse_charge || invoice.tax_exempt_reason) && (
            <div className="mt-6 pt-4 border-t border-dashed border-border space-y-1.5 text-xs text-muted-foreground">
              {invoice.tax_reverse_charge && (
                <p><span className="font-medium text-foreground">Reverse charge</span> — no tax on this invoice; the business customer pays the VAT/GST themselves.</p>
              )}
              {invoice.tax_exempt_reason && !invoice.tax_reverse_charge && (
                <p><span className="font-medium text-foreground">Tax-exempt</span> — {invoice.tax_exempt_reason}</p>
              )}
            </div>
          )}

          {/* Footer: tax and currency. The ID is under the page title, with
              its copy button; a second copy here was one more thing to read. */}
          <div className="mt-8 pt-4 border-t border-dashed border-border flex items-center justify-end">
            <div className="flex items-center gap-3 text-xs text-muted-foreground">
              {invoice.tax_provider && invoice.tax_provider !== 'none' && (
                <span className="uppercase">
                  Tax: {invoice.tax_provider === 'stripe_tax' ? 'Stripe Tax' : invoice.tax_provider}
                </span>
              )}
              <span className="uppercase">{invoice.currency}</span>
            </div>
          </div>
        </CardContent>
      </Card>

      {/* Payment details — the supporting facts (tax retries, the Stripe
          payment id, the recovery schedule), collapsed
          BELOW the invoice so nothing stacks above it. Facts the notice
          already states are left out. Hidden on terminal states. */}
      {showOperatorContext && (
        <OperatorContextCard
          invoice={invoice}
          dunningRun={activeDunningRun}
        />
      )}

      {/* Terminal-state banners (Paid, Voided) intentionally not
          rendered. The header status pill + the activity timeline
          (with ADR-020's "Invoice paid · via Visa •••• 4242"
          coalesced row) carry the same information. Stripe / Lago /
          Recurly all follow this pattern: banners are reserved for
          attention-required states (declined, dunning, tax pending);
          terminal states trust the header. ADR-020 / 2026-05-05
          cleanup. */}

      {/* Activity Timeline — chronology of lifecycle + payment events.
          Replaces the older "Payment Activity" framing now that
          lifecycle anchors (created, finalized, scheduled) sit
          alongside Stripe + dunning events. */}
      {(timeline.length > 0 || timelineDegraded.length > 0) && showsActivity(invoice) && (
        <Card className={cn('mt-6', invoice.status === 'voided' && 'opacity-60')}>
          <CardHeader className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
            <CardTitle className="text-sm">Activity</CardTitle>
            <ActivityZone lines={timelineLines} />
          </CardHeader>
          <CardContent>
            {timelineDegraded.length > 0 && (
              <p className="text-xs text-destructive mb-3">
                Some activity couldn&apos;t be loaded ({timelineDegraded.map(laneLabel).join(', ')}).
                This timeline may be incomplete — refresh to retry.
              </p>
            )}
            {timelineTruncated && (
              <p className="text-xs text-muted-foreground mb-3">
                Showing the most recent credit notes only — earlier ones aren&apos;t displayed.
              </p>
            )}
            <ActivityList lines={timelineLines} />
          </CardContent>
        </Card>
      )}

      {/* Finalize Confirm (#1109) — a plain Confirm/Cancel: finalizing is
          the normal next step for a draft, but it can't be undone and it
          starts collection at once, so the operator sees what will happen
          to this customer first. */}
      <AlertDialog open={showFinalizeConfirm} onOpenChange={(open) => { if (!open && !finalizeMutation.isPending) setShowFinalizeConfirm(false) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Finalize invoice {invoice.invoice_number}?</AlertDialogTitle>
            <AlertDialogDescription>
              {formatCents(invoice.total_amount_cents, invoice.currency)} to {customer?.display_name || invoice.bill_to_snapshot?.display_name || 'this customer'}.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <div className="space-y-2 text-sm text-muted-foreground">
            {finalizeConfirmLines({
              collectionPaused: collectionPausedNow(subscription?.pause_collection, now),
              stripeConnected,
              hasCard: paymentMethodsList === undefined ? undefined : hasPaymentMethod,
              hasEmail: !!customer?.email,
              canEmailSetupLinks: whoami?.can_email_setup_links,
              taxAtFinalize: !invoice.billing_reason || invoice.billing_reason === 'manual',
            }).map(line => <p key={line}>{line}</p>)}
          </div>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={finalizeMutation.isPending}>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={() => finalizeMutation.mutate()} disabled={finalizeMutation.isPending}>
              {finalizeMutation.isPending ? <><Loader2 size={14} className="animate-spin mr-1.5" />Finalizing…</> : 'Finalize'}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Collect Confirm — Collect payment and the notice's Charge now both
          charge the customer's card at once, so they ask first and name the
          amount and the card. Credit is applied before the card, as the
          server does (ADR-088), so the charge can be smaller. */}
      <AlertDialog open={showCollectConfirm} onOpenChange={(open) => { if (!open && !collectMutation.isPending) setShowCollectConfirm(false) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Collect {formatCents(invoiceDueCents(invoice), invoice.currency)} now?</AlertDialogTitle>
            <AlertDialogDescription>
              {formatCents(invoiceDueCents(invoice), invoice.currency)} {unpaidTopup ? 'for' : 'due on'} {invoiceLabel(invoice)} from {customer?.display_name || invoice.bill_to_snapshot?.display_name || 'this customer'}.
            </AlertDialogDescription>
          </AlertDialogHeader>
          {/* A top-up is what buys credit: no credit balance is applied to it,
              so only a card can pay it. */}
          <div className="space-y-2 text-sm text-muted-foreground">
            {!unpaidTopup && <p>Any credit balance the customer has is used first.</p>}
            <p>
              {defaultCard
                ? `${unpaidTopup ? 'It is' : 'Whatever is left is'} charged to ${defaultCard.card_last4 ? cardLabel(defaultCard) : "the customer's default card"} right away.`
                : unpaidTopup
                  ? 'No card is on file, so it can\'t be charged. Send the customer its link instead.'
                  : 'No card is on file, so only the credit balance can pay it.'}
            </p>
          </div>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={collectMutation.isPending}>Cancel</AlertDialogCancel>
            {(defaultCard || !unpaidTopup) && (
              <AlertDialogAction onClick={() => collectMutation.mutate()} disabled={collectMutation.isPending}>
                {collectMutation.isPending
                  ? <><Loader2 size={14} className="animate-spin mr-1.5" />Collecting…</>
                  : defaultCard ? `Charge ${formatCents(invoiceDueCents(invoice), invoice.currency)}` : 'Apply credit'}
              </AlertDialogAction>
            )}
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Withdraw Confirm — a plain Confirm/Cancel: an unpaid top-up was
          never issued and nothing is owed on it, so the typed confirmation
          that guards voiding an issued invoice does not apply. */}
      <AlertDialog open={showVoidConfirm && unpaidTopup} onOpenChange={(open) => { if (!open && !voidMutation.isPending) setShowVoidConfirm(false) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Withdraw this top-up?</AlertDialogTitle>
            <AlertDialogDescription>
              The customer&apos;s link stops working, and nothing is owed.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={voidMutation.isPending}>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={() => voidMutation.mutate()} disabled={voidMutation.isPending}>
              {voidMutation.isPending ? <><Loader2 size={14} className="animate-spin mr-1.5" />Withdrawing…</> : 'Withdraw'}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Void Confirm — short: what voiding does, then the one choice an
          operator most often gets wrong (void vs mark uncollectible). */}
      <TypedConfirmDialog
        open={showVoidConfirm && !unpaidTopup}
        onOpenChange={setShowVoidConfirm}
        title="Void invoice"
        description="The invoice is cancelled as if it was never owed, and any credits applied to it are returned. This can't be undone."
        confirmWord="VOID"
        confirmLabel="Void invoice"
        onConfirm={() => voidMutation.mutate()}
        loading={voidMutation.isPending}
      >
        {invoice.status !== 'uncollectible' && (
          <p className="text-xs text-muted-foreground">
            Void is for an invoice created by mistake. If the customer didn&apos;t pay, mark it uncollectible instead.
          </p>
        )}
        {/* Whether a later invoice bills a voided threshold invoice's
            charges depends on when the void lands (before or after the
            period's invoice is built), which this page does not know; the Invoices
            concept page (docs/concepts/invoices.md, Spend thresholds) and ADR-066's 2026-10-23
            amendment give each case. This line is true in all of them. */}
        {invoice.billing_reason === 'threshold' && (
          <p className="text-xs text-muted-foreground">
            This is a spend-threshold invoice. After a void, its charges may not be billed on any other invoice.
          </p>
        )}
      </TypedConfirmDialog>

      {/* Mark Uncollectible Confirm — Stripe-parity bad-debt write-off.
          Distinct from Void: invoice stays on the books, halts
          dunning, no credits reversed, no PaymentIntent cancelled.
          Subscription stays active (operator decides separately). */}
      <TypedConfirmDialog
        open={showMarkUncollectibleConfirm}
        onOpenChange={setShowMarkUncollectibleConfirm}
        title="Mark invoice uncollectible"
        description="Records this invoice as bad debt. The invoice stays on the books for audit, but payment retries stop and no further collection is attempted. If the payment provider later confirms the charge did go through, the invoice still settles as paid on its own."
        confirmWord="WRITE OFF"
        confirmLabel="Mark uncollectible"
        onConfirm={() => markUncollectibleMutation.mutate()}
        loading={markUncollectibleMutation.isPending}
      >
        {/* A written-off threshold invoice keeps its charges billed
            (ADR-066 amendment 2026-10-23). A later void can give them
            back to the period's invoice (before that invoice is built),
            so the line names it. */}
        {invoice.billing_reason === 'threshold' && (
          <p className="text-xs text-muted-foreground">
            The charges on this spend-threshold invoice will not be billed again. Voiding it later can change that.
          </p>
        )}
        {canPauseSubOnWriteOff ? (
          <div className="rounded-md border p-3 space-y-2">
            <div className="flex items-start gap-2">
              <Checkbox
                id="pause-sub-on-writeoff"
                checked={pauseSubOnWriteOff}
                onCheckedChange={(val) => setPauseSubOnWriteOff(val === true)}
                disabled={markUncollectibleMutation.isPending}
              />
              <Label htmlFor="pause-sub-on-writeoff" className="text-sm font-normal leading-snug">
                Also pause collection on this subscription
              </Label>
            </div>
            <p className="text-xs text-muted-foreground">
              {pauseSubOnWriteOff
                ? 'The subscription keeps drafting invoices for each cycle, but they stay drafts and nothing charges them. Retries already running on its other unpaid invoices continue.'
                : 'The subscription keeps billing and charging as normal. Writing off this invoice does not stop the next one.'}
            </p>
          </div>
        ) : subscription ? (
          <p className="text-xs text-muted-foreground">
            Collection on this subscription is already stopped, so writing off this invoice changes nothing about future billing.
          </p>
        ) : null}
      </TypedConfirmDialog>

      {/* Rotate public-token Confirm — defensive affordance for when the
          public URL has been shared where it shouldn't be (wider email
          thread, ticketing-system paste, archive leak). Not destructive to
          the invoice, and the fix for a stale link is to send the new one,
          so a plain confirm: typed words are for actions that move money or
          can't be put right. */}
      <AlertDialog open={showRotatePublicTokenConfirm} onOpenChange={(open) => { if (!open && !rotatePublicTokenMutation.isPending) setShowRotatePublicTokenConfirm(false) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Rotate public link?</AlertDialogTitle>
            <AlertDialogDescription>
              The current public link for this invoice stops working, and a new one replaces it. Any email or page with the old link needs the new one. Use this if the link was shared somewhere it shouldn't have been.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={rotatePublicTokenMutation.isPending}>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={() => rotatePublicTokenMutation.mutate()} disabled={rotatePublicTokenMutation.isPending}>
              {rotatePublicTokenMutation.isPending ? <><Loader2 size={14} className="animate-spin mr-1.5" />Rotating…</> : 'Rotate link'}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Record payment Dialog — Stripe-parity operator path for
          out-of-band collection. Amount is implicit (full amount_due);
          the optional note captures the operator's recording method
          (cheque #, wire reference, etc) for the audit trail. */}
      {showRecordPaymentDialog && (
        <Dialog open onOpenChange={(open) => { if (!open) { setShowRecordPaymentDialog(false); setRecordPaymentNote('') } }}>
          <DialogContent className="sm:max-w-md">
            <DialogHeader>
              <DialogTitle>Record offline payment</DialogTitle>
            </DialogHeader>
            <div className="space-y-3 py-2">
              <p className="text-sm text-muted-foreground">
                {unpaidTopup
                  ? `Record ${formatCents(invoiceDueCents(invoice), invoice.currency)} the customer paid outside Stripe (bank transfer, cheque, cash). The top-up is issued as a paid invoice, and its credit is added to their balance.`
                  : <>Mark this invoice paid for money received outside Stripe
                    (cheque, wire, cash). The full {formatCents(invoiceDueCents(invoice), invoice.currency)} is
                    recorded as paid.</>}
              </p>
              {/* The unreconciled consequence, stated BEFORE the operator
                  commits. Deliberately not a block — the money already
                  arrived, and refusing to record it would only make the books
                  wrong too. But nothing downstream will ever flag this:
                  recording the payment flips the invoice to paid, which drops
                  it out of the tax-reversal sweep's own predicate, so the
                  discrepancy becomes invisible at the moment it is created.
                  Server-computed, from the same source that BLOCKS the card
                  path. */}
              {invoice.recovery_warning?.message && (
                <div className="rounded-md border border-amber-200 bg-amber-50 px-3 py-2 dark:border-amber-500/20 dark:bg-amber-500/10">
                  <p className="text-xs text-amber-800 dark:text-amber-400">
                    <strong>Check before recording.</strong> {invoice.recovery_warning.message}
                  </p>
                </div>
              )}
              <div className="space-y-1.5">
                <Label htmlFor="record-payment-note">Reference (optional)</Label>
                <Input
                  id="record-payment-note"
                  value={recordPaymentNote}
                  onChange={(e) => setRecordPaymentNote(e.target.value)}
                  placeholder="Cheque #1234, Wire 2026-05-20, etc."
                  maxLength={200}
                  disabled={recordPaymentMutation.isPending}
                />
                <p className="text-xs text-muted-foreground">
                  Shown in the audit log.
                </p>
              </div>
            </div>
            <DialogFooter>
              <Button variant="outline" onClick={() => { setShowRecordPaymentDialog(false); setRecordPaymentNote('') }} disabled={recordPaymentMutation.isPending}>Cancel</Button>
              <Button onClick={() => recordPaymentMutation.mutate()} disabled={recordPaymentMutation.isPending}>
                {recordPaymentMutation.isPending ? 'Recording…' : 'Record payment'}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}

      {/* Email Modal */}
      {showEmailModal && (
        <EmailInvoiceDialog
          invoiceId={invoice.id}
          defaultEmail={customer?.email || ''}
          defaultCc={customer?.additional_emails || []}
          onClose={() => setShowEmailModal(false)}
          title={unpaidTopup ? 'Email top-up link' : 'Email invoice'}
          onSent={() => { setShowEmailModal(false); showOutcome(invoicePageOutcome('email_sent', invoice)) }}
        />
      )}

      {/* Credit Modal */}
      {showCreditModal && (
        <IssueCreditDialog
          invoice={invoice}
          existingCreditNotes={capCreditNotes}
          retryKeys={creditNoteKeys}
          onClose={() => setShowCreditModal(false)}
          onCreated={() => { setShowCreditModal(false); toast.success('Credit note issued'); invalidateAll() }}
        />
      )}

      {showRefundCredit && (
        <RefundUnusedCreditDialog
          invoice={invoice}
          customerName={customer?.display_name || invoice.bill_to_snapshot?.display_name || 'The customer'}
          retryKeys={refundCreditKeys}
          onClose={() => setShowRefundCredit(false)}
          onRefunded={(cn) => { setShowRefundCredit(false); invalidateAll(); showOutcome(refundOutcome(cn)) }}
        />
      )}

      {/* Add line item Modal */}
      {showAddLineItem && (
        <AddLineItemDialog
          invoiceId={invoice.id}
          currency={invoice.currency}
          taxInclusive={invoice.tax_inclusive}
          onClose={() => setShowAddLineItem(false)}
          onAdded={() => { setShowAddLineItem(false); toast.success('Line item added'); invalidateAll() }}
          onFailed={invalidateAll}
        />
      )}

      {/* PDF Preview */}
      {pdfPreviewUrl && (
        <div role="dialog" aria-modal="true" aria-label="Invoice PDF preview" className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 backdrop-blur-sm" onClick={() => { URL.revokeObjectURL(pdfPreviewUrl); setPdfPreviewUrl(null) }}>
          {/* flex column, and the iframe below takes flex-1 min-h-0 rather
              than h-full. h-full resolves against the SHELL (85vh), not the
              space left under the header, so the frame ran exactly one header
              past the bottom and overflow-hidden ate that strip — which on a
              PDF viewer is where the page controls sit. */}
          <div className="relative w-full max-w-4xl h-[85vh] bg-background rounded-2xl shadow-2xl overflow-hidden flex flex-col" onClick={e => e.stopPropagation()}>
            <div className="flex items-center justify-between px-6 py-3 border-b border-border">
              <h2 className="text-sm font-semibold text-foreground">Invoice Preview -- {invoiceLabel(invoice)}</h2>
              <Button variant="ghost" size="sm" onClick={() => { URL.revokeObjectURL(pdfPreviewUrl); setPdfPreviewUrl(null) }}>
                Close
              </Button>
            </div>
            <iframe src={pdfPreviewUrl} className="w-full flex-1 min-h-0" title="Invoice PDF preview" />
          </div>
        </div>
      )}
    </>
  )
}

// OperatorContextCard is the collapsed "Payment details" section below the
// invoice: tax retries, the Stripe payment id and the recovery schedule. The
// notice above the invoice says what is wrong and what to do; this section
// holds the supporting facts and never repeats the notice, nor the Stripe
// decline its Provider response already shows.
function OperatorContextCard({
  invoice,
  dunningRun,
}: {
  invoice: Invoice
  dunningRun?: DunningRun
}) {
  const taxState = invoice.tax_status === 'pending' ? 'Retrying' : null

  // Nothing to show → no section. A freshly finalized invoice awaiting its
  // first charge has no tax issue, no attempt and no recovery run.
  const hasAny =
    !!taxState ||
    (invoice.tax_retry_count ?? 0) > 0 ||
    !!invoice.tax_deferred_at ||
    !!invoice.stripe_payment_intent_id ||
    !!dunningRun
  if (!hasAny) return null

  return (
    <Card className="mt-6">
      <details className="group">
        <summary className="flex cursor-pointer select-none items-center gap-2 px-6 py-4 text-sm font-medium text-foreground">
          <ChevronRight size={14} aria-hidden className="text-muted-foreground transition-transform group-open:rotate-90" />
          Payment details
        </summary>
        <CardContent className="pt-0 text-sm">
          <dl className="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-2">
            {taxState && (
              <>
                <dt className="text-xs text-muted-foreground">Tax calculation</dt>
                <dd className="text-foreground">{taxState}</dd>
              </>
            )}

            {(invoice.tax_retry_count ?? 0) > 0 && (
              <>
                <dt className="text-xs text-muted-foreground">Tax retries</dt>
                <dd className="text-foreground">{invoice.tax_retry_count}</dd>
              </>
            )}

            {invoice.tax_deferred_at && (
              <>
                <dt className="text-xs text-muted-foreground">Tax first failed</dt>
                <dd className="text-foreground">{formatDateTime(invoice.tax_deferred_at)}</dd>
              </>
            )}

            {invoice.stripe_payment_intent_id && (
              <>
                <dt className="text-xs text-muted-foreground">Stripe payment ID</dt>
                <dd className="flex items-center gap-1.5 font-mono text-xs text-foreground">
                  {invoice.stripe_payment_intent_id}
                  <CopyButton text={invoice.stripe_payment_intent_id} />
                </dd>
              </>
            )}

            {dunningRun && (() => {
              // For a card-less invoice the scheduled recovery step can't
              // collect (it re-discovers no card, counts an attempt, sends a
              // reminder) — so labelling it "Next retry: <date>" told the
              // operator a charge would happen when it won't (2026-07-22
              // audit, P1-3). Relabel to "Next reminder" and, once the run
              // has escalated, drop the future-step line entirely. Real
              // decline recovery (has-card) keeps "Next retry". attempt 0 is
              // humanized to match the Dunning list's "No retries yet" (P2-2).
              // With every retry used, the scheduled step is the final
              // action (waiting for the invoice grace, or tried again after
              // it failed), never a charge: "Final step", not "Next retry".
              const finalStep = dunningFinalStepNext(dunningRun)
              const cardless =
                invoice.attention?.reason === 'no_payment_method' ||
                invoice.attention?.reason === 'dunning_exhausted'
              const escalated = dunningRun.state === 'escalated'
              const attemptLabel =
                dunningRun.attempt_count === 0
                  ? 'No retries yet'
                  : `${dunningRun.attempt_count} ${dunningRun.attempt_count === 1 ? 'retry' : 'retries'}`
              return (
                <>
                  <dt className="text-xs text-muted-foreground">Payment recovery</dt>
                  <dd className="text-foreground">
                    {escalated ? 'Ended' : dunningRun.state === 'active' ? 'Running' : dunningRun.state}
                    <span className="text-xs text-muted-foreground"> · {attemptLabel}</span>
                  </dd>

                  {dunningRun.next_action_at && !escalated && (
                    <>
                      <dt className="text-xs text-muted-foreground">{finalStep ? 'Final step' : cardless ? 'Next reminder' : 'Next retry'}</dt>
                      <dd className="text-foreground">
                        {formatDateTime(dunningRun.next_action_at)}
                        {finalStep && (
                          <span className="block text-xs text-muted-foreground">All retries used. No more charges; the retry policy's final action runs then.</span>
                        )}
                        {cardless && !finalStep && (
                          <span className="block text-xs text-muted-foreground">Won't charge until a card is added.</span>
                        )}
                        {invoice.attention?.code === 'payment.page_open' && (
                          <span className="block text-xs text-muted-foreground">On hold while the customer's payment page is open.</span>
                        )}
                      </dd>
                    </>
                  )}
                </>
              )
            })()}
          </dl>
        </CardContent>
      </details>
    </Card>
  )
}

function AddLineItemDialog({ invoiceId, currency, taxInclusive, onClose, onAdded, onFailed }: {
  invoiceId: string; currency: string; taxInclusive: boolean; onClose: () => void; onAdded: () => void
  // Reads the invoice again: a try that failed may still have added the line.
  onFailed: () => void
}) {
  // One Idempotency-Key per dialog open, sent with every submit from it. A
  // draft's lines cannot be removed, so a click after a lost answer must get
  // the first line back, not add a second one. The dialog unmounts on close,
  // so the next open makes a new key. That is why it cannot close while a
  // try is out: the line may land after the page reloads, and a new opening
  // would add it again.
  const [idemKey] = useState(() => crypto.randomUUID())
  const [description, setDescription] = useState('')
  const [lineType, setLineType] = useState('add_on')
  const [quantity, setQuantity] = useState('1')
  const [unitAmount, setUnitAmount] = useState('')
  const [saving, setSaving] = useState(false)
  const [descriptionError, setDescriptionError] = useState('')
  const [quantityError, setQuantityError] = useState('')
  const [amountError, setAmountError] = useState('')
  // Read exactly or refused under the box: parseInt cut "2.7" to 2 and read
  // a blank quantity as 1, and the price was rounded to cents.
  const qty = wholeUnits(quantity)
  const unitCents = dollarsToWholeCents(unitAmount)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    const descErr = description.trim() ? '' : 'Description is required'
    const qtyErr = qty === null ? 'Enter a whole number, 1 or more.' : ''
    const amtErr = unitCents === null
      ? amountInputError(unitAmount, '10.00', true)
      : unitCents === 0 ? 'Unit amount must be greater than 0' : ''
    setDescriptionError(descErr)
    setQuantityError(qtyErr)
    setAmountError(amtErr)
    if (descErr || qtyErr || amtErr || qty === null || unitCents === null) return
    setSaving(true)
    try {
      await api.addInvoiceLineItem(invoiceId, {
        description: description.trim(),
        line_type: lineType,
        quantity: qty,
        unit_amount_cents: unitCents,
      }, idemKey)
      onAdded()
    } catch (err) {
      onFailed()
      showApiError(err, 'Failed to add line item')
    } finally {
      setSaving(false)
    }
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !saving) onClose() }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Add line item</DialogTitle>
        </DialogHeader>
        <form onSubmit={handleSubmit} noValidate className="space-y-4">
          <div className="space-y-2">
            <Label htmlFor="description">Description</Label>
            <Input id="description" value={description} onChange={e => { setDescription(e.target.value); setDescriptionError('') }} placeholder="e.g. Setup fee, Consulting hours" maxLength={500} />
            {descriptionError && <p className="text-xs text-destructive">{descriptionError}</p>}
          </div>
          <div className="space-y-2">
            <Label>Type</Label>
            {/* items maps value→label so <SelectValue> renders the label,
                not the raw code (Base UI). Reuses the existing
                LINE_TYPE_LABELS record as the single source of truth. */}
            <Select items={LINE_TYPE_LABELS} value={lineType} onValueChange={(v) => setLineType(v ?? '')}>
              <SelectTrigger className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="add_on">{LINE_TYPE_LABELS.add_on}</SelectItem>
                <SelectItem value="base_fee">{LINE_TYPE_LABELS.base_fee}</SelectItem>
                <SelectItem value="usage">{LINE_TYPE_LABELS.usage}</SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-2">
              <Label htmlFor="quantity">Quantity</Label>
              <Input id="quantity" type="number" min={1} step={1} value={quantity}
                aria-invalid={quantityError ? true : undefined}
                onChange={e => { setQuantity(e.target.value); setQuantityError('') }} />
              {quantityError && <p className="text-xs text-destructive">{quantityError}</p>}
            </div>
            <div className="space-y-2">
              <Label htmlFor="unitAmount">Unit price ({getCurrencySymbol(currency)})</Label>
              <Input id="unitAmount" type="text" inputMode="decimal" value={unitAmount}
                aria-invalid={amountError ? true : undefined}
                onChange={e => { setUnitAmount(e.target.value); setAmountError('') }} placeholder="10.00" />
              {amountError && <p className="text-xs text-destructive">{amountError}</p>}
            </div>
          </div>
          {qty !== null && unitCents !== null && (
            <p className="text-sm text-muted-foreground">
              {/* The same integer cents the submit sends, so the preview never
                  drifts from the line the invoice gets. */}
              Total: {formatCents(qty * unitCents, currency)}
            </p>
          )}
          {/* The draft's terms were fixed when it was created; a price typed
              here is read in them, whatever the account's setting is now. */}
          <p className="text-xs text-muted-foreground">{taxTerms(taxInclusive)}</p>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={saving}>Cancel</Button>
            <Button type="submit" disabled={saving}>
              {saving ? <><Loader2 size={14} className="animate-spin mr-2" />Adding...</> : 'Add line item'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function EmailInvoiceDialog({ invoiceId, title, defaultEmail, defaultCc, onClose, onSent }: {
  invoiceId: string; title: string; defaultEmail: string; defaultCc: string[]; onClose: () => void; onSent: () => void
}) {
  const form = useForm<EmailFormData>({
    resolver: zodResolver(emailSchema),
    defaultValues: { email: defaultEmail, additional_emails: defaultCc.join(', ') },
  })
  const { register, handleSubmit, formState: { errors, isSubmitting } } = form

  const onSubmit = handleSubmit(async (data) => {
    try {
      // Always send the explicit list the operator sees in the field —
      // an emptied field means "primary only" (ADR-082 tri-state).
      const cc = data.additional_emails.split(',').map(s => s.trim()).filter(Boolean)
      await api.sendInvoiceEmail(invoiceId, data.email, cc)
      onSent()
    } catch (err) {
      applyApiError(form, err, ['email', 'additional_emails'], { toastTitle: 'Failed to send email' })
    }
  })

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
        </DialogHeader>
        <form onSubmit={onSubmit} noValidate className="space-y-4">
          <div className="space-y-2">
            <Label htmlFor="email">Recipient email</Label>
            <Input id="email" type="email" placeholder="customer@example.com" maxLength={254} {...register('email')} />
            {errors.email && <p className="text-xs text-destructive">{errors.email.message}</p>}
          </div>
          <div className="space-y-2">
            <Label htmlFor="additional_emails">CC</Label>
            <Input id="additional_emails" placeholder="finance@customer.com, ap@customer.com" {...register('additional_emails')} />
            <p className="text-xs text-muted-foreground">Separate with commas. Clear the field to email only the recipient.</p>
            {errors.additional_emails && <p className="text-xs text-destructive">{errors.additional_emails.message}</p>}
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" disabled={isSubmitting}>
              {isSubmitting ? <><Loader2 size={14} className="animate-spin mr-2" />Sending...</> : 'Send email'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
