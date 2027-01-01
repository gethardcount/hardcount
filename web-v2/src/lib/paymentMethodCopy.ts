// Words for a saved payment method and for removing one. Whether it can be
// charged comes from the API (chargeable). The type is only for the name.

type MethodWords = { type: string; chargeable: boolean; card_brand?: string | null; card_last4?: string | null }

export function cardLabel(pm: { card_brand?: string | null; card_last4?: string | null }): string {
  const brand = pm.card_brand || 'card'
  return `${brand.charAt(0).toUpperCase() + brand.slice(1)} ····${pm.card_last4 || '????'}`
}

// Names for the types. Any other type is shown with Stripe's name.
const TYPE_LABELS: Record<string, string> = {
  link: 'Link',
  us_bank_account: 'US bank account',
}

function typeLabel(type: string): string {
  return TYPE_LABELS[type] ?? type
}

// methodLabel names a method: by its card if it can be charged, and otherwise
// by its type.
export function methodLabel(pm: MethodWords): string {
  return pm.chargeable ? cardLabel(pm) : typeLabel(pm.type)
}

// methodDetail is the line below the name.
export function methodDetail(pm: MethodWords & { card_exp_month?: number; card_exp_year?: number }): string {
  if (!pm.chargeable) return "Hardcount can't charge it"
  return pm.card_exp_month && pm.card_exp_year
    ? `Expires ${String(pm.card_exp_month).padStart(2, '0')}/${pm.card_exp_year}`
    : 'Saved card'
}

// unchargeableNotice is the sentence for a customer whose methods cannot be
// charged at all. It is null if one of them can.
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

// removeMethodSentence is the question before removing a method, which removes
// it at Stripe too.
//
// Without the only card, new invoices cannot be charged until the customer adds
// one. If others remain and this is the default, the server makes the newest of
// them the default (paymentmethods.Service.Detach). A method that cannot be
// charged is never the default, so removing it changes nothing for the cards.
//
// It promises no email, because a link to add a card is sent only if the
// customer has an address and the server has SMTP.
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
