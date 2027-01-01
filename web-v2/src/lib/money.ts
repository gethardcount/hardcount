// Shows money. lib/api exports these too.
//
// An amount is always shown in the currency of its own record. There is no
// default, so a call without a currency does not compile. For an amount that
// has none, such as a 0 without any record, use formatCentsBare.

const CURRENCY_SYMBOLS: Record<string, string> = {
  USD: '$', EUR: '€', GBP: '£', JPY: '¥', CNY: '¥',
  INR: '₹', BRL: 'R$', CAD: 'CA$', AUD: 'A$', CHF: 'CHF ',
  SGD: 'S$', HKD: 'HK$', NZD: 'NZ$', SEK: 'kr ', NOK: 'kr ',
  DKK: 'kr ', ZAR: 'R', KRW: '₩', MXN: 'MX$', PLN: 'zł',
  CZK: 'Kč ', HUF: 'Ft ', ILS: '₪', AED: 'AED ', SAR: 'SAR ',
  THB: '฿', MYR: 'RM ', IDR: 'Rp ', PHP: '₱', VND: '₫',
  CLP: 'CL$', COP: 'CO$', PEN: 'S/', ARS: 'AR$', TWD: 'NT$',
}

export function getCurrencySymbol(code: string): string {
  return CURRENCY_SYMBOLS[code.toUpperCase()] || code.toUpperCase() + ' '
}

export function formatCents(cents: number, currency: string): string {
  return centsWithSymbol(cents, getCurrencySymbol(currency))
}

// formatCentsBare shows an amount without a currency. Never guess one.
export function formatCentsBare(cents: number): string {
  return centsWithSymbol(cents, '')
}

function centsWithSymbol(cents: number, symbol: string): string {
  const sign = cents < 0 ? '-' : ''
  const abs = Math.abs(cents)
  return `${sign}${symbol}${Math.floor(abs / 100).toLocaleString('en-US')}.${String(abs % 100).padStart(2, '0')}`
}

export interface CurrencyAmount { currency: string; amount_cents: number }

// sumByCurrency adds up the amounts of each currency, and never of two. It
// leaves out zeros and puts the largest first.
export function sumByCurrency(amounts: readonly CurrencyAmount[]): CurrencyAmount[] {
  const totals = new Map<string, number>()
  for (const a of amounts) {
    const c = a.currency.toUpperCase()
    totals.set(c, (totals.get(c) ?? 0) + a.amount_cents)
  }
  return [...totals]
    .filter(([, cents]) => cents !== 0)
    .map(([currency, amount_cents]) => ({ currency, amount_cents }))
    .sort((a, b) => b.amount_cents - a.amount_cents || a.currency.localeCompare(b.currency))
}

// amountsByCurrencyText shows an amount for each currency with "+" between
// them, and never one sum. It leaves out zeros. After three it only says how
// many more there are. It returns null if nothing is left.
export function amountsByCurrencyText(byCurrency: readonly CurrencyAmount[]): string | null {
  const owed = byCurrency.filter(a => a.amount_cents > 0)
  if (owed.length === 0) return null
  const shown = owed.length > 3 ? owed.slice(0, 2) : owed
  const parts = shown.map(a => formatCents(a.amount_cents, a.currency))
  const rest = owed.length - shown.length
  if (rest > 0) parts.push(`${rest} other currencies`)
  return parts.join(' + ')
}

// outstandingText is the line "N open invoices · X outstanding" on Home. The
// number counts all currencies, so the amount has to name them all too.
export function outstandingText(
  openInvoices: number,
  byCurrency: readonly CurrencyAmount[],
): string {
  const count = `${openInvoices} open ${openInvoices === 1 ? 'invoice' : 'invoices'}`
  const amounts = amountsByCurrencyText(byCurrency)
  return amounts ? `${count} · ${amounts} outstanding` : count
}

