// The filter of the Credit page in the address (?balance=out|low). Home links
// to it. It is also the filter of GET /v1/credits/balances.

import { ListCreditBalancesBalance } from './gen/schemas/listCreditBalancesBalance.ts'

const LABELS: Record<ListCreditBalancesBalance, { chip: string; empty: string }> = {
  out: { chip: 'Out of credit', empty: 'No customer is out of credit.' },
  low: { chip: 'Low on credit', empty: 'No customer is low on credit.' },
}

/**
 * Returns the filter for a value from the address, or undefined if there is
 * none or it is unknown.
 */
export function creditBalanceFilter(value: string): ListCreditBalancesBalance | undefined {
  return value === ListCreditBalancesBalance.out || value === ListCreditBalancesBalance.low ? value : undefined
}

/**
 * Returns the text of the filter's badge, and the text for when nothing
 * matches.
 */
export function creditBalanceFilterLabels(filter: ListCreditBalancesBalance): { chip: string; empty: string } {
  return LABELS[filter]
}
