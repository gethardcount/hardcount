// The numbers at the top of the Credit Notes page, from GET
// /v1/credit-notes/stats. Take them from the server, because the page has at
// most 100 notes.
//
// Only refunds that succeeded count as refunded. The amount on a note says what
// should go back, and refund_status says whether it did. The server's limit for
// refunds counts failed ones too, to be careful, so the two numbers can differ.

import { amountsByCurrencyText, formatCentsBare } from './money'
import type { CreditNoteStats } from './gen/schemas/creditNoteStats'
import type { CreditNoteStatsByCurrencyItem } from './gen/schemas/creditNoteStatsByCurrencyItem'

export type { CreditNoteStats }

type MoneyField = Exclude<keyof CreditNoteStatsByCurrencyItem, 'currency'>

export interface CreditNoteStatFigures {
  counts: { all: number; issued: number; voided: number }
  total: string
  /** Card refunds that succeeded. */
  refunded: string
  /** Card refunds without a result yet, or null if there are none. */
  refundPending: string | null
  /** Card refunds that failed, or null if there are none. */
  refundFailed: string | null
  /** Money returned outside Stripe. */
  returnedAnotherWay: string
  /**
   * Credit added to balances, or null if there is none. Only old notes did
   * that (before migration 00281).
   */
  credited: string | null
}

// creditNoteStatFigures makes the server's totals into text. Several currencies
// stand side by side ("$10.00 + €7.00") and are never added. If there is none,
// it is "0.00" without a currency.
export function creditNoteStatFigures(stats: CreditNoteStats): CreditNoteStatFigures {
  const text = (field: MoneyField) =>
    amountsByCurrencyText(stats.by_currency.map(c => ({ currency: c.currency, amount_cents: c[field] })))
  const money = (field: MoneyField) => text(field) ?? formatCentsBare(0)
  return {
    counts: {
      all: stats.issued_count + stats.voided_count,
      issued: stats.issued_count,
      voided: stats.voided_count,
    },
    total: money('total_cents'),
    refunded: money('refunded_cents'),
    refundPending: text('refund_pending_cents'),
    refundFailed: text('refund_failed_cents'),
    returnedAnotherWay: money('out_of_band_cents'),
    credited: text('credited_cents'),
  }
}

export interface CreditNotesListView {
  /**
   * The numbers on the tabs, or null with the refund filter. The server counts
   * by status only, so they would not fit the list.
   */
  tabCounts: CreditNoteStatFigures['counts'] | null
  /**
   * The text for an empty list, and the filter that Clear removes. Null
   * without a filter.
   */
  empty: { title: string; description: string; clear: 'status' | 'refund_status' } | null
}

// creditNotesListView chooses the numbers on the tabs and the text for an empty
// list, for the filters that are set.
export function creditNotesListView(
  counts: CreditNoteStatFigures['counts'] | undefined,
  status: string,
  refundStatus: string,
): CreditNotesListView {
  if (refundStatus) {
    return {
      tabCounts: null,
      empty: refundStatus === 'needs_attention'
        ? {
            title: 'No refunds need attention',
            description: 'No refund has failed, is unconfirmed, or has been pending for more than 72 hours.',
            clear: 'refund_status',
          }
        : { title: 'No credit notes with this refund status', description: 'Clear the filter to see all credit notes.', clear: 'refund_status' },
    }
  }
  return {
    tabCounts: counts ?? null,
    empty: status
      ? { title: `No ${status} credit notes`, description: 'Try a different filter to see more results.', clear: 'status' }
      : null,
  }
}
