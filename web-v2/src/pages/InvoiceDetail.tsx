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
import { api, downloadPDF, formatCents, formatRate, formatLineQuantity, formatTaxRate, type Invoice as ApiInvoice, type CreditNote } from '@/lib/api'
import { taxReversalText } from '@/lib/creditNoteTax'
import { formatCivilPeriod, formatInvoiceDate, formatYMDInTZ, usageFilterEndYMD } from '@/lib/dates'
import { RefundUnusedCreditDialog } from '@/components/RefundUnusedCreditDialog'
import { CardRefundActions } from '@/components/CardRefundActions'
import { adjustmentNotes, channelDescription, returnedAnotherWayBadge } from '@/lib/creditNoteRefunds'
import { canRefundUnusedCredit, refundOutcome } from '@/lib/topupRefund'
import { newRetryKeys } from '@/lib/retryKeys'
import { pollIntervalForInvoice } from '@/lib/invoicePolling'
import { taxRowsByPlaceAndRate } from '@/lib/taxRows'
import { collectOutcome, invoicePageOutcome } from '@/lib/actionOutcomes'
import { emailActionState } from '@/lib/emailOffNotices'
import { showOutcome } from '@/lib/outcomeToast'
import { arrivalConfirm } from '@/lib/sellCredit'
import { InvoiceAttention } from '@/components/InvoiceAttention'
import { RecordedFromStripeTag, StripeRefundActions, StripeRefundLine } from '@/components/StripeRefundActions'
import { flaggedStripeRefunds } from '@/lib/stripeRefunds'
import { ActivityList, ActivityZone } from '@/components/ActivityList'
import { Callout } from '@/components/Callout'
import { finalizeConfirmLines, genericActions, pickInvoiceNotice, writtenOffPlanLine } from '@/lib/invoiceNotice'
import { creditLastsText, hasDocument, invoiceActionWords, invoiceLabel, isUnpaidTopup, menuOffersLink, issueDates, paidCreditLastsText, sellerBlock, sellerMissing, showsActivity, topupCredit, SELLER_SETTINGS_PATH } from '@/lib/invoiceDocument'
import { authApi } from '@/lib/auth'
import { useAuth } from '@/contexts/AuthContext'
import { useNowResolver } from '@/hooks/useNow'
import { classifyError, errorSentence } from '@/lib/errorCopy'
import { useGetInvoice, useListInvoiceStripeRefunds } from '@/lib/gen/queries.gen'
import type { Invoice } from '@/lib/gen/schemas/invoice'
import type { InvoiceLineItem as LineItem } from '@/lib/gen/schemas/invoiceLineItem'
import { applyApiError, showApiError } from '@/lib/formErrors'
import { ownReasonLegends, taxReasonLabel } from '@/lib/taxReasons'
import { DueBadge } from '@/components/DueBadge'
import { invoiceStatus } from '@/lib/statusLabels'
import { StatusBadge } from '@/components/StatusBadge'
import { cn } from '@/lib/utils'
import { creditNoteReasonLabel } from '@/lib/status'
import { cardLabel } from '@/lib/paymentMethodCopy'
import { awaitingCredit, hasUnclearCharge, invoiceAwaitingPayment, invoiceCanCollect, invoiceDueCents, invoicePaymentInFlight, invoiceShowsCollect, openForPayment, paidFromCredit } from '@/lib/invoiceTerminal'
import { UnclearChargeWarning } from '@/components/UnclearChargeWarning'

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
import { TypedConfirmDialog } from '@/components/TypedConfirmDialog'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent,
  AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import {
  Table, TableBody, TableCell, TableHead, TableHeader, TableRow,
} from '@/components/ui/table'

import { Loader2, Mail, Link2, RotateCw, RotateCcw, MoreHorizontal, Download, Eye, XCircle, Receipt, History, ArrowRight, FileX, ChevronRight } from 'lucide-react'
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem,
  DropdownMenuSeparator, DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { CopyButton } from '@/components/CopyButton'
import { DetailBreadcrumb } from '@/components/DetailBreadcrumb'
import { DetailSkeleton } from '@/components/ui/DetailSkeleton'
import { stripeKeyState } from '@/lib/stripeVerify'

// taxTerms says whether the prices include tax. That is fixed when the invoice
// is made, so it stays right after the account's setting changes.
function taxTerms(taxInclusive: boolean): string {
  return taxInclusive ? 'Prices include tax' : 'Prices exclude tax'
}

// showTaxTerms says whether to show that. Show it on a draft, whose tax is not
// known yet, and on an invoice with a tax row: tax, reverse charge or exempt.
// An invoice without tax does not need it.
function showTaxTerms(inv: {
  status: string; tax_amount_cents: number; tax_reverse_charge?: boolean; tax_exempt_reason?: string
}): boolean {
  const showsTaxRow = inv.tax_amount_cents > 0 || !!inv.tax_reverse_charge || !!inv.tax_exempt_reason
  return inv.status === 'draft' || showsTaxRow
}

// TaxReversedLine shows taxReversalText, for notes from before and after the
// payment.
function TaxReversedLine({ cn, currency, invoiceTaxed }: { cn: CreditNote; currency: string; invoiceTaxed: boolean }) {
  const text = taxReversalText(cn, currency, invoiceTaxed)
  if (!text) return null
  const taxTxID = cn.tax_transaction_id
  return (
    <div
      className="text-[11px] mt-0.5 leading-snug pl-3 text-muted-foreground"
      title={taxTxID ? `Stripe Tax reversal: ${taxTxID}` : undefined}
    >
      {text}
    </div>
  )
}

// The source of the invoice's tax, for the line at the bottom.
const TAX_SOURCE_LABELS: Record<string, string> = {
  manual: 'Your tax rate',
  stripe_tax: 'Stripe Tax',
}

const LINE_TYPE_LABELS: Record<string, string> = {
  base_fee: 'Base fee',
  usage: 'Usage',
  add_on: 'Add-on',
}

function formatLineType(raw: string): string {
  return LINE_TYPE_LABELS[raw] || raw.replace(/_/g, ' ').replace(/\b\w/g, c => c.toUpperCase())
}

const emailSchema = z.object({
  email: z.string().min(1, 'Email is required').email('Invalid email address'),
  // More addresses for copies, with commas (ADR-082). Empty means only the main
  // one. The server checks each and allows at most 10.
  additional_emails: z.string(),
})
type EmailFormData = z.infer<typeof emailSchema>

// Names for the parts of the activity that could not be loaded. There is one
// for each part that the server can name (degrade in
// internal/invoice/handler_timeline.go).
const LANE_LABELS: Record<string, string> = {
  audit: 'action history',
  credit_notes: 'credit notes',
  emails: 'customer notifications',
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
  const [showRefundCredit, setShowRefundCredit] = useState(false)
  // The Idempotency-Keys of the refund. Keep them here and not in the dialog.
  // If the result of a try is unknown and the operator opens the dialog again,
  // the next try must send the same key.
  const [refundCreditKeys] = useState(newRetryKeys)
  const [pdfPreviewUrl, setPdfPreviewUrl] = useState<string | null>(null)

  useEffect(() => {
    return () => { if (pdfPreviewUrl) URL.revokeObjectURL(pdfPreviewUrl) }
  }, [pdfPreviewUrl])

  // Escape closes the PDF preview. It is not one of our Dialogs, which do that
  // themselves.
  useEffect(() => {
    if (!pdfPreviewUrl) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') { URL.revokeObjectURL(pdfPreviewUrl); setPdfPreviewUrl(null) }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [pdfPreviewUrl])

  // Keep this key and not the generated one, because the other requests here
  // use ['invoice', id] to load the invoice again.
  //
  // While a payment is on its way, the page asks again every few seconds
  // (pollIntervalForInvoice), so that "Confirming payment" turns to "Paid" by
  // itself. Once the invoice is paid or voided, it stops.
  const { data: invoiceData, isLoading, error: loadError, refetch } = useGetInvoice(id!, {
    query: {
      queryKey: ['invoice', id],
      refetchInterval: (query) => pollIntervalForInvoice(query.state.data?.invoice as ApiInvoice | undefined),
    },
  })

  const invoice = invoiceData?.invoice
  // The words for the actions. An unpaid top-up has a "payment link".
  const words = invoiceActionWords(invoice ?? {})
  const lineItems: LineItem[] = invoiceData?.line_items ?? []

  // How many lines use each meter. With more than one, such as input and output
  // tokens, the link of each line opens the same events, and its text has to
  // say so.
  const linesPerMeter = useMemo(() => {
    const n: Record<string, number> = {}
    for (const l of lineItems) {
      if (l.line_type === 'usage' && l.meter_id) n[l.meter_id] = (n[l.meter_id] ?? 0) + 1
    }
    return n
  }, [lineItems])

  // usageEventsHref returns the link to the usage events behind a line, or
  // null. Only a usage line has a meter. A fee has no events.
  //
  // The link filters by customer, meter and period, but not by the labels of
  // the price. So it shows exactly this line's events if the meter has one
  // price, and otherwise more.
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
  // The plan that was billed, for its name. A subscription from an older
  // release may have no plan. Then its own name is shown, without a link.
  const { data: billedPlan } = useQuery({
    queryKey: ['plan', subscription?.plan_id],
    queryFn: () => api.getPlan(subscription!.plan_id!),
    enabled: !!subscription?.plan_id,
  })

  // The current time, for Due in N days, Past due and "since X ago". It is new
  // in each render, so an open page turns to Past due by itself. Until the
  // invoice has loaded, the badges show only the stored status.
  const now = useNowResolver()(invoice)

  const { data: creditNotesData } = useQuery({
    queryKey: ['invoice-credit-notes', id],
    queryFn: async () => {
      // Every credit note of the invoice, from all pages.
      const cn = await api.listInvoiceCreditNotes(id!)
      return cn.data || []
    },
    enabled: !!id,
  })
  const allCreditNotes = creditNotesData ?? []
  // Only notes that took effect. An older release could void a note.
  const creditNotes = allCreditNotes.filter(n => n.status === 'issued')

  // Load the activity as often as the invoice. Otherwise the page could say
  // "Paid" while the activity still shows the payment as open.
  const { data: timelineData } = useQuery({
    queryKey: ['invoice-timeline', id],
    queryFn: () => api.getPaymentTimeline(id!),
    enabled: !!id && !!invoice && showsActivity(invoice),
    refetchInterval: pollIntervalForInvoice(invoice as ApiInvoice | undefined),
  })
  // Each row has the date on which it took effect (ADR-104).
  const timeline = timelineData?.events ?? []
  // The rows in the words and the order of the server (ADR-128).
  const timelineLines = timeline.flatMap(e => (e.line ? [e.line] : []))
  // The parts that could not be loaded, such as credit notes or emails. Say so,
  // or it would look as if there were none.
  const timelineDegraded = timelineData?.degraded ?? []
  const timelineTruncated = timelineData?.truncated ?? false

  // The customer's cards. The page uses them in three places:
  //
  // - A paid invoice shows the card. It is the default card of today, which may
  //   not be the one that was charged, because the invoice does not store that.
  // - Collect payment needs a default card.
  // - The question before Finalize says whether a card is charged or an email
  //   sent.
  const { data: paymentMethodsList } = useQuery({
    queryKey: ['customer-payment-methods', invoice?.customer_id],
    queryFn: () => api.listCustomerPaymentMethods(invoice!.customer_id),
    enabled: !!invoice?.customer_id,
  })
  const defaultCard = (paymentMethodsList?.data ?? []).find(pm => pm.is_default)
  const hasPaymentMethod = !!defaultCard

  // Show Payment details only while the invoice waits for its payment. A draft
  // has no payment yet, and for a paid, voided or written-off invoice nothing
  // is left to do.
  const showOperatorContext = !!invoice && invoiceAwaitingPayment(invoice)

  const { data: settings, isSuccess: settingsLoaded } = useTenantSettings()

  // Whether the server can send email. The question before Finalize and Email
  // invoice depend on it.
  const { data: whoami } = useQuery({
    queryKey: ['whoami'],
    queryFn: () => authApi.whoami(),
    enabled: !!invoice,
    staleTime: Infinity,
  })

  // Whether Stripe is connected in this mode. Without it, no card is charged,
  // and the question before Finalize says so. Settings uses the same query key,
  // so connecting it there updates this.
  const { user } = useAuth()
  const { data: stripeCreds } = useQuery({
    queryKey: ['stripe-credentials'],
    queryFn: () => api.listStripeCredentials(),
    enabled: invoice?.status === 'draft' && !!user,
  })
  // Stripe refused this key, so nothing can be charged. Count it as not
  // connected.
  const stripeConnected = stripeCreds && user ? stripeKeyState(stripeCreds.data, user.livemode) === 'connected' : undefined

  // Refunds that someone made in Stripe and not here (ADR-134). The notice
  // offers Record, Attach and Dismiss for each. Load them only if the notice
  // can be about them: for its own reason, or for a payment anomaly, which
  // keeps its reason but names the refund too (withRefundedInStripe).
  const attentionReason = invoice?.attention?.reason
  const { data: stripeRefundsData } = useListInvoiceStripeRefunds(id!, undefined, {
    query: {
      queryKey: ['invoice-stripe-refunds', id],
      enabled: !!id && (attentionReason === 'refunded_in_stripe' || attentionReason === 'payment_anomaly'),
    },
  })
  const flaggedRefunds = flaggedStripeRefunds(stripeRefundsData?.data)

  const invalidateAll = () => {
    queryClient.invalidateQueries({ queryKey: ['invoice', id] })
    queryClient.invalidateQueries({ queryKey: ['invoice-stripe-refunds', id] })
    queryClient.invalidateQueries({ queryKey: ['credit-notes'] })
    queryClient.invalidateQueries({ queryKey: ['invoice-credit-notes', id] })
    queryClient.invalidateQueries({ queryKey: ['invoice-timeline', id] })
    queryClient.invalidateQueries({ queryKey: ['invoices'] })
    // Home and the customer's page show this invoice too.
    queryClient.invalidateQueries({ queryKey: ['dashboard-recent-invoices'] })
    queryClient.invalidateQueries({ queryKey: ['dashboard-overview'] })
    if (invoice?.customer_id) {
      queryClient.invalidateQueries({ queryKey: ['customer-overview', invoice.customer_id] })
    }
    // Voiding and refunding unused credit change the customer's balance, so
    // load every figure with money again.
    invalidateMoneySurfaces(queryClient, { customerId: invoice?.customer_id, invoiceId: id })
  }

  const finalizeMutation = useMutation({
    mutationFn: () => api.finalizeInvoice(id!),
    onSuccess: () => { invalidateAll(); setShowFinalizeConfirm(false); toast.success(`Invoice ${invoice?.invoice_number} finalized`) },
    // Someone else may have finalized or voided it, so load the page again. The
    // dialog stays open with the reason.
    onError: () => invalidateAll(),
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
    // The answer says what happened: paid by card or from credit, still
    // confirming, or a result that came in during the call.
    onSuccess: (updated) => { invalidateAll(); setShowCollectConfirm(false); showOutcome(collectOutcome(updated)) },
    // If the server refused, nothing was charged, and "Couldn't charge" is
    // right. Without a clear answer, errorToast says "result unknown", because
    // the card may have been charged.
    //
    // Load the page again in both cases. A request that failed can still have
    // changed something, such as the credit that is used before a 409
    // (concurrent_change).
    onError: (err) => { invalidateAll(); setShowCollectConfirm(false); showApiError(err, "Couldn't charge") },
  })

  // Records money that came another way, such as a cheque or a bank transfer.
  // It works for an unpaid invoice, and for one written off by v0.12.0 or
  // older.
  const [showRecordPaymentDialog, setShowRecordPaymentDialog] = useState(false)
  const [recordPaymentNote, setRecordPaymentNote] = useState('')

  // Sell credit sends the operator here with ?next=, which opens the question
  // for the way that the customer pays (lib/sellCredit). Money and emails go
  // out only from there. Read it once and take it out of the address. The email
  // form waits for the customer, because it needs the address.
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
      toast.success(`${words.Link} rotated — previous URL no longer works`)
    },
    onError: err => showApiError(err, `Failed to rotate ${words.link}`),
  })

  const acting = finalizeMutation.isPending || voidMutation.isPending || collectMutation.isPending || rotatePublicTokenMutation.isPending

  // The link to the customer's page for this invoice. It starts with the
  // address of this dashboard. If the customer's pages are on another one, set
  // VITE_HOSTED_INVOICE_BASE_URL.
  const hostedInvoiceBase = import.meta.env.VITE_HOSTED_INVOICE_BASE_URL || window.location.origin
  const publicInvoiceURL = invoice?.public_token ? `${hostedInvoiceBase}/invoice/${invoice.public_token}` : ''

  const copyPublicLink = async () => {
    if (!publicInvoiceURL) return
    try {
      await navigator.clipboard.writeText(publicInvoiceURL)
      toast.success(`${words.Link} copied to clipboard`)
    } catch {
      toast.error('Failed to copy — you can select the URL manually')
    }
  }

  const loading = isLoading
  const error = loadError instanceof Error ? loadError.message : loadError ? String(loadError) : null

  // A top-up gets its number when it is paid. Without a payment it never has
  // one.
  const pageTitle = invoice ? invoiceLabel(invoice) : undefined
  usePageTitle(pageTitle)

  if (loading) {
    return <DetailSkeleton to="/invoices" parentLabel="Invoices" />
  }

  // There is no such invoice. Offer no Retry, because it would not help, and do
  // not show the server's message.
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

  // If a later load fails, keep the page and show StaleNotice. Show the error
  // only if the page never loaded.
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
  // If Stripe has not said whether a charge worked, the operator can still void
  // the invoice or record a payment. The questions before these say that a
  // payment that comes in later is flagged for a refund (UnclearChargeWarning).
  const owedToCredit = awaitingCredit(invoice)
  const ownLegends = ownReasonLegends(lineItems.map(l => l.tax_reason), owedToCredit)
  const unclearCharge = hasUnclearCharge(invoice)
  // Also for an invoice written off by v0.12.0 or older, because money that
  // came in must be recorded (ADR-110). Never for a usage invoice that is still
  // open. Only credit pays it, and the server refuses. Money for it goes on a
  // top-up.
  const showRecordOffline = invoice.status === 'uncollectible' ||
    (!paidFromCredit(invoice) && (invoiceCanCollect(invoice) || (unclearCharge && invoice.status === 'finalized')))
  // Do not offer the email on a draft, on a voided invoice or while a payment
  // is on its way. It asks the customer to pay, so the server refuses. An
  // unpaid top-up is the one draft that is sent, because its email is its
  // payment link.
  const sendable = invoice.status !== 'draft' || openForPayment(invoice)
  // For an unpaid top-up, the menu offers the payment link only if the notice
  // does.
  const showEmailInvoice = sendable && invoice.status !== 'voided' && !invoicePaymentInFlight(invoice) && menuOffersLink(invoice, 'email_payment_link')
  const emailItem = emailActionState(whoami?.smtp_configured)
  const showCopyLink = !!invoice.public_token && sendable && menuOffersLink(invoice, 'copy_payment_link')
  // An unpaid top-up is a draft, which its payment issues. Voiding it withdraws
  // the offer. It has no PDF until it is paid.
  const unpaidTopup = isUnpaidTopup(invoice)
  // While its charge is on its way, the server refuses every action on a
  // top-up, also Withdraw.
  const topupChargeInFlight = unpaidTopup && invoicePaymentInFlight(invoice)
  // What a top-up sells: the credit and how long it is valid.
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
          {/* Says what to do next with a draft. Its payment status means
              nothing yet, so the badge for it is hidden. */}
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
        {/* One button for the next step, and a menu for everything else. */}
        <div className="flex flex-wrap items-center gap-2">
          <Button variant="outline" size="sm"
            onClick={() => navigate(`/audit-log?resource_type=invoice&resource_id=${invoice.id}`)}>
            <History size={14} className="mr-1.5" />
            Audit log
          </Button>
          {/* The next step. Void and the other actions are in the menu. */}
          {/* Not for a top-up, which its payment issues. The server refuses
              Finalize. */}
          {invoice.status === 'draft' && !unpaidTopup && (
            <Button size="sm" onClick={() => { finalizeMutation.reset(); setShowFinalizeConfirm(true) }} disabled={acting}>
              {finalizeMutation.isPending ? <><Loader2 size={14} className="animate-spin mr-1.5" />Finalizing…</> : 'Finalize'}
            </Button>
          )}

          {/* Without a card, leave the button out. The notice already says what
              to do. */}
          {/* Also leave it out if the bank refused the card for good. The
              server refuses to charge it, and the notice offers Update payment
              method. */}
          {invoiceShowsCollect(invoice, hasPaymentMethod, invoice.attention?.reason) && invoice.attention?.code !== 'payment.card_refused' && (
            <Button size="sm" onClick={() => setShowCollectConfirm(true)} disabled={acting}>
              {collectMutation.isPending ? <><Loader2 size={14} className="animate-spin mr-1.5" />Collecting…</> : 'Collect payment'}
            </Button>
          )}

          {/* For an invoice that is paid, voided or written off, the PDF is
              what an operator most often wants. */}
          {(invoice.status === 'paid' || invoice.status === 'voided' || invoice.status === 'uncollectible') && hasDocument(invoice) && (
            <Button size="sm" onClick={() => downloadPDF(invoice.id, invoiceLabel(invoice))}>
              <Download size={14} className="mr-1.5" />
              Download PDF
            </Button>
          )}

          {/* Everything else, in this order: record a payment; email or share
              the link; the PDF and the refund of unused credit; and last,
              behind a line, Void.

              Always show the menu, so that its button stays in the same place. */}
          <DropdownMenu>
            <DropdownMenuTrigger render={<Button variant="outline" size="sm" disabled={acting} aria-label="More invoice actions" />}>
              <MoreHorizontal size={16} />
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-56">
              {showRecordOffline && (
                <DropdownMenuItem onClick={() => setShowRecordPaymentDialog(true)} disabled={acting}>
                  <Receipt size={14} className="mr-2" />
                  {words.recordPayment}
                </DropdownMenuItem>
              )}
              {showRecordOffline && <DropdownMenuSeparator />}

              {showEmailInvoice && (
                <DropdownMenuItem onClick={() => setShowEmailModal(true)} disabled={acting || emailItem.disabled}>
                  <Mail size={14} className="mr-2 self-start mt-0.5" />
                  <span>
                    {words.emailLink}
                    {emailItem.note && <span className="block text-xs text-muted-foreground">{emailItem.note}</span>}
                  </span>
                </DropdownMenuItem>
              )}
              {showCopyLink && (
                <DropdownMenuItem onClick={copyPublicLink} disabled={acting}>
                  <Link2 size={14} className="mr-2" />
                  {words.copyLink}
                </DropdownMenuItem>
              )}
              {showCopyLink && invoice.status !== 'paid' && (
                <DropdownMenuItem onClick={() => setShowRotatePublicTokenConfirm(true)} disabled={acting}>
                  <RotateCw size={14} className="mr-2" />
                  {words.rotateLink}
                </DropdownMenuItem>
              )}
              {(showEmailInvoice || showCopyLink) && <DropdownMenuSeparator />}

              {/* A top-up has no PDF until it is paid. */}
              {hasDocument(invoice) && (<>
              <DropdownMenuItem
                onClick={async () => {
                  try {
                    const res = await fetch(`/v1/invoices/${invoice.id}/pdf`, { credentials: 'same-origin' })
                    // Without this, the text of the error would be shown as if
                    // it were the PDF.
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
              {/* On a paid top-up, credit that is not used can be refunded. */}
              {canRefundUnusedCredit(invoice) && (
                <DropdownMenuItem onClick={() => setShowRefundCredit(true)} disabled={acting}>
                  <RotateCcw size={14} className="mr-2" />
                  Refund unused credit
                </DropdownMenuItem>
              )}

              {/* An invoice can be voided also while Stripe has not said
                  whether its charge worked. A top-up has to wait for that. */}
              {invoice.status !== 'voided' && invoice.status !== 'paid' &&
                !topupChargeInFlight && (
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

      {/* The most important facts at the top: the status, what is owed and by
          when, and whose invoice it is. The document below looks like the PDF. */}
      <Card className="mb-6" data-testid="invoice-summary">
        <CardContent className="p-0">
          <div className="grid grid-cols-2 divide-border md:flex md:divide-x">
            <div className="min-w-0 px-6 py-4 md:flex-1">
              <p className="text-sm text-muted-foreground">Status</p>
              <div className="mt-1 flex flex-wrap items-center gap-2">
                <StatusBadge status={invoiceStatus(invoice, now)} />
                {/* Only the date, because the badge says Paid or Void. */}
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
            {/* The total of a top-up is its price. Show the credit that it
                sells as well. */}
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
                {/* The words of the document (issueDates), so that a draft says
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

      {/* At most one notice: from the server, or that the invoice was written
          off (pickInvoiceNotice says which goes first). More facts are in
          "Payment details" below. */}
      {notice === 'written_off' && (() => {
        const subLine = writtenOffPlanLine(subscription)
        // For an invoice that you made. The card is only for your new invoices,
        // because a written-off invoice is never charged (ADR-113). Usage
        // invoices are never charged to a card at all.
        const showCardLine = invoiceDueCents(invoice) > 0 && !hasPaymentMethod && !paidFromCredit(invoice)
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
            {/* The main button is beside the main sentence. The lines about the
                plan and the card are less important. */}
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
                {subLine.openCustomer && (
                  <Link to={`/customers/${invoice.customer_id}`} className="inline-flex items-center text-primary hover:underline">
                    Open customer <ChevronRight size={14} aria-hidden />
                  </Link>
                )}
              </p>
            )}
            {showCardLine && (
              <div className="flex flex-wrap items-center gap-x-3 gap-y-2 pt-1">
                <span>
                  No card on file. A card the customer adds is used for invoices you make, never this one.
                  To send them a link to add one, open the customer page.
                </span>
                <Button size="sm" variant="outline" render={<Link to={`/customers/${invoice.customer_id}`} />}>
                  Open customer page
                </Button>
              </div>
            )}
          </Callout>
        )
      })()}

      {/* The notice from the server, with its reason and its buttons (ADR-009). */}
      {notice === 'attention' && (
        <InvoiceAttention
          invoice={invoice as unknown as ApiInvoice}
          onChargeNow={() => setShowCollectConfirm(true)}
          // Opens the email dialog, where the operator checks the address and
          // sends the payment link.
          onEmailPaymentLink={() => setShowEmailModal(true)}
          emailPaymentLinkOff={emailItem.note}
          // For the notice on an unpaid top-up, the same actions as in the
          // menu. For a payment that the customer must confirm, the notice
          // offers the link if the server cannot send email.
          onCopyPaymentLink={copyPublicLink}
          onRecordPayment={() => setShowRecordPaymentDialog(true)}
          // Record as credit note, Attach and Dismiss, for each refund that was
          // made in Stripe.
          extraActions={flaggedRefunds.length > 0 ? (
            <StripeRefundActions
              invoice={invoice}
              refunds={flaggedRefunds}
              creditNotes={allCreditNotes}
              noticeActions={invoice.attention?.actions ?? []}
              primary={genericActions(invoice.attention?.actions).length === 0}
              onChanged={invalidateAll}
            />
          ) : undefined}
          acting={acting}
          charging={collectMutation.isPending}
          now={now}
        />
      )}

      {/* Invoice Document */}
      <Card className={cn(
        'relative overflow-hidden',
        invoice.status === 'voided' && 'border-destructive/30'
      )}>
        {/* A draft has the same mark as in the PDF, because nobody owes it yet.
            It is smaller on a phone, so that the word fits. An unpaid top-up
            has none, because it only waits for the money. */}
        {invoice.status === 'draft' && !unpaidTopup && (
          <span aria-hidden data-testid="draft-watermark" className="pointer-events-none absolute inset-0 flex items-center justify-center select-none text-[4.5rem] sm:text-[7rem] font-bold tracking-widest text-foreground/[0.04] -rotate-12">
            DRAFT
          </span>
        )}
        <CardContent className="relative p-8 sm:p-10">
          {/* Document Header */}
          <div className="flex items-start justify-between">
            <div>
              {/* The seller's name, or nothing. Never put in a name of our own. */}
              {seller.name && (
                <p className="text-2xl font-bold tracking-tight text-foreground">{seller.name}</p>
              )}
              {seller.addressLines.map((line, i) => (
                <p key={i} className="text-sm text-muted-foreground mt-1">{line}</p>
              ))}
            </div>
            <div className="text-right">
              {/* A top-up is an invoice only when it is paid. */}
              <p className="text-sm font-medium uppercase tracking-widest text-muted-foreground">{unpaidTopup ? 'Top-up' : 'Invoice'}</p>
              <p className="text-xl font-semibold text-foreground mt-0.5">{invoiceLabel(invoice)}</p>
            </div>
          </div>

          {/* The status and the date of payment are above. Here is only the
              reminder to enter the seller's details. An issued invoice has
              none, because settings no longer change it. */}
          {noSeller && !invoice.supplier_snapshot && (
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
              ) : invoice.supplier_snapshot ? (
                <p className="text-sm text-warning-foreground">
                  Issued without a business name. An issued invoice&apos;s details no longer change.{' '}
                  <Link to={SELLER_SETTINGS_PATH} className="underline">Set the name in Settings</Link> for later invoices.
                </p>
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
              {/* An issued invoice shows the buyer as it was issued (ADR-109).
                  A draft, and an old invoice without that copy, shows the
                  customer as they are now. Both use the display name, so
                  finalizing does not change it. */}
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
                  Plan: {subscription.plan_id
                    ? <Link to={`/plans/${subscription.plan_id}`} className="text-primary hover:underline">{billedPlan?.name ?? subscription.display_name}</Link>
                    : subscription.display_name}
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
                {/* Show how long is left only on a finalized invoice. A paid or
                    voided one is no longer due. */}
                {invoice.due_at && invoice.status === 'finalized' && (
                  <DueBadge dueAt={invoice.due_at} warningDays={3} now={now} />
                )}
              </div>
              {dates.dueHint && <p className="text-xs text-muted-foreground mt-0.5">{dates.dueHint}</p>}
            </div>
            {/* Only an invoice for a billing period shows one. One made by hand
                often has none. Its start and end are then equal, and would look
                like a period of one day. */}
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
              {/* The terms of this invoice, from which its due date comes. Do
                  not use the account's terms. They are for new invoices, and
                  may have changed since. */}
              <p className="text-sm text-foreground">
                {/* A top-up has no terms, because it is issued when it is paid. */}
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
                  {/* On a phone, quantity and price are below the item, so that
                      the amount stays on the screen. */}
                  <TableHead className="text-right hidden sm:table-cell">Qty</TableHead>
                  <TableHead className="text-right hidden sm:table-cell">Unit price</TableHead>
                  <TableHead className="text-right">Amount</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {lineItems.map(item => {
                  // Why the line has the tax it has, as a small badge. For
                  // normal tax there is none, because the Tax column is enough.
                  const reasonLabel = taxReasonLabel(item.tax_reason, owedToCredit)
                  const qty = formatLineQuantity(item.quantity)
                  const rate = invoiceLineRate(item, invoice.currency, formatRate(item.unit_amount_decimal, invoice.currency))
                  return (
                    <TableRow key={item.id} className={cn(invoice.status === 'voided' && 'opacity-50')}>
                      {/* A long description wraps, so that the amount stays on
                          the screen. */}
                      <TableCell className="whitespace-normal">
                        <div className="flex items-center gap-2 flex-wrap">
                          <span className="text-sm text-foreground">{item.description}</span>
                          {invoice.billing_reason !== 'topup' && (
                            <span className="text-xs text-muted-foreground">({formatLineType(item.line_type)})</span>
                          )}
                          {reasonLabel && (
                            <Badge variant="outline" className="text-[10px] font-normal px-1.5 py-0 h-4">
                              {reasonLabel}
                            </Badge>
                          )}
                        </div>
                        {credit && (
                          <div className="text-xs text-muted-foreground mt-0.5">{formatCents(credit.creditCents, invoice.currency)} of prepaid credit</div>
                        )}
                        <div className="sm:hidden text-xs text-muted-foreground font-mono tabular-nums mt-0.5">{qty} × {rate}</div>
                        {/* The period of this line, if it is not that of the
                            invoice. */}
                        {item.billing_period_start && item.billing_period_end && (
                          item.billing_period_start !== invoice.billing_period_start ||
                          item.billing_period_end !== invoice.billing_period_end
                        ) && (
                          <div className="text-xs text-muted-foreground mt-0.5">
                            Covers {formatCivilPeriod(item.billing_period_start, item.billing_period_end, invoice.billing_timezone)}
                          </div>
                        )}
                        {/* The link to the events behind a usage line. The
                            period of the line ends where the next one starts.
                            The filter's last day counts, so the link names the
                            day before. Otherwise it would show a day that this
                            invoice did not bill. */}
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

          {/* Totals */}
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

              {/* Tax: an amount, or a row that says reverse charge or exempt */}
              {invoice.tax_amount_cents > 0 && (
                <>
                  <div className={cn('flex justify-between text-sm', invoice.status === 'voided' && 'text-muted-foreground')}>
                    <span>{invoice.tax_name || 'Tax'}{invoice.tax_rate > 0 ? ` (${formatTaxRate(invoice.tax_rate)}%)` : ''}</span>
                    <span className="font-mono tabular-nums">{formatCents(invoice.tax_amount_cents, invoice.currency)}</span>
                  </div>
                  {(() => {
                    const jurisdictionRows = taxRowsByPlaceAndRate(lineItems)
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

              {/* What was paid, credited and refunded, down to what is due */}
              {invoice.status === 'voided' ? (
                <>
                  <Separator />
                  <div className="flex justify-between text-sm font-semibold">
                    <span>{invoice.billing_reason === 'topup' ? 'Price' : 'Amount due'}</span>
                    <span className="font-mono tabular-nums">{formatCents(invoiceDueCents(invoice), invoice.currency)}</span>
                  </div>
                </>
              ) : (() => {
                // A note from after the payment gives something back: to the
                // card, as credit or another way. A note from before it only
                // lowers what is due, and these three are 0.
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
                        <TaxReversedLine cn={cn} currency={invoice.currency} invoiceTaxed={invoice.tax_amount_cents > 0} />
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

                    {/* Notes from after the payment that are done, and those
                        whose card refund still has a button. */}
                    {(() => {
                      const completedCNs = adjustmentNotes(postPaymentCNs, now)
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
                                  {channelDescription(cn, now)}
                                </div>
                                {/* This note records a refund that someone made in
                                    Stripe (ADR-134). Hardcount sent none. The refund
                                    is always of this invoice's payment, so the link
                                    opens that. */}
                                {cn.recorded_from_stripe && (
                                  <div className="text-[11px] mt-1 leading-snug space-y-0.5">
                                    <RecordedFromStripeTag note={cn} />
                                    <StripeRefundLine refundId={cn.stripe_refund_id} paymentIntentId={invoice.stripe_payment_intent_id} />
                                  </div>
                                )}
                                <TaxReversedLine cn={cn} currency={invoice.currency} invoiceTaxed={invoice.tax_amount_cents > 0} />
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

          {/* Memo: also in the PDF and on the payment page. */}
          {invoice.memo && (
            <div className="mt-6 pt-4 border-t border-dashed border-border">
              <p className="text-xs font-semibold uppercase tracking-wider text-muted-foreground mb-1">Memo</p>
              <p className="text-sm text-foreground whitespace-pre-line">{invoice.memo}</p>
            </div>
          )}

          {/* Explains a tax that is not the normal one */}
          {(invoice.tax_reverse_charge || invoice.tax_exempt_reason || ownLegends.length > 0) && (
            <div className="mt-6 pt-4 border-t border-dashed border-border space-y-1.5 text-xs text-muted-foreground">
              {invoice.tax_reverse_charge && (
                <p><span className="font-medium text-foreground">Reverse charge</span> — no tax on this invoice; the business customer pays the VAT/GST themselves.</p>
              )}
              {invoice.tax_exempt_reason && !invoice.tax_reverse_charge && (
                <p><span className="font-medium text-foreground">Tax-exempt</span> — {invoice.tax_exempt_reason}</p>
              )}
              {ownLegends.map(legend => <p key={legend}>{legend}</p>)}
            </div>
          )}

          {/* Tax and currency. The ID is at the top, with its copy button. */}
          <div className="mt-8 pt-4 border-t border-dashed border-border flex items-center justify-end">
            <div className="flex items-center gap-3 text-xs text-muted-foreground">
              {invoice.tax_provider && invoice.tax_provider !== 'none' && (
                <span>Tax: {TAX_SOURCE_LABELS[invoice.tax_provider] ?? invoice.tax_provider}</span>
              )}
              <span className="uppercase">{invoice.currency}</span>
            </div>
          </div>
        </CardContent>
      </Card>

      {/* More facts: the tax and Stripe's ID of the payment. They are closed at
          first and below the invoice, and leave out what the notice says.
          Nothing is shown once the invoice is paid, voided or written off. */}
      {showOperatorContext && (
        <OperatorContextCard invoice={invoice} />
      )}

      {/* A paid or voided invoice has no notice. The badge and the activity say
          it, and notices are for what needs someone to act. */}

      {/* What happened to the invoice and its payments, in order of time */}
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

      {/* Ask before finalizing. It cannot be undone and starts the collection
          at once, so say what will happen for this customer. */}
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
              stripeConnected,
              hasCard: paymentMethodsList === undefined ? undefined : hasPaymentMethod,
              hasEmail: !!customer?.email,
              canSendEmail: whoami?.smtp_configured,
            }).map(line => <p key={line}>{line}</p>)}
            {finalizeMutation.isError && <p role="alert" className="text-destructive">{errorSentence(finalizeMutation.error)}</p>}
          </div>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={finalizeMutation.isPending}>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={() => finalizeMutation.mutate()} disabled={finalizeMutation.isPending}>
              {finalizeMutation.isPending ? <><Loader2 size={14} className="animate-spin mr-1.5" />Finalizing…</> : 'Finalize'}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Ask before charging, for Collect payment and for Charge now in the
          notice. Name the amount and the card. It is always the whole amount
          due. Credit pays only usage invoices, and these are never charged here
          (ADR-088). */}
      <AlertDialog open={showCollectConfirm} onOpenChange={(open) => { if (!open && !collectMutation.isPending) setShowCollectConfirm(false) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Collect {formatCents(invoiceDueCents(invoice), invoice.currency)} now?</AlertDialogTitle>
            <AlertDialogDescription>
              {formatCents(invoiceDueCents(invoice), invoice.currency)} {unpaidTopup ? 'for' : 'due on'} {invoiceLabel(invoice)} from {customer?.display_name || invoice.bill_to_snapshot?.display_name || 'this customer'}.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <div className="space-y-2 text-sm text-muted-foreground">
            <p>
              {defaultCard
                ? `It is charged to ${defaultCard.card_last4 ? cardLabel(defaultCard) : "the customer's default card"} right away.`
                : unpaidTopup
                  ? 'No card is on file, so it can\'t be charged. Send the customer its link instead.'
                  : 'No card is on file, so it can\'t be charged. Record a payment made another way, or send the customer the invoice.'}
            </p>
          </div>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={collectMutation.isPending}>Cancel</AlertDialogCancel>
            {defaultCard && (
              <AlertDialogAction onClick={() => collectMutation.mutate()} disabled={collectMutation.isPending}>
                {collectMutation.isPending
                  ? <><Loader2 size={14} className="animate-spin mr-1.5" />Collecting…</>
                  : `Charge ${formatCents(invoiceDueCents(invoice), invoice.currency)}`}
              </AlertDialogAction>
            )}
            {/* Without a card, an invoice that you made is paid another way, so
                offer Record a payment. */}
            {!defaultCard && !unpaidTopup && (
              <AlertDialogAction onClick={() => { setShowCollectConfirm(false); setShowRecordPaymentDialog(true) }}>
                {words.recordPayment}
              </AlertDialogAction>
            )}
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Ask before withdrawing. Nothing is owed on an unpaid top-up, so no
          typed word is needed, as there is for voiding an invoice. */}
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

      {/* Say what voiding does. If Stripe has not said whether a charge worked,
          also say what happens to a payment that comes in later. */}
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
        <UnclearChargeWarning invoice={invoice} />
      </TypedConfirmDialog>

      {/* Ask before replacing the link, for example because it was sent to the
          wrong people. The old one stops working. That can be put right by
          sending the new one, so no typed word is needed. */}
      <AlertDialog open={showRotatePublicTokenConfirm} onOpenChange={(open) => { if (!open && !rotatePublicTokenMutation.isPending) setShowRotatePublicTokenConfirm(false) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{words.rotateLink}?</AlertDialogTitle>
            <AlertDialogDescription>
              The current {words.link} for this invoice stops working, and a new one replaces it. Any email or page with the old link needs the new one. Use this if the link was shared somewhere it shouldn't have been.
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

      {/* Record money that came another way. It is always the whole amount due.
          The note is for the audit log, for example a cheque number. */}
      {showRecordPaymentDialog && (
        <Dialog open onOpenChange={(open) => { if (!open) { setShowRecordPaymentDialog(false); setRecordPaymentNote('') } }}>
          <DialogContent className="sm:max-w-md">
            <DialogHeader>
              <DialogTitle>{words.recordPayment}</DialogTitle>
            </DialogHeader>
            <div className="space-y-3 py-2">
              <p className="text-sm text-muted-foreground">
                {unpaidTopup
                  ? `Record ${formatCents(invoiceDueCents(invoice), invoice.currency)} the customer paid outside Stripe (bank transfer, cheque, cash). The top-up is issued as a paid invoice, and its credit is added to their balance.`
                  : <>Mark this invoice paid for money received outside Stripe
                    (cheque, wire, cash). The full {formatCents(invoiceDueCents(invoice), invoice.currency)} is
                    recorded as paid.</>}
              </p>
              <UnclearChargeWarning invoice={invoice} />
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
          title={words.emailLink}
          onSent={() => { setShowEmailModal(false); showOutcome(invoicePageOutcome('email_sent', invoice)) }}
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

      {/* PDF Preview */}
      {pdfPreviewUrl && (
        <div role="dialog" aria-modal="true" aria-label="Invoice PDF preview" className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 backdrop-blur-sm" onClick={() => { URL.revokeObjectURL(pdfPreviewUrl); setPdfPreviewUrl(null) }}>
          {/* The header and the PDF share the height, so give the PDF flex-1
              and min-h-0. With h-full it would be too tall by the height of the
              header, and the buttons at its bottom would be cut off. */}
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

// OperatorContextCard is "Payment details" below the invoice, with Stripe's ID
// of the payment. The notice says what is wrong and what to do, and nothing of
// that is repeated here.
function OperatorContextCard({ invoice }: { invoice: Invoice }) {
  // Before the first charge there is nothing to show.
  if (!invoice.stripe_payment_intent_id) return null

  return (
    <Card className="mt-6">
      <details className="group">
        <summary className="flex cursor-pointer select-none items-center gap-2 px-6 py-4 text-sm font-medium text-foreground">
          <ChevronRight size={14} aria-hidden className="text-muted-foreground transition-transform group-open:rotate-90" />
          Payment details
        </summary>
        <CardContent className="pt-0 text-sm">
          <dl className="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-2">
            <dt className="text-xs text-muted-foreground">Stripe payment ID</dt>
            <dd className="flex items-center gap-1.5 font-mono text-xs text-foreground">
              {invoice.stripe_payment_intent_id}
              <CopyButton text={invoice.stripe_payment_intent_id} />
            </dd>
          </dl>
        </CardContent>
      </details>
    </Card>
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
      // Always send the list as it is in the field. If it is empty, only the
      // main address gets the email. Without the list, the server would use the
      // saved ones (ADR-082).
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
