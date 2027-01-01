// What the Sell credit dialog decides. Selling credit makes a top-up, which is
// an unpaid draft. The dialog only makes it. The top-up's page then asks before
// it charges a card or sends an email, so this happens in one place only.

import { EMAIL_OFF_NOTE } from './emailOffNotices'
import { dollarsToWholeCents } from './priceInput'

// creditValidityText says how long the credit is valid
// (topup_credit_valid_days). The customer's payment page and emails have the
// same words. null means for ever.
export function creditValidityText(validDays: number | null | undefined): string {
  if (validDays == null) return 'It never expires.'
  if (validDays === 1) return 'It is valid for 1 day after payment.'
  return `It is valid for ${validDays} days after payment.`
}

export type SellCreditAmounts =
  | { ok: true; payCents: number; creditCents: number }
  | { ok: false; errors: { pay?: string; credit?: string } }

// sellCreditAmounts reads the two amounts that the operator typed. If the one
// for the credit is empty, the customer gets what they pay for.
export function sellCreditAmounts(payText: string, creditText: string): SellCreditAmounts {
  const errors: { pay?: string; credit?: string } = {}
  const pay = readAmount(payText)
  if (typeof pay === 'string') errors.pay = pay
  const credit = creditText.trim() === '' ? pay : readAmount(creditText)
  if (typeof credit === 'string' && creditText.trim() !== '') errors.credit = credit
  if (typeof pay === 'number' && typeof credit === 'number') return { ok: true, payCents: pay, creditCents: credit }
  return { ok: false, errors }
}

function readAmount(text: string): number | string {
  const cents = dollarsToWholeCents(text)
  if (cents === null) return 'Enter an amount like 100 or 100.50'
  if (cents === 0) return 'Enter an amount greater than 0'
  return cents
}

// discountLine says how the credit differs from the price before tax, or
// returns null if they are equal.
export function discountLine(payCents: number, creditCents: number, money: (cents: number) => string): string | null {
  if (creditCents > payCents) return `They get ${money(creditCents - payCents)} more credit than the price.`
  if (creditCents < payCents) return `The price is ${money(payCents - creditCents)} more than the credit they get.`
  return null
}

export type PayChoice = 'send_link' | 'charge_card' | 'received' | 'later'

export interface PayOption {
  value: PayChoice
  label: string
  // 'checking' while something that decides it is loading.
  state: 'available' | 'unavailable' | 'checking'
  // Why it cannot be chosen, or what happens after Create top-up.
  note: string
  // The tab of Settings where the missing thing is set up, if there is one.
  href?: string
}

// What the choices depend on. Undefined while it loads.
export interface PayFacts {
  // On the Credit page, no customer has been chosen yet.
  noCustomer?: boolean
  // '' if the customer has no address.
  customerEmail: string | undefined
  // The server has SMTP.
  smtpConfigured: boolean | undefined
  // The server knows the address of the customer's payment page
  // (HOSTED_INVOICE_BASE_URL), so it can make a link.
  paymentPageSet: boolean | undefined
  // Stripe is connected in this mode.
  stripeConnected: boolean | undefined
  livemode: boolean
  // The customer's default card, or null.
  card: { card_last4?: string | null } | null | undefined
  // Something could not be loaded, so do not offer the choice.
  linkFactsFailed?: boolean
  cardFactsFailed?: boolean
}

// payOptions returns the ways to pay, in order. The link needs the customer's
// address, SMTP, the address of the payment page, and Stripe. The server checks
// the same before it sends one. A charge needs a card and Stripe.
export function payOptions(f: PayFacts): PayOption[] {
  const mode = f.livemode ? 'live' : 'test'
  const stripeMissing = { note: `Stripe isn't connected in ${mode} mode.`, href: '/settings?tab=payments' }
  // Settings, Email shows the server's email setup and addresses.
  const emailSetup = '/settings?tab=email'

  let link: PayOption = { value: 'send_link', label: 'Send them the payment link', state: 'available', note: 'Next, you check the email and send it.' }
  const linkBlock = f.customerEmail !== undefined && !f.customerEmail.trim() ? { note: 'The customer has no email address.' }
    : f.smtpConfigured === false ? { note: EMAIL_OFF_NOTE, href: emailSetup }
      : f.paymentPageSet === false ? { note: 'This server has no payment page address (HOSTED_INVOICE_BASE_URL).', href: emailSetup }
        : f.stripeConnected === false ? stripeMissing
          : null
  if (linkBlock) link = { ...link, state: 'unavailable', ...linkBlock }
  else if (f.linkFactsFailed) link = { ...link, state: 'unavailable', note: "Couldn't check whether the link can be sent." }
  else if (f.customerEmail === undefined || f.smtpConfigured === undefined || f.paymentPageSet === undefined || f.stripeConnected === undefined) {
    link = { ...link, state: 'checking', note: 'Checking whether the link can be sent…' }
  }

  const last4 = f.card?.card_last4
  let card: PayOption = {
    value: 'charge_card',
    label: last4 ? `Charge the card ending ${last4}` : 'Charge their saved card',
    state: 'available',
    note: 'Next, you confirm the charge.',
  }
  if (f.card === null) card = { ...card, state: 'unavailable', note: 'The customer has no saved card.' }
  else if (f.stripeConnected === false) card = { ...card, state: 'unavailable', ...stripeMissing }
  else if (f.cardFactsFailed) card = { ...card, state: 'unavailable', note: "Couldn't check for a saved card." }
  else if (f.card === undefined || f.stripeConnected === undefined) card = { ...card, state: 'checking', note: 'Checking for a saved card…' }

  if (f.noCustomer) {
    const pick = 'Pick a customer first.'
    link = { ...link, state: 'checking', note: pick }
    card = { ...card, state: 'checking', note: pick }
  }

  // The top-up's page offers its link only if a card can be charged there.
  const later = f.stripeConnected === false || f.paymentPageSet === false
    ? 'The top-up waits on its page, where you can record a payment you receive.'
    : 'The top-up waits on its page, where you can copy its link.'

  return [
    link,
    card,
    { value: 'received', label: 'I already received the payment', state: 'available', note: 'Next, you record the payment, such as a bank transfer.' },
    { value: 'later', label: 'Decide later', state: 'available', note: later },
  ]
}

// What the top-up's page asks when it opens, in its address as ?next=. For
// Decide later there is none.
export type ArrivalConfirm = 'email' | 'collect' | 'record'

export function confirmAfterCreate(choice: PayChoice): ArrivalConfirm | null {
  switch (choice) {
    case 'send_link': return 'email'
    case 'charge_card': return 'collect'
    case 'received': return 'record'
    default: return null
  }
}

// arrivalConfirm reads ?next= and returns the question to open. It returns null
// for any other value, and for an invoice that is not an unpaid top-up.
export function arrivalConfirm(next: string | null, inv: { status: string; billing_reason?: string | null }): ArrivalConfirm | null {
  if (inv.status !== 'draft' || inv.billing_reason !== 'topup') return null
  return next === 'email' || next === 'collect' || next === 'record' ? next : null
}
