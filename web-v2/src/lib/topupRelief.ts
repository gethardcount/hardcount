// canRefundUnusedCredit: a paid top-up offers "Refund unused credit", a
// commit relief. Unpaid, it is a draft that granted nothing.
export function canRefundUnusedCredit(inv: { status: string; billing_reason?: string }): boolean {
  return inv.billing_reason === 'topup' && inv.status === 'paid'
}
