// The rows with totals on the Usage page. Each meter has its own unit, so never
// add two meters together. The totals come from the server (GET
// /v1/usage-events/aggregate). Here we only make the small chart.

export interface DailyPoint {
  date: string
  value: string
}

// addDays returns the day n days later. It works in UTC, so the browser's zone
// makes no difference.
export function addDays(date: string, n: number): string {
  const [y, m, d] = date.split('-').map(Number)
  const t = new Date(Date.UTC(y, m - 1, d + n))
  return t.toISOString().slice(0, 10)
}

// fillDays returns a number for each day, with 0 for a day without events,
// because the server sends only days with events. Without an end it goes to
// today, or to the last event if that is later. Without a start it begins at
// the first event. It returns at most the last maxDays days, or the line could
// not be read.
export function fillDays(daily: DailyPoint[], from?: string, to?: string, today?: string, maxDays = 366): number[] {
  if (daily.length === 0 && (!from || !(to || today))) return []
  const sorted = [...daily].sort((a, b) => a.date.localeCompare(b.date))
  let start = from || sorted[0]?.date
  const lastEvent = sorted[sorted.length - 1]?.date
  const end = to || [today, lastEvent].filter((d): d is string => !!d).sort().pop()
  if (!start || !end || start > end) return []
  const byDate = new Map(sorted.map(p => [p.date, Number(p.value) || 0]))
  // Keep the newest days, which matter most.
  let span = 0
  for (let d = start; d <= end && span <= maxDays; d = addDays(d, 1)) span++
  if (span > maxDays) start = addDays(end, -(maxDays - 1))
  const out: number[] = []
  for (let d = start; d <= end; d = addDays(d, 1)) out.push(byDate.get(d) ?? 0)
  return out
}

// sparklinePoints turns the values into the points of an SVG line in a box of w
// by h. The bottom is 0. So a steady value is a line at the top, and only zeros
// are a line at the bottom.
export function sparklinePoints(values: number[], w: number, h: number): string {
  if (values.length === 0) return ''
  const max = Math.max(...values)
  const min = Math.min(0, ...values)
  const range = max - min
  const stepX = values.length > 1 ? w / (values.length - 1) : 0
  return values
    .map((v, i) => {
      const x = values.length > 1 ? i * stepX : w / 2
      const y = range === 0 ? h : h - ((v - min) / range) * h
      return `${round(x)},${round(y)}`
    })
    .join(' ')
}

function round(n: number): number {
  return Math.round(n * 10) / 10
}
