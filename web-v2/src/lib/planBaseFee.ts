import type { BillTiming } from './api'

// The Edit plan dialog's base fee and billing timing (ADR-130 §5, §14). The
// server fixes both once a subscription has used the plan, and refuses a base
// of 0 with in_advance (pricing.Service.UpdatePlan). An unused plan with a
// base of 0 is shown billing at the end of each period.
export function editPlanBaseFee(input: {
  baseCents: number
  chosenTiming: BillTiming
  storedTiming: BillTiming
  used: boolean
  interval: string
}): { timing: BillTiming; timingDisabled: boolean; baseHint: string; timingHint: string } {
  const noBase = input.baseCents === 0
  // An unused plan with no base fee bills at the end of each period.
  const timing = input.used ? input.storedTiming : noBase ? 'in_arrears' : input.chosenTiming
  const interval = input.interval === 'yearly' ? 'Yearly' : 'Monthly'
  const timingHint = (timing === 'in_advance'
    ? 'Customer charged the base fee on day 1 of each period; usage settles at period end.'
    : noBase
      ? 'A plan with no base fee bills its usage at the end of each period.'
      : 'Customer charged the base fee plus any usage at the end of each period.') +
    (input.used ? ' Fixed once a subscription has used the plan.' : '')
  return {
    timing,
    timingDisabled: input.used || noBase,
    baseHint: `${interval} recurring charge.${input.used ? '' : ' 0 for no base fee.'}`,
    timingHint,
  }
}
