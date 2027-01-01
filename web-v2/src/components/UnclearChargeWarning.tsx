import { hasUnclearCharge, type InvoiceMoneyInput } from '@/lib/invoiceTerminal'

// UnclearChargeWarning is for the Void and Record payment dialogs, when Stripe
// has not yet answered a card charge. If that charge succeeds later, it does
// not pay the invoice, and Hardcount marks it for a refund. Otherwise it shows
// nothing.
export function UnclearChargeWarning({ invoice }: { invoice: InvoiceMoneyInput }) {
  if (!hasUnclearCharge(invoice)) return null
  return (
    <div className="rounded-md border border-amber-200 bg-amber-50 px-3 py-2 dark:border-amber-500/20 dark:bg-amber-500/10">
      <p className="text-xs text-amber-800 dark:text-amber-400">
        <strong>A card charge for this invoice has no answer from Stripe yet.</strong> If it goes through later, Hardcount flags it on this invoice for you to refund in Stripe.
      </p>
    </div>
  )
}
