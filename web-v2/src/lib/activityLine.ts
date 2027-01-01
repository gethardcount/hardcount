// How the dashboard shows the activity (ADR-128). The server writes all the
// words. Here we only format money and times, make links, choose colors and
// group rows by day. Never add words for an event here.
//
// Times are in the zone that is passed in. ActivityList always passes the
// account's. Without one, the browser's is used.

import type { ActivityActor } from './gen/schemas/activityActor'
import type { ActivityLine } from './gen/schemas/activityLine'
import type { ActivityLink } from './gen/schemas/activityLink'
import type { ActivityMoney } from './gen/schemas/activityMoney'
import { formatCents } from './money'

// The colors, each with one meaning (ADR-128). The words say the same, so
// nobody has to see the color. Green is only for money.
export const TONES = {
  neutral: { dot: 'bg-muted-foreground', problem: 'text-muted-foreground' },
  success: { dot: 'bg-success', problem: 'text-success-foreground' },
  warning: { dot: 'bg-warning', problem: 'text-warning-foreground' },
  failure: { dot: 'bg-destructive', problem: 'text-destructive' },
} as const

export type Tone = keyof typeof TONES

// toneOf returns the color of a line. An unknown one from a newer server
// becomes neutral, so that every row has a dot.
export function toneOf(tone: string | undefined): Tone {
  return tone && tone in TONES ? (tone as Tone) : 'neutral'
}

// money shows an amount in its own currency, never in the account's default.
export function money(m: ActivityMoney): string {
  return formatCents(m.cents, m.currency)
}

// actorText says who did it, in the same words as ActorText on the server. It
// is the last part of the small line.
export function actorText(actor: ActivityActor | undefined): string {
  if (!actor) return ''
  switch (actor.kind) {
    case 'person':
      return actor.name ? `by ${actor.name}` : ''
    case 'api_key':
      return actor.name ? `by API key ${actor.name}` : 'by API key'
    case 'customer':
      if (actor.via === 'payment_page') return 'Customer, on the payment page'
      if (actor.via === 'portal') return 'Customer, in the portal'
      return 'Customer'
    case 'automatic':
      return 'Automatic'
  }
  return ''
}

// linkRoute returns the page for a link, or null for plain text. A subscription
// has no page, so go to its customer. A credit note has none either, so go to
// the list of credit notes, filtered by its number. That list searches only in
// the 100 newest notes, so for an older one it finds nothing.
export function linkRoute(link: ActivityLink): string | null {
  switch (link.kind) {
    case 'invoice':
      return `/invoices/${encodeURIComponent(link.id)}`
    case 'credit_note':
      return link.label ? `/credit-notes?search=${encodeURIComponent(link.label)}` : null
  }
  return null
}

function parts(iso: string, tz: string | undefined, opts: Intl.DateTimeFormatOptions): Record<string, string> {
  const out: Record<string, string> = {}
  for (const p of new Intl.DateTimeFormat('en-US', { ...opts, ...(tz ? { timeZone: tz } : {}) }).formatToParts(new Date(iso))) {
    out[p.type] = p.value
  }
  return out
}

// dayKey returns the day of a time in the zone, as yyyy-mm-dd.
export function dayKey(iso: string, tz: string | undefined): string {
  const p = parts(iso, tz, { year: 'numeric', month: '2-digit', day: '2-digit' })
  return `${p.year}-${p.month}-${p.day}`
}

// dayLabel is the heading of a day: "Feb 1, 2027".
export function dayLabel(iso: string, tz: string | undefined): string {
  return new Date(iso).toLocaleDateString('en-US', {
    year: 'numeric', month: 'short', day: 'numeric',
    ...(tz ? { timeZone: tz } : {}),
  })
}

// timeOfDay is the time of a row, below the heading of its day: "10:00 AM".
export function timeOfDay(iso: string, tz: string | undefined): string {
  return new Date(iso).toLocaleTimeString('en-US', {
    hour: 'numeric', minute: '2-digit',
    ...(tz ? { timeZone: tz } : {}),
  })
}

// partTime is a time inside the small line, such as "Expires Nov 1, 2026, 9:00
// AM". The zone is at the top of the card.
export function partTime(iso: string, tz: string | undefined): string {
  return new Date(iso).toLocaleString('en-US', {
    year: 'numeric', month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit',
    ...(tz ? { timeZone: tz } : {}),
  })
}

// zoneName is the name of the zone as in formatDateTime: "GMT+5:30" for
// Asia/Kolkata, "EST" or "EDT" for America/New_York.
function zoneName(iso: string, tz: string | undefined): string {
  return parts(iso, tz, { timeZoneName: 'short' }).timeZoneName ?? ''
}

// zoneHeader names the zone of all times in the card: "Times in GMT+5:30". With
// summer time it can be two ("Times in EST / EDT").
export function zoneHeader(isos: readonly string[], tz: string | undefined): string {
  const names: string[] = []
  for (const iso of isos) {
    const n = zoneName(iso, tz)
    if (n && !names.includes(n)) names.push(n)
  }
  return names.length > 0 ? `Times in ${names.join(' / ')}` : ''
}

// lineTimes returns every time that the lines show, in the rows and in their
// small lines, so that zoneHeader can name every zone.
export function lineTimes(lines: readonly ActivityLine[]): string[] {
  const out: string[] = []
  for (const line of lines) {
    out.push(line.occurred_at)
    for (const seg of line.detail) {
      for (const part of seg) if (part.time) out.push(part.time)
    }
  }
  return out
}

export interface ActivityDay {
  // The day in the account's zone, as yyyy-mm-dd, for the <time> element. The
  // day in UTC can be another one.
  key: string
  label: string
  lines: ActivityLine[]
}

// groupByDay puts the lines under headings of days. It never changes the order
// of the server. If a day comes again later, it gets a second heading.
export function groupByDay(lines: readonly ActivityLine[], tz: string | undefined): ActivityDay[] {
  const days: ActivityDay[] = []
  for (const line of lines) {
    const key = dayKey(line.occurred_at, tz)
    const last = days[days.length - 1]
    if (last && last.key === key) {
      last.lines.push(line)
    } else {
      days.push({ key, label: dayLabel(line.occurred_at, tz), lines: [line] })
    }
  }
  return days
}
