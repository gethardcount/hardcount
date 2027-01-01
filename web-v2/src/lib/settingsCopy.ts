// Texts in Settings that say what the server does. Change them together.

// The address is in the PDFs of invoices and credit notes. The customer's page
// links to it if there is no support page (lib/sellerContact). It is not the
// Reply-To of emails, on purpose (ADR-082).
export const COMPANY_EMAIL_HINT =
  'Printed on invoices and credit notes. Payment pages link to it when no support URL is set.'

// sharedSettingsNotice says that test and live mode share the settings. In test
// mode an operator could think that a change stays there. In live mode no one
// needs the warning.
export function sharedSettingsNotice(livemode: boolean): string | null {
  if (livemode) return null
  return 'Test and live mode share these settings, so a change here also applies to live invoices.'
}

// invoiceNumberPreview shows the number of the next invoice in this mode
// (next_invoice_sequence), with at least six digits, like padSeq on the server.
// Test and live count apart, and a new prefix does not start again at 1.
export function invoiceNumberPreview(prefix: string, nextSequence: number, livemode: boolean): string {
  const n = String(nextSequence).padStart(6, '0')
  return `Next ${livemode ? 'live' : 'test'} invoice: ${prefix}-${n}. Changing the prefix keeps the count.`
}

// This is one number for all currencies: 1000 means $10.00 for credit in USD
// and €10.00 for credit in EUR (ADR-129). So the field shows no currency. The
// webhook goes by what is left now, and the list on Home by the balance.
export const CREDIT_LOW_THRESHOLD_HINT =
  "When what a customer can still spend, with usage not invoiced yet, drops below this amount, Hardcount tells your app by webhook within about a minute. Home lists the settled balances below it. 10 means $10 of USD credit and €10 of EUR credit. Leave blank to turn off. A balance that runs out always sends its own message."

// A top-up keeps the days that it was made with, so a change counts only for
// later ones.
export const TOPUP_VALIDITY_HINT =
  'Blank means it never expires. A change applies to top-ups created from then on, since each top-up keeps the days it had when it was made.'

// This is one number for all currencies too. Stripe refuses a card payment of
// less than about 0.50, so the server takes nothing smaller.
export const CUSTOMER_TOPUP_MIN_HINT =
  "The smallest amount a customer can buy from their credit page, or in a purchase your app starts with their token, in their own currency. 5.00 is a good start. Blank means they can't buy credit either way."
