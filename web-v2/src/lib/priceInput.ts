// dollarsToRateCents turns an amount that was typed into cents, as text and
// with every digit: "0.000003" becomes "0.0003". It moves the point in the
// text, because a number would change digits.
//
// It returns null for an empty box and for anything that is not a number. A
// price of 0 is allowed, so an empty box must not become 0, or it would save a
// free price that nobody asked for.
//
// It imports nothing, so that it can be tested alone
// (tests/priceInput.test.ts).
export function dollarsToRateCents(input: string): string | null {
  const m = /^(-?)(\d*)(?:\.(\d*))?$/.exec(input.trim())
  // The pattern also fits "", "." and "-", so check that there is a digit.
  if (!m || (!m[2] && !m[3])) return null
  const sign = m[1]
  let intPart = m[2] || '0'
  let frac = m[3] || ''
  // Move the point two places, with digits from after it.
  intPart += frac.slice(0, 2).padEnd(2, '0')
  frac = frac.slice(2)
  intPart = intPart.replace(/^0+(?=\d)/, '')
  let out = frac ? `${intPart}.${frac}` : intPart
  out = out.replace(/(\.\d*?)0+$/, '$1').replace(/\.$/, '')
  return out === '0' || out === '' ? '0' : `${sign}${out}`
}

// dollarsToWholeCents turns an amount of money that was typed ("25", "25.50")
// into cents. It returns null for an empty box, a negative amount, a comma,
// more than two decimals, and an amount too large to be exact. A comma could
// mean two things, so it does not guess. It works on the text, so that 0.29 is
// 29 and not 28.999….
export function dollarsToWholeCents(input: string): number | null {
  const m = /^(\d*)(?:\.(\d{0,2}))?$/.exec(input.trim())
  if (!m || (!m[1] && !m[2])) return null
  const whole = m[1] || '0'
  if (whole.replace(/^0+/, '').length > 13) return null
  return Number(whole) * 100 + Number((m[2] || '').padEnd(2, '0'))
}

// wholeUnits reads a whole number above 0, or returns null. parseInt would read
// "1000.5" as 1000 and "1e3" as 1.
export function wholeUnits(input: string): number | null {
  const t = input.trim()
  if (!/^\d+$/.test(t)) return null
  const n = Number(t)
  return n > 0 && Number.isSafeInteger(n) ? n : null
}

// amountInputError says what is wrong with an amount. example is a right one
// for this box ("25.50"). wholeCents is true for money, which has at most two
// decimals, and false for a price of one unit, which can have more.
export function amountInputError(input: string, example: string, wholeCents: boolean): string {
  const t = input.trim()
  if (t === '') return `Enter an amount, for example ${example}.`
  if (t.includes(',')) return `Use a point for decimals, not a comma: for example ${example}.`
  if (t.startsWith('-')) return "Enter 0 or more. An amount can't be negative."
  if (wholeCents && /^\d*\.\d{3,}$/.test(t)) return `Enter at most two decimals, for example ${example}.`
  if (wholeCents && /^0*[1-9]\d{13,}(\.\d*)?$/.test(t)) return 'That amount is too large.'
  return `Enter a plain number, for example ${example}.`
}

// percentRate reads a percent from 0 to 100 with at most four decimals, or
// returns null. An empty box is null and not 0, because 0 turns the tax off.
export function percentRate(input: string): number | null {
  const m = /^(\d*)(?:\.(\d{0,4}))?$/.exec(input.trim())
  if (!m || (!m[1] && !m[2])) return null
  const n = Number(`${m[1] || '0'}.${m[2] || '0'}`)
  return n <= 100 ? n : null
}
