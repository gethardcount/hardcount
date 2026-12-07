import { hasUnclearCharge, type InvoiceMoneyInput } from '@/lib/invoiceTerminal'

// UnclearChargeWarning is said in the Void and Record payment confirms of an
// invoice whose card charge Stripe has not answered: if that charge succeeds
// later, Hardcount flags it to refund, and it does not pay the invoice. On any
// other invoice it says nothing.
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
