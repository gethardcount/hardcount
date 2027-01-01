// The choices for payment terms in New invoice, in days from the invoice date
// to the due date. 0 means due on receipt.
const PRESET_DAYS = [0, 7, 14, 30, 60]

// paymentTermOptions returns these, with the account's own terms if they are
// not among them. New invoice starts with those, so they must be a choice.
export function paymentTermOptions(accountDays: number): { value: string; label: string }[] {
  const days = PRESET_DAYS.includes(accountDays) ? PRESET_DAYS : [...PRESET_DAYS, accountDays].sort((a, b) => a - b)
  return days.map(d => ({ value: String(d), label: d === 0 ? 'Due on receipt' : `Net ${d}` }))
}
