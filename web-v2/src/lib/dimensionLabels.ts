// labelRowsToMatch turns the rows of the label editor into a price's
// dimension_match, or returns the error for each wrong row. It refuses the same
// name twice. An object can hold it only once, so one of the two would be lost,
// and the server could not see that. A row with only a name or only a value is
// refused too, and an empty row is left out.
//
// It imports nothing, so that it can be tested alone
// (tests/dimensionLabels.test.ts).

export interface LabelRow { key: string; value: string }
export interface LabelRowError { key?: string; value?: string }

export function labelRowsToMatch(rows: LabelRow[]):
  { match: Record<string, string> } | { errors: Record<number, LabelRowError> } {
  const match: Record<string, string> = {}
  const firstRow = new Map<string, number>()
  const errors: Record<number, LabelRowError> = {}
  rows.forEach((row, i) => {
    const k = row.key.trim()
    const v = row.value.trim()
    if (!k && !v) return
    const err: LabelRowError = {}
    if (!k) err.key = 'Enter a label name, or remove this row.'
    else if (firstRow.has(k)) err.key = `"${k}" is already label ${firstRow.get(k)! + 1}. A price matches each label name once.`
    if (!v) err.value = 'Enter a value.'
    if (err.key || err.value) {
      errors[i] = err
    }
    if (k && !firstRow.has(k)) firstRow.set(k, i)
    if (!err.key && !err.value) match[k] = v
  })
  return Object.keys(errors).length > 0 ? { errors } : { match }
}
