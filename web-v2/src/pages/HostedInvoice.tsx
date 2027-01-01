import { useEffect, useMemo, useState } from 'react'
import { usePageTitle } from '@/hooks/usePageTitle'
import { useCustomerSurface } from '@/hooks/useCustomerSurface'
import { useQuery } from '@tanstack/react-query'
import { useParams, useSearchParams } from 'react-router-dom'
import { formatCents, formatRate, formatLineQuantity, formatDate, formatTaxRate } from '@/lib/api'
import { invoiceLineRate } from '@/lib/priceDisplay'
import { invoiceAmountLine, invoiceDueCents, invoiceHeadline, invoicePaymentSucceeded } from '@/lib/invoiceTerminal'
import {
  creditNoteBackText, hostedHasPdf, hostedHeading, hostedSubject, hostedTotalRows, loadErrorCopy, offerSentence, partyHeading,
  payErrorCopy, paymentCheckCopy, payUnavailableCopy, showsPaymentCheck, testModeNotice, withdrawnSentence, type HostedCreditNote,
} from '@/lib/hostedInvoice'
import { sellerContact } from '@/lib/sellerContact'
import type { HostedInvoiceTopup } from '@/lib/gen/schemas/hostedInvoiceTopup'
import { SellerContactLink } from '@/components/SellerContactLink'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import {
  CheckCircle2,
  CreditCard,
  Download,
  ExternalLink,
  Loader2,
  ShieldCheck,
  XCircle,
  FileQuestion,
} from 'lucide-react'

// The answer of the server, as in hostedInvoicePayload
// (internal/hostedinvoice/handler.go). Nothing checks that the two agree, so
// change them together.
interface HostedInvoicePayload {
  invoice: {
    invoice_number: string
    status: 'finalized' | 'paid' | 'voided' | string
    payment_status: string
    currency: string
    subtotal_cents: number
    discount_cents: number
    tax_amount_cents: number
    tax_rate: number // in percent, with up to 4 decimals: 7.25 is 7.25% (ADR-042)
    tax_name?: string
    tax_reverse_charge?: boolean
    tax_exempt_reason?: string
    total_amount_cents: number
    amount_due_cents: number
    amount_paid_cents: number
    credits_applied_cents: number
    issued_at?: string
    due_at?: string
    paid_at?: string
    voided_at?: string
    // The zone of the dates above, or UTC. They must be the same as in the PDF,
    // so do not use the zone of the browser (ADR-074).
    billing_timezone?: string
    memo?: string
    footer?: string
  }
  credit_notes: HostedCreditNote[]
  line_items: {
    description: string
    // The exact quantity as text, such as "3" or "1.5".
    quantity: string
    // The exact price of one unit in cents, as text: "0.3" is $0.003. Show it
    // with formatRate, because rounded to cents it would be $0.00.
    unit_amount_decimal: string
    meter_unit?: string
    amount_cents: number
    tax_amount_cents?: number
    total_amount_cents: number
    currency: string
  }[]
  bill_to: {
    name?: string
    email?: string
    address_line1?: string
    address_line2?: string
    city?: string
    state?: string
    postal_code?: string
    country?: string
  }
  branding: {
    company_name?: string
    company_email?: string
    company_phone?: string
    company_address_line1?: string
    company_address_line2?: string
    company_city?: string
    company_state?: string
    company_postal_code?: string
    company_country?: string
    logo_url?: string
    brand_color?: string
    support_url?: string
  }
  pay_enabled: boolean
  // Why an open invoice cannot be paid here. "paid_from_credit" is for a usage
  // invoice, which only credit pays. "online_payment_unavailable" means that no
  // payment provider is connected, or that the server has no address for this
  // page.
  pay_unavailable_reason?: string
  // Only for a top-up, which is an invoice that sells credit.
  topup?: HostedInvoiceTopup
  livemode: boolean
}

const apiBase = import.meta.env.VITE_API_URL || ''

// LoadFailure has the status of a failed request, so that the page can choose
// its own words and not show the server's.
class LoadFailure extends Error {
  status: number
  constructor(status: number) {
    super(`invoice load failed (${status})`)
    this.status = status
  }
}

// isHexColor checks the seller's color before it goes into a style. The server
// checks it when it is saved, and this catches any other value.
function isHexColor(c: string | undefined): c is string {
  return !!c && /^#[0-9a-f]{6}$/i.test(c)
}

function formatAddress(parts: (string | undefined)[]): string[] {
  return parts.filter((p): p is string => !!p && p.trim() !== '')
}

export default function HostedInvoicePage() {
  useCustomerSurface()
  const { token = '' } = useParams<{ token: string }>()
  const [searchParams] = useSearchParams()
  const paidSignal = searchParams.get('paid') === '1'

  const [payingStatus, setPayingStatus] = useState<'idle' | 'creating' | 'redirecting'>('idle')
  const [payError, setPayError] = useState<string | null>(null)

  // After paying, the customer is often back here before Stripe has told
  // Hardcount. So with ?paid=1 the page asks every 3 seconds until the invoice
  // is paid, and shows no Pay button, or the customer could pay twice. Stripe
  // sends the customer here with ?paid=1 only when they have finished paying
  // there. A failed status seen here is from an earlier automatic charge, so
  // keep waiting (ADR-049).
  //
  // Stop asking after 3 minutes. Some payment methods take longer, and the page
  // then says so.
  const POLL_CAP_MS = 3 * 60 * 1000
  const [pollTimedOut, setPollTimedOut] = useState(false)
  useEffect(() => {
    if (!paidSignal) return
    const t = window.setTimeout(() => setPollTimedOut(true), POLL_CAP_MS)
    return () => window.clearTimeout(t)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [paidSignal])

  const isPaymentSettling = (d?: HostedInvoicePayload | null) =>
    !!d &&
    paidSignal &&
    // An unpaid top-up is a draft until its payment issues it.
    (d.invoice.status === 'finalized' || (!!d.topup && d.invoice.status === 'draft')) &&
    !invoicePaymentSucceeded(d.invoice)

  // Do not try again after an error, because a wrong link stays wrong. Waiting
  // for a payment is done by refetchInterval below.
  const invoiceQuery = useQuery({
    queryKey: ['public-invoice', token, paidSignal],
    queryFn: async (): Promise<HostedInvoicePayload> => {
      const res = await fetch(`${apiBase}/v1/public/invoices/${encodeURIComponent(token)}`)
      if (!res.ok) {
        // Never show the server's message, such as "invoice not found", to a
        // customer. loadErrorCopy has the words for each status.
        throw new LoadFailure(res.status)
      }
      return (await res.json()) as HostedInvoicePayload
    },
    enabled: !!token,
    retry: false,
    refetchInterval: (query) => {
      if (pollTimedOut) return false
      return isPaymentSettling(query.state.data as HostedInvoicePayload | undefined) ? 3000 : false
    },
  })
  const data = invoiceQuery.data ?? null
  const seller = data?.branding.company_name?.trim() ?? ''
  // Until it is paid, a top-up is an offer: without a number, a due date or a
  // PDF. Withdrawn, it stays an offer. Paid, it is an invoice.
  const subject = hostedSubject(data?.invoice.status ?? '', !!data?.topup)
  const unpaidTopup = subject === 'offer' ? data?.topup : undefined
  const paymentCheck = !!data && showsPaymentCheck(data.invoice)
  const heading = hostedHeading(subject, data?.invoice.invoice_number ?? '')
  usePageTitle(data ? `${heading}${seller ? ` from ${seller}` : ''}` : 'Invoice')
  const loading = !!token && invoiceQuery.isLoading
  // If a later request fails, keep the invoice, because the next one may work.
  // Someone who has just paid must not see that the page cannot be loaded.
  const loadError = !token
    ? loadErrorCopy(404)
    : invoiceQuery.error && !invoiceQuery.data
      ? loadErrorCopy(invoiceQuery.error instanceof LoadFailure ? invoiceQuery.error.status : 0)
      : null

  const brandColor = useMemo(() => {
    const c = data?.branding.brand_color
    return isHexColor(c) ? c : undefined
  }, [data])

  const handlePay = async () => {
    if (!data || !data.pay_enabled) return
    setPayError(null)
    setPayingStatus('creating')
    try {
      const res = await fetch(
        `${apiBase}/v1/public/invoices/${encodeURIComponent(token)}/checkout`,
        { method: 'POST' },
      )
      if (!res.ok) {
        const body = await res.json().catch(() => ({}))
        setPayingStatus('idle')
        // Choose the words by the code. Never show the server's message.
        setPayError(payErrorCopy(body?.error?.code, seller, res.status, subject))
        return
      }
      const { url } = (await res.json()) as { url: string }
      setPayingStatus('redirecting')
      window.location.href = url
    } catch {
      setPayingStatus('idle')
      setPayError(payErrorCopy(undefined, seller, 0, subject))
    }
  }

  const pdfHref = `${apiBase}/v1/public/invoices/${encodeURIComponent(token)}/pdf`

  // Loading and errors

  if (loading) {
    return (
      <div className="min-h-screen bg-background flex items-center justify-center p-4">
        <div className="flex flex-col items-center gap-3 text-muted-foreground">
          <Loader2 className="h-6 w-6 animate-spin" aria-hidden="true" />
          <p className="text-sm">Loading invoice…</p>
        </div>
      </div>
    )
  }

  if (loadError || !data) {
    const copy = loadError ?? loadErrorCopy(0)
    return (
      <div className="min-h-screen bg-background flex items-center justify-center p-4">
        <Card className="w-full max-w-md">
          <CardContent className="p-8 text-center space-y-4">
            <div className="w-12 h-12 rounded-full bg-muted flex items-center justify-center mx-auto">
              <FileQuestion size={24} className="text-muted-foreground" aria-hidden="true" />
            </div>
            <h1 className="text-base font-semibold text-foreground">{copy.title}</h1>
            <p className="text-sm text-muted-foreground">{copy.body}</p>
          </CardContent>
        </Card>
      </div>
    )
  }

  const { invoice, line_items, bill_to, branding } = data
  const creditNotes = data.credit_notes ?? []
  const totalRows = hostedTotalRows(invoice, creditNotes)
  const notesBefore = creditNotes.filter(cn => cn.before_payment)
  const notesAfter = creditNotes.filter(cn => !cn.before_payment)
  const companyAddress = formatAddress([
    branding.company_address_line1,
    branding.company_address_line2,
    [branding.company_city, branding.company_state, branding.company_postal_code]
      .filter(Boolean)
      .join(', '),
    branding.company_country,
  ])
  // Show the heading only if there is something under it.
  const hasFrom = !!seller || !!branding.company_email || companyAddress.length > 0
  const billToAddress = formatAddress([
    bill_to.address_line1,
    bill_to.address_line2,
    [bill_to.city, bill_to.state, bill_to.postal_code].filter(Boolean).join(', '),
    bill_to.country,
  ])
  // For a top-up that the customer started, the server sends no address until
  // it is paid. Then leave out the heading too.
  const hasBillTo = !!bill_to.name || !!bill_to.email || billToAddress.length > 0

  // Status banner
  const banner = (() => {
    if (invoice.status === 'paid') {
      return (
        <div
          role="status"
          className="rounded-lg bg-emerald-50 dark:bg-emerald-500/10 border border-emerald-200 dark:border-emerald-500/20 px-4 py-3 flex items-start gap-3"
        >
          <CheckCircle2 size={18} className="text-emerald-600 dark:text-emerald-400 mt-0.5 shrink-0" aria-hidden="true" />
          <div className="text-sm">
            <p className="font-medium text-emerald-800 dark:text-emerald-300">Paid</p>
            {invoice.paid_at && (
              <p className="text-emerald-700/80 dark:text-emerald-400/80">
                Received on {formatDate(invoice.paid_at, invoice.billing_timezone || "UTC")}
              </p>
            )}
          </div>
        </div>
      )
    }
    if (subject === 'withdrawn_offer') {
      return (
        <div role="status" className="rounded-lg bg-muted px-4 py-3 flex items-start gap-3">
          <XCircle size={18} className="text-muted-foreground mt-0.5 shrink-0" aria-hidden="true" />
          <div className="text-sm">
            <p className="font-medium text-foreground">Offer withdrawn</p>
            <p className="text-muted-foreground">{withdrawnSentence(seller)}</p>
          </div>
        </div>
      )
    }
    if (invoice.status === 'voided') {
      return (
        <div
          role="status"
          className="rounded-lg bg-muted px-4 py-3 flex items-start gap-3"
        >
          <XCircle size={18} className="text-muted-foreground mt-0.5 shrink-0" aria-hidden="true" />
          <div className="text-sm">
            <p className="font-medium text-foreground">Voided</p>
            {invoice.voided_at && (
              <p className="text-muted-foreground">
                Voided on {formatDate(invoice.voided_at, invoice.billing_timezone || "UTC")} — this invoice is no longer owed.
              </p>
            )}
          </div>
        </div>
      )
    }
    if (invoice.status === 'uncollectible') {
      // The invoice was written off and cannot be paid here. The customer may
      // still come from an old email, so say why there is no Pay button.
      return (
        <div
          role="status"
          className="rounded-lg bg-muted px-4 py-3 flex items-start gap-3"
        >
          <XCircle size={18} className="text-muted-foreground mt-0.5 shrink-0" aria-hidden="true" />
          <div className="text-sm">
            <p className="font-medium text-foreground">This invoice is closed</p>
            <p className="text-muted-foreground">
              Online payment is no longer available for this invoice. Contact{' '}
              <SellerContactLink contact={sellerContact(branding)} /> to pay it.
            </p>
          </div>
        </div>
      )
    }
    if (isPaymentSettling(data) && pollTimedOut) {
      // The payment takes longer than we ask for it. Say so, and still show no
      // Pay button, or the customer could pay twice.
      return (
        <div
          role="status"
          className="rounded-lg bg-amber-50 dark:bg-amber-500/10 border border-amber-200 dark:border-amber-500/20 px-4 py-3 flex items-start gap-3"
        >
          <Loader2 size={18} className="text-amber-600 dark:text-amber-400 mt-0.5 shrink-0" aria-hidden="true" />
          <div className="text-sm">
            <p className="font-medium text-amber-800 dark:text-amber-300">Confirmation is taking longer than usual</p>
            <p className="text-amber-700/80 dark:text-amber-400/80">
              Your payment is still being confirmed — you will not be charged twice. A receipt email will follow once it completes.
            </p>
          </div>
        </div>
      )
    }
    if (isPaymentSettling(data)) {
      // The customer has paid, and Stripe has not told Hardcount yet. The page
      // keeps asking.
      return (
        <div
          role="status"
          className="rounded-lg bg-emerald-50 dark:bg-emerald-500/10 border border-emerald-200 dark:border-emerald-500/20 px-4 py-3 flex items-start gap-3"
        >
          <Loader2 size={18} className="text-emerald-600 dark:text-emerald-400 mt-0.5 shrink-0 animate-spin" aria-hidden="true" />
          <div className="text-sm">
            <p className="font-medium text-emerald-800 dark:text-emerald-300">Processing your payment…</p>
            <p className="text-emerald-700/80 dark:text-emerald-400/80">
              This page will update automatically once confirmation arrives.
            </p>
          </div>
        </div>
      )
    }
    return null
  })()

  return (
    <div className="min-h-screen bg-muted/30">
      <div className="mx-auto w-full max-w-3xl p-4 sm:p-6 lg:p-8">
        {/* The seller's logo and name */}
        {(branding.logo_url || seller || branding.support_url) && (
        <header className="flex items-center gap-3 pb-6">
          {branding.logo_url ? (
            <img
              src={branding.logo_url}
              alt=""
              className="h-10 w-10 rounded object-contain bg-background ring-1 ring-border"
              onError={e => {
                // Hide a logo that cannot be loaded, so that it leaves no gap.
                ;(e.target as HTMLImageElement).style.display = 'none'
              }}
            />
          ) : null}
          <div className="flex-1">
            {seller && (
              <p className="text-lg font-semibold text-foreground leading-tight">{seller}</p>
            )}
            {branding.support_url && (
              <a
                href={branding.support_url}
                className="text-xs text-muted-foreground hover:text-foreground inline-flex items-center gap-1"
                target="_blank"
                rel="noopener noreferrer"
              >
                Contact support <ExternalLink size={10} aria-hidden="true" />
              </a>
            )}
          </div>
        </header>
        )}

        {/* A bar in the seller's color, if there is one */}
        {brandColor && (
          <div
            aria-hidden="true"
            className="h-1 w-full rounded-full mb-6"
            style={{ backgroundColor: brandColor }}
          />
        )}

        {/* Say that this is a test. A test invoice looks just like a real one
            to the customer who gets it. */}
        {data.livemode === false && (
          <div
            role="status"
            className="mb-4 rounded-lg bg-amber-50 dark:bg-amber-500/10 border border-amber-200 dark:border-amber-500/20 px-4 py-3"
          >
            <p className="text-sm font-medium text-amber-800 dark:text-amber-300">
              {testModeNotice(subject)}
            </p>
          </div>
        )}

        {/* Status banner */}
        {banner && <div className="mb-4">{banner}</div>}

        {/* Invoice card */}
        <Card>
          <CardContent className="p-6 sm:p-8 space-y-8">
            {/* Title row */}
            <div className="flex items-start justify-between gap-4 flex-wrap">
              <div>
                {/* The only h1 of the page: "Invoice" and its number, or the
                    heading of a top-up. Not every seller has a name above, so
                    that cannot be the heading. */}
                {subject !== 'invoice' ? (
                  <h1 className="text-xl font-semibold text-foreground">{heading}</h1>
                ) : (
                  <h1 className="flex flex-col">
                    <span className="text-xs text-muted-foreground uppercase tracking-wider">Invoice</span>{' '}
                    <span className="text-xl font-semibold text-foreground font-mono">{invoice.invoice_number}</span>
                  </h1>
                )}
              </div>
              {subject === 'invoice' && (
              <div className="text-right">
                {/* The same label as in the totals below. On a voided invoice
                    neither may say "Amount due". */}
                {/* For a paid invoice, show what was paid. Its amount due is 0,
                    so the label and amount below would say $0.00. */}
                <p className="text-xs text-muted-foreground uppercase tracking-wider">
                  {invoiceHeadline(invoice).label}
                </p>
                <p className="text-2xl font-semibold text-foreground tabular-nums">
                  {formatCents(invoiceHeadline(invoice).cents, invoice.currency)}
                </p>
                {invoice.due_at && invoice.status === 'finalized' && (
                  <p className="text-xs text-muted-foreground mt-1">
                    Due {formatDate(invoice.due_at, invoice.billing_timezone || "UTC")}
                  </p>
                )}
              </div>
              )}
            </div>

            {/* Two-column meta: Bill to / From */}
            <div className={hasFrom && hasBillTo ? 'grid grid-cols-1 sm:grid-cols-2 gap-6' : 'grid grid-cols-1 gap-6'}>
              {hasBillTo && (
              <section>
                <h3 className="text-xs text-muted-foreground uppercase tracking-wider mb-2">
                  {partyHeading(subject)}
                </h3>
                {bill_to.name && (
                  <p className="text-sm font-medium text-foreground">{bill_to.name}</p>
                )}
                {bill_to.email && (
                  <p className="text-sm text-muted-foreground">{bill_to.email}</p>
                )}
                {billToAddress.map((line, i) => (
                  <p key={i} className="text-sm text-muted-foreground">{line}</p>
                ))}
              </section>
              )}
              {hasFrom && (
              <section>
                <h3 className="text-xs text-muted-foreground uppercase tracking-wider mb-2">
                  From
                </h3>
                {branding.company_name && (
                  <p className="text-sm font-medium text-foreground">{branding.company_name}</p>
                )}
                {branding.company_email && (
                  <p className="text-sm text-muted-foreground">{branding.company_email}</p>
                )}
                {companyAddress.map((line, i) => (
                  <p key={i} className="text-sm text-muted-foreground">{line}</p>
                ))}
              </section>
              )}
            </div>

            {/* For an unpaid top-up, say what the customer pays and gets. It
                has no lines and no totals, which would end in "Amount due". */}
            {unpaidTopup && (
              <section className="space-y-1 text-sm text-foreground">
                <p>{offerSentence(
                  formatCents(invoiceDueCents(invoice), invoice.currency),
                  formatCents(unpaidTopup.credit_cents, invoice.currency),
                  invoice.tax_amount_cents > 0
                    ? {
                        net: formatCents(invoiceDueCents(invoice) - invoice.tax_amount_cents, invoice.currency),
                        amount: formatCents(invoice.tax_amount_cents, invoice.currency),
                        name: invoice.tax_name || 'tax',
                      }
                    : undefined,
                )}</p>
                {invoice.tax_reverse_charge && <p>Reverse charge: no tax is added here. You report and pay the VAT or GST to your own tax office.</p>}
                {invoice.tax_exempt_reason && !invoice.tax_reverse_charge && <p>Tax-exempt — {invoice.tax_exempt_reason}</p>}
                <p>{unpaidTopup.validity}</p>
              </section>
            )}

            {/* Line items */}
            {subject === 'invoice' && (
            <section aria-labelledby="line-items-heading">
              <h3 id="line-items-heading" className="sr-only">Line items</h3>
              <div className="overflow-hidden border rounded-lg">
                <table className="w-full text-sm">
                  <thead>
                    <tr className="bg-muted/50 text-xs text-muted-foreground uppercase tracking-wider">
                      <th className="text-left px-4 py-2 font-medium">Description</th>
                      <th className="text-right px-4 py-2 font-medium">Qty</th>
                      <th className="text-right px-4 py-2 font-medium hidden sm:table-cell">Unit</th>
                      <th className="text-right px-4 py-2 font-medium">Amount</th>
                    </tr>
                  </thead>
                  <tbody>
                    {line_items.map((li, i) => (
                      <tr key={i} className="border-t">
                        <td className="px-4 py-3 text-foreground">{li.description}</td>
                        <td className="px-4 py-3 text-right text-muted-foreground tabular-nums">
                          {formatLineQuantity(li.quantity)}
                        </td>
                        <td className="px-4 py-3 text-right text-muted-foreground tabular-nums hidden sm:table-cell">
                          {invoiceLineRate(li, li.currency, formatRate(li.unit_amount_decimal, li.currency))}
                        </td>
                        <td className="px-4 py-3 text-right text-foreground tabular-nums">
                          {formatCents(li.amount_cents, li.currency)}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </section>
            )}

            {/* Totals */}
            {subject === 'invoice' && (
            <section className="flex justify-end">
              <dl className="w-full sm:w-80 space-y-2 text-sm">
                {totalRows.includes('subtotal') && (
                  <div className="flex justify-between">
                    <dt className="text-muted-foreground">Subtotal</dt>
                    <dd className="text-foreground tabular-nums">
                      {formatCents(invoice.subtotal_cents, invoice.currency)}
                    </dd>
                  </div>
                )}
                {totalRows.includes('discount') && (
                  <div className="flex justify-between">
                    <dt className="text-muted-foreground">Discount</dt>
                    <dd className="text-foreground tabular-nums">
                      −{formatCents(invoice.discount_cents, invoice.currency)}
                    </dd>
                  </div>
                )}
                {totalRows.includes('tax') && (
                  <div className="flex justify-between">
                    <dt className="text-muted-foreground">
                      {invoice.tax_name || 'Tax'}
                      {invoice.tax_rate > 0 && (
                        <span className="ml-1 text-xs">
                          ({formatTaxRate(invoice.tax_rate)}%)
                        </span>
                      )}
                    </dt>
                    <dd className="text-foreground tabular-nums">
                      {formatCents(invoice.tax_amount_cents, invoice.currency)}
                    </dd>
                  </div>
                )}
                {invoice.tax_reverse_charge && (
                  <p className="text-xs text-muted-foreground">
                    Reverse charge: no tax is added here. You report and pay the VAT or GST to your own tax office.
                  </p>
                )}
                {invoice.tax_exempt_reason && !invoice.tax_reverse_charge && (
                  <p className="text-xs text-muted-foreground">
                    Tax-exempt — {invoice.tax_exempt_reason}
                  </p>
                )}
                {totalRows.includes('total') && (
                  <div className="flex justify-between pt-2 border-t font-medium">
                    <dt className="text-foreground">Total</dt>
                    <dd className="text-foreground tabular-nums">
                      {formatCents(invoice.total_amount_cents, invoice.currency)}
                    </dd>
                  </div>
                )}
                {/* Credit notes from before the payment lower what is owed. So
                    the total, less these, the credit and what was paid, is the
                    amount due. */}
                {notesBefore.map(cn => (
                  <div key={cn.number} className="flex justify-between">
                    <dt className="text-muted-foreground">Credit note {cn.number}</dt>
                    <dd className="text-foreground tabular-nums">
                      −{formatCents(cn.amount_cents, invoice.currency)}
                    </dd>
                  </div>
                ))}
                {totalRows.includes('credits') && (
                  <div className="flex justify-between">
                    <dt className="text-muted-foreground">Credits applied</dt>
                    <dd className="text-foreground tabular-nums">
                      −{formatCents(invoice.credits_applied_cents, invoice.currency)}
                    </dd>
                  </div>
                )}
                {totalRows.includes('paid') && (
                  <div className="flex justify-between text-muted-foreground">
                    <dt>Paid</dt>
                    <dd className="tabular-nums">
                      −{formatCents(invoice.amount_paid_cents, invoice.currency)}
                    </dd>
                  </div>
                )}
                {/* A voided or written-off invoice keeps its amount due, which
                    is then called "Invoice amount". On a paid one it is $0.00.
                    See invoiceAmountLabel. */}
                <div className="flex justify-between pt-2 border-t font-semibold">
                  <dt className="text-foreground">
                    {invoiceAmountLine(invoice).label}
                  </dt>
                  <dd className="text-foreground tabular-nums">
                    {formatCents(invoiceAmountLine(invoice).cents, invoice.currency)}
                  </dd>
                </div>
              </dl>
            </section>
            )}

            {data.topup && invoice.status === 'paid' && (
              <section className="space-y-1 text-sm">
                <p className="font-medium text-foreground">
                  Credit added: {formatCents(data.topup.credit_cents, invoice.currency)}
                </p>
                <p className="text-muted-foreground">{data.topup.validity}</p>
              </section>
            )}

            {/* Credit notes from after the payment: what came back, and how.
                The server sends only the parts that are done, as in the PDF. */}
            {notesAfter.length > 0 && (
              <section aria-labelledby="refunds-heading" className="text-sm">
                <h3 id="refunds-heading" className="text-xs text-muted-foreground uppercase tracking-wider mb-2">Refunds and credits</h3>
                <ul className="space-y-1.5">
                  {notesAfter.map(cn => (
                    <li key={cn.number} className="flex flex-wrap justify-between gap-x-4">
                      <span className="text-foreground">Credit note {cn.number}</span>
                      <span className="text-muted-foreground">{creditNoteBackText(cn, c => formatCents(c, invoice.currency))}</span>
                    </li>
                  ))}
                </ul>
              </section>
            )}

            {invoice.memo && (
              <section aria-labelledby="memo-heading" className="text-sm">
                <h3 id="memo-heading" className="text-xs text-muted-foreground uppercase tracking-wider mb-1">Memo</h3>
                <p className="whitespace-pre-wrap text-foreground">{invoice.memo}</p>
              </section>
            )}

            {/* No Pay button while a payment is on its way, also after we
                stopped asking, or the customer could pay twice. Once the
                invoice is paid, pay_enabled is false. */}
            {/* pay_enabled is also false while Stripe has not said whether a
                charge worked. Say so, because the customer would only see
                "Amount due" and no button. */}
            {!data.pay_enabled && !isPaymentSettling(data) && paymentCheck && (
              <div className="rounded-lg bg-amber-50 dark:bg-amber-500/10 border border-amber-200 dark:border-amber-500/20 px-4 py-3">
                <p className="font-medium text-amber-800 dark:text-amber-300">
                  {paymentCheckCopy(subject).title}
                </p>
                <p className="text-sm text-amber-700/80 dark:text-amber-400/80 mt-1">
                  {paymentCheckCopy(subject).body}
                </p>
              </div>
            )}

            {/* It is owed but cannot be paid here: credit pays it, the seller
                has no payment provider, or the offer has expired. Say so, and
                show no button. */}
            {/* Not while a payment is on its way. Otherwise an offer that was
                paid on its last day would look expired. */}
            {data.pay_unavailable_reason && !isPaymentSettling(data) && (
              <div role="status" className="rounded-lg bg-muted px-4 py-3 text-sm text-foreground">
                {payUnavailableCopy(seller, data.pay_unavailable_reason, subject)}
              </div>
            )}

            <section className="flex flex-col sm:flex-row gap-3 pt-2">
              {data.pay_enabled && !isPaymentSettling(data) ? (
                <Button
                  onClick={handlePay}
                  disabled={payingStatus !== 'idle'}
                  size="lg"
                  // Use sm:flex-1. On a phone the buttons are in a column, and
                  // flex-1 would make this one only about 20px high.
                  className="sm:flex-1"
                  // The seller's color, if there is one, and otherwise the
                  // color of the theme.
                  style={brandColor ? { backgroundColor: brandColor, borderColor: brandColor } : undefined}
                >
                  {payingStatus === 'creating' ? (
                    <>
                      <Loader2 size={16} className="mr-2 animate-spin" aria-hidden="true" />
                      Preparing checkout…
                    </>
                  ) : payingStatus === 'redirecting' ? (
                    <>
                      <Loader2 size={16} className="mr-2 animate-spin" aria-hidden="true" />
                      Redirecting to Stripe…
                    </>
                  ) : (
                    <>
                      <CreditCard size={16} className="mr-2" aria-hidden="true" />
                      Pay {formatCents(invoiceDueCents(invoice), invoice.currency)}
                      <ExternalLink size={14} className="ml-2 opacity-60" aria-hidden="true" />
                    </>
                  )}
                </Button>
              ) : null}
              {/* A top-up has no PDF until it is paid. */}
              {hostedHasPdf(subject) && (
                <Button
                  render={<a href={pdfHref} target="_blank" rel="noopener noreferrer" />}
                  variant="outline"
                  size="lg"
                  className={data.pay_enabled ? '' : 'sm:flex-1'}
                >
                  <Download size={16} className="mr-2" aria-hidden="true" />
                  Download PDF
                </Button>
              )}
            </section>

            {payError && (
              <p className="mt-2 text-sm text-destructive" role="alert">{payError}</p>
            )}

            {data.pay_enabled && (
              <p className="text-xs text-muted-foreground flex items-center justify-center gap-1.5">
                <ShieldCheck size={12} aria-hidden="true" />
                Secured by Stripe. Your card details are never stored on our servers.
              </p>
            )}
          </CardContent>
        </Card>

        {invoice.footer && (
          <p className="text-xs text-muted-foreground text-center mt-6 whitespace-pre-wrap">
            {invoice.footer}
          </p>
        )}

        <p className="text-xs text-muted-foreground text-center mt-4">
          Powered by Hardcount Billing
        </p>
      </div>
    </div>
  )
}
