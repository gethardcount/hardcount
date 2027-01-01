// downloadServerCSV saves a file that the server writes (/v1/exports/*.csv),
// with all rows. The name is the one that the server sends, or defaultFilename.
export async function downloadServerCSV(path: string, defaultFilename: string): Promise<void> {
  const API_BASE = (window as { __HARDCOUNT_API_BASE?: string }).__HARDCOUNT_API_BASE || ''
  const url = `${API_BASE}${path}`
  const res = await fetch(url, { credentials: 'include' })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`Export failed (${res.status}): ${text}`)
  }
  // Use the server's name, if there is one.
  let filename = defaultFilename
  const cd = res.headers.get('Content-Disposition') || ''
  const match = /filename="([^"]+)"/.exec(cd)
  if (match) filename = match[1]
  const blob = await res.blob()
  const blobUrl = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = blobUrl
  a.download = filename
  document.body.appendChild(a)
  a.click()
  document.body.removeChild(a)
  URL.revokeObjectURL(blobUrl)
}

// csvSafeCell stops a cell from being run as a formula. A spreadsheet runs a
// cell that starts with = + - or @, or with a tab or a carriage return. A
// customer could have such a name, and the operator opens the file. A ' in
// front makes it plain text. Quotes around it do not help.
//
// A number stays as it is. As text, a negative amount would be missing from
// every sum. A cell that starts with a tab is never taken for a number,
// although Number("\t5") is 5.
//
// The server puts ' in front of numbers too, but only in columns that hold
// text.
const CSV_FORMULA_PREFIXES = ['=', '+', '-', '@', '\t', '\r']

export function csvSafeCell(value: string): string {
  if (!value) return value
  const first = value[0]
  if (!CSV_FORMULA_PREFIXES.includes(first)) return value
  if (first !== '\t' && first !== '\r' && value.trim() !== '' && Number.isFinite(Number(value))) return value
  return `'${value}`
}

export function downloadCSV(filename: string, headers: string[], rows: string[][]) {
  const csv = [headers.join(','), ...rows.map(r => r.map(cell => `"${csvSafeCell(String(cell)).replace(/"/g, '""')}"`).join(','))].join('\n')
  const blob = new Blob([csv], { type: 'text/csv' })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = filename
  a.click()
  URL.revokeObjectURL(url)
}
