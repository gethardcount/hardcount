// Dialog words on the subscription page that depend on state.
// Dates come in already formatted, so this stays plain data for the unit tests.

// The typed confirm of a cancel. A cancel bills a final invoice for the usage
// so far (billing.Engine priceFinalOnCancel) and leaves every invoice already
// made as it is, so the words name both.
export const CANCEL_IMMEDIATELY_SENTENCE =
  "Ends the subscription now. Usage so far goes on a final invoice. Invoices already made stay as they are, and unpaid ones stay owed. This can't be undone."
