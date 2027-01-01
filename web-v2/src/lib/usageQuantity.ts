// Quantities on the Usage Events page. The server sends text with up to 12
// decimals. Never make a number of it, because that could lose digits.

// formatQuantity adds commas and removes zeros at the end:
// "1234567.000000000000" is "1,234,567". It returns anything that is not a
// number as it is.
export function formatQuantity(raw: string): string {
  const m = /^(-?)(\d+)(?:\.(\d*))?$/.exec(raw.trim())
  if (!m) return raw
  const [, sign, whole, frac = ''] = m
  const grouped = whole.replace(/^0+(?=\d)/, '').replace(/\B(?=(\d{3})+(?!\d))/g, ',')
  const fraction = frac.replace(/0+$/, '')
  const out = fraction ? `${grouped}.${fraction}` : grouped
  return out === '0' || out === '' ? '0' : sign + out
}

// unitFor returns the unit for a quantity: "1 call", "2 calls". The operator
// typed the unit, so add an s only to a word in small letters without one. "GB"
// stays.
export function unitFor(quantity: string, unit: string): string {
  const u = unit.trim()
  if (!u) return ''
  const n = Number(quantity)
  if (n === 1 || !/[a-z]$/.test(u) || /s$/.test(u)) return u
  if (/[^aeiou]y$/.test(u)) return u.slice(0, -1) + 'ies'
  if (/(ch|sh|x|z)$/.test(u)) return u + 'es'
  return u + 's'
}

// quantityWithUnit is "12,500 tokens", or only the number if there is no unit.
export function quantityWithUnit(raw: string, unit: string): string {
  const u = unitFor(raw, unit)
  return u ? `${formatQuantity(raw)} ${u}` : formatQuantity(raw)
}
