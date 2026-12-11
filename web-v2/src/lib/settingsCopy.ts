// Settings copy that has to match what the server does (sweep C7, C9, C10).

// The business email is printed in the From block of invoice and credit note
// PDFs, and the hosted invoice page links to it when no support URL is set
// (lib/sellerContact). No email sets it as Reply-To:
// ADR-082 leaves Reply-To out on purpose.
export const COMPANY_EMAIL_HINT =
  'Printed on invoices and credit notes. Payment pages link to it when no support URL is set.'

// One set of settings per account, shared by test and live mode (the server
// keeps one tenant_settings row). Under the test-mode banner an operator can
// reasonably think a change stays in test, so test mode says it does not.
// Live mode needs no notice: a live change affecting test is harmless.
export function sharedSettingsNotice(livemode: boolean): string | null {
  if (livemode) return null
  return 'Test and live mode share these settings, so a change here also applies to live invoices.'
}

// The prefix preview shows the number the next invoice in this mode really
// gets (next_invoice_sequence), padded to at least six digits as the server's
// padSeq does. Test and live count separately, and a prefix change keeps the
// count.
export function invoiceNumberPreview(prefix: string, nextSequence: number, livemode: boolean): string {
  const n = String(nextSequence).padStart(6, '0')
  return `Next ${livemode ? 'live' : 'test'} invoice: ${prefix}-${n}. Changing the prefix keeps the count.`
}

// The credit low-balance threshold is one number applied in each currency's
// own units (ADR-129): 1000 cents fires at $10.00 of USD credit and at €10.00
// of EUR credit. The field shows no currency symbol for that reason. The
// webhook follows the live figure; Home's list, the settled balance.
export const CREDIT_LOW_THRESHOLD_HINT =
  "When what a customer can still spend, with usage not invoiced yet, drops below this amount, Hardcount tells your app by webhook within about a minute. Home lists the settled balances below it. 10 means $10 of USD credit and €10 of EUR credit. Leave blank to turn off. A balance that runs out always sends its own message."

// A top-up copies the validity onto its line when it is made, so a change
// reaches only top-ups made after it.
export const TOPUP_VALIDITY_HINT =
  'Blank means it never expires. A change applies to top-ups created from then on, since each top-up keeps the days it had when it was made.'

// Like the low-balance threshold, the smallest purchase is one number applied
// in each customer's own currency. Stripe refuses a card payment under about
// 0.50 in most currencies, so the server takes nothing smaller.
export const CUSTOMER_TOPUP_MIN_HINT =
  "The smallest amount a customer can buy from their credit page, or in a purchase your app starts with their token, in their own currency. 5.00 is a good start. Blank means they can't buy credit either way."
