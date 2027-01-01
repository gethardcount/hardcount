// Usage that no price of its meter covers, so it is not billed. The server
// sends it in rows with no_price. Its own warning has the name of the event and
// not of the meter, so make the notice from the rows, and show the server's
// words in Details.

export interface UnpricedMeter {
  meterId: string
  meterName: string
  unit: string
  quantity: number
}

export function unpricedMeters(
  meters: { meter_id: string; meter_name: string; event_name: string; unit: string; prices: { no_price?: boolean; quantity: string }[] }[],
): UnpricedMeter[] {
  const out: UnpricedMeter[] = []
  for (const m of meters) {
    const quantity = m.prices.filter(r => r.no_price).reduce((sum, r) => sum + Number(r.quantity), 0)
    if (quantity <= 0) continue
    // A meter with two currencies comes twice. Make one line of it.
    const seen = out.find(u => u.meterId === m.meter_id)
    if (seen) seen.quantity += quantity
    else out.push({ meterId: m.meter_id, meterName: m.meter_name || m.event_name, unit: m.unit, quantity })
  }
  return out
}

export const UNPRICED_TITLE = 'Some usage has no price'
export const UNPRICED_SENTENCE = "Usage that matches no price isn't billed. Add a price for it on the plan."

// unpricedLine is "1,250 tokens on Tokens", with up to 4 decimals. Do not
// shorten the number, because that much is not billed.
export function unpricedLine(m: UnpricedMeter): string {
  const qty = m.quantity.toLocaleString('en-US', { maximumFractionDigits: 4 })
  return `${qty}${m.unit ? ` ${m.unit}` : ''} on ${m.meterName} not billed.`
}

// meterQuantityLine is the line under a meter's name. total_quantity has only
// usage with a price, as on the invoice. If all usage is without one, "0
// tokens" alone would be wrong beside a notice about 12,400 tokens, so name
// both. Say "priced" and not "billed", because this period has no invoice yet.
// Examples:
//
// - "12,400 tokens"
// - "12,400 tokens · 3 prices"
// - "0 tokens priced · 12,400 tokens with no price"
export function meterQuantityLine(m: {
  unit: string
  total_quantity: string
  prices: { no_price?: boolean; quantity: string }[]
}): string {
  const qty = (n: number) => `${n.toLocaleString('en-US', { maximumFractionDigits: 4 })}${m.unit ? ` ${m.unit}` : ''}`
  const priced = Number(m.total_quantity)
  const noPrice = m.prices.filter(r => r.no_price).reduce((sum, r) => sum + Number(r.quantity), 0)
  const prices = m.prices.filter(r => !r.no_price).length
  const parts = noPrice > 0 ? [`${qty(priced)} priced`, `${qty(noPrice)} with no price`] : [qty(priced)]
  if (prices > 1 || (noPrice > 0 && prices > 0)) parts.push(`${prices} price${prices === 1 ? '' : 's'}`)
  return parts.join(' · ')
}
