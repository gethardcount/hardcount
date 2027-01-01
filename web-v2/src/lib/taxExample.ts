import { formatCents } from './money'

// taxExampleAmounts returns the amounts for the example in Settings, Tax, all
// in the account's currency. If the price is without tax, the tax is added to
// it. If the price has the tax in it, the tax is taken out of it. Amounts are
// whole cents.
export function taxExampleAmounts(
  ratePercent: number,
  inclusive: boolean,
  currency: string,
): { base: string; net: string; total: string } {
  const base = 10000
  const bp = ratePercent * 100
  const net = inclusive ? Math.round((base * 10000) / (10000 + bp)) : base
  const total = inclusive ? base : base + Math.round((base * bp) / 10000)
  return {
    base: formatCents(base, currency),
    net: formatCents(net, currency),
    total: formatCents(total, currency),
  }
}
