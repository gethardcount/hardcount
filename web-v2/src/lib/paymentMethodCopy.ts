// Words for a saved payment method and for removing one. Plain data so the
// unit tests can check each branch. The page reads chargeable from the API;
// a method's type only picks its label.

type MethodWords = { type: string; chargeable: boolean; card_brand?: string | null; card_last4?: string | null }

export function cardLabel(pm: { card_brand?: string | null; card_last4?: string | null }): string {
  const brand = pm.card_brand || 'card'
  return `${brand.charAt(0).toUpperCase() + brand.slice(1)} ····${pm.card_last4 || '????'}`
}

// The dashboard's name for each payment method type it knows. Any other type
// is shown as Stripe names it.
const TYPE_LABELS: Record<string, string> = {
  link: 'Link',
  us_bank_account: 'US bank account',
}

function typeLabel(type: string): string {
  return TYPE_LABELS[type] ?? type
}

// methodLabel names a saved method: one Hardcount can charge by its card,
// any other by its type.
export function methodLabel(pm: MethodWords): string {
  return pm.chargeable ? cardLabel(pm) : typeLabel(pm.type)
}

// methodDetail is the line under a method's name.
export function methodDetail(pm: MethodWords & { card_exp_month?: number; card_exp_year?: number }): string {
  if (!pm.chargeable) return "Hardcount can't charge it"
  return pm.card_exp_month && pm.card_exp_year
    ? `Expires ${String(pm.card_exp_month).padStart(2, '0')}/${pm.card_exp_year}`
    : 'Saved card'
}

// unchargeableNotice is the customer page's sentence when the customer has
// saved payment methods and Hardcount can charge none of them. It is null
// when one can be charged: the others are then simply listed beside it.
export function unchargeableNotice(pms: MethodWords[]): string | null {
  if (pms.length === 0 || pms.some(pm => pm.chargeable)) return null
  let saved: string
  if (pms.length === 1) {
    const label = TYPE_LABELS[pms[0].type]
    saved = label ? `A ${label} payment method is saved.` : `A payment method of type ${pms[0].type} is saved.`
  } else {
    const labels = [...new Set(pms.map(pm => typeLabel(pm.type)))]
    saved = `${new Intl.ListFormat('en', { type: 'conjunction' }).format(labels)} payment methods are saved.`
  }
  return `${saved} Hardcount charges cards only: send the customer a setup link to add a card.`
}

// The remove confirm. Removing a method also removes it at Stripe. When it is
// the only card, new invoices can't be charged until the customer adds
// another one. When other cards remain and this one is the default, the
// server makes the newest remaining card the default in the same step
// (paymentmethods.Service.Detach), so charging carries on. A method Hardcount
// can't charge is never the default, so removing it changes no card;
// hasCard says whether the customer has one.
//
// It promises no email to the customer: a link to add a card goes out only
// when the customer has an address and email sending is set up.
export function removeMethodSentence(o: { chargeable: boolean; hasCard: boolean; onlyCard: boolean; isDefault: boolean }): string {
  if (!o.chargeable) {
    return o.hasCard
      ? 'The payment method is also removed in Stripe. The cards on file stay as they are.'
      : 'The payment method is also removed in Stripe. The customer still has no card to charge.'
  }
  if (o.onlyCard) {
    return "This is the customer's only card. New invoices won't be charged automatically until they add another one."
  }
  if (o.isDefault) {
    return 'The card is also removed in Stripe. The newest remaining card becomes the default.'
  }
  return 'The card is also removed in Stripe. The default card stays the same.'
}
