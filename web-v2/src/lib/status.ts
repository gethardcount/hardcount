// creditNoteReasonLabel returns words for the reason of a credit note. Notes
// that the system made have a code, such as subscription_downgrade. What an
// operator wrote is returned as it is.
export function creditNoteReasonLabel(reason: string): string {
  switch (reason) {
    case 'subscription_downgrade': return 'Plan downgrade'
    case 'subscription_quantity_decrease': return 'Quantity decrease'
    case 'subscription_item_removed': return 'Item removed'
    case 'subscription_cancellation': return 'Cancellation'
    default: return reason
  }
}

// paymentIsUnresolved says whether Stripe has not yet said if a charge worked,
// like domain.InvoicePaymentStatus.IsInFlight on the server. Always use it, and
// do not check payment_status by hand. It is easy to forget 'unknown', and then
// the page would offer to charge an invoice that may already be paid.
export function paymentIsUnresolved(paymentStatus: string): boolean {
  return paymentStatus === 'unknown'
}

// paymentStatusLabel returns words for payment_status, for the filter of the
// invoice list. An unknown value is shown as it is.
export function paymentStatusLabel(status: string): string {
  switch (status) {
    case 'pending': return 'Payment pending'
    case 'succeeded': return 'Paid'
    case 'failed': return 'Payment failed'
    // Stripe has not yet said whether the charge worked.
    case 'unknown': return 'Payment status unknown'
    default: return `Payment ${status.replace(/_/g, ' ')}`
  }
}
