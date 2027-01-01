// Puts a plan's prices into a table, one for each meter. One label makes the
// columns, such as token_type with input and output. The other labels name the
// rows, such as the model. So 125 prices become about 30 rows.
//
// The label for the columns must be on every price of the meter, with 2 to 8
// values. Take the one with the fewest values, then the one with the fewest
// rows, then the first. A label is no good if two prices would be in one cell,
// or if each row would have only one cell. Without such a label, or with only
// one row, there is no table, and the caller lists the prices. The order stays
// as in the prices.

export interface RateCardRow<P> {
  labels: Record<string, string>
  cells: Record<string, P>
}

export interface RateCard<P> {
  rowKeys: string[]
  columnKey: string
  columns: string[]
  rows: RateCardRow<P>[]
}

const MIN_COLUMNS = 2
const MAX_COLUMNS = 8

export function buildRateCard<P extends { dimension_match?: Record<string, string> | null }>(prices: P[]): RateCard<P> | null {
  if (prices.length < 3) return null
  const keyOrder: string[] = []
  const values = new Map<string, string[]>()
  for (const p of prices) {
    for (const [k, v] of Object.entries(p.dimension_match ?? {})) {
      if (!values.has(k)) { values.set(k, []); keyOrder.push(k) }
      const vs = values.get(k)!
      if (!vs.includes(v)) vs.push(v)
    }
  }
  let best: RateCard<P> | null = null
  for (const k of keyOrder) {
    const n = values.get(k)!.length
    if (n < MIN_COLUMNS || n > MAX_COLUMNS) continue
    if (!prices.every(p => (p.dimension_match ?? {})[k] !== undefined)) continue
    const card = pivot(prices, keyOrder, k, values.get(k)!)
    if (!card) continue
    if (!best || card.columns.length < best.columns.length || (card.columns.length === best.columns.length && card.rows.length < best.rows.length)) best = card
  }
  return best
}

function pivot<P extends { dimension_match?: Record<string, string> | null }>(prices: P[], keyOrder: string[], columnKey: string, columns: string[]): RateCard<P> | null {
  const rowKeys = keyOrder.filter(k => k !== columnKey)
  const rows: RateCardRow<P>[] = []
  const byRow = new Map<string, RateCardRow<P>>()
  for (const p of prices) {
    const m = p.dimension_match ?? {}
    const labels: Record<string, string> = {}
    for (const k of rowKeys) if (m[k] !== undefined) labels[k] = m[k]
    const id = JSON.stringify(rowKeys.map(k => m[k] ?? null))
    let row = byRow.get(id)
    if (!row) { row = { labels, cells: {} }; byRow.set(id, row); rows.push(row) }
    const col = m[columnKey]
    if (row.cells[col] !== undefined) return null
    row.cells[col] = p
  }
  // With one cell in each row it is only a list. With one row it is too short
  // for a table.
  if (rows.length === prices.length || rows.length < 2) return null
  return { rowKeys, columnKey, columns, rows }
}

// rowMatches says whether a row fits the search: every word must be in its
// labels or in the meter's name. Capitals make no difference.
export function rowMatches(labels: Record<string, string>, meterName: string, query: string): boolean {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean)
  if (words.length === 0) return true
  const hay = [meterName, ...Object.values(labels)].join(' ').toLowerCase()
  return words.every(w => hay.includes(w))
}
