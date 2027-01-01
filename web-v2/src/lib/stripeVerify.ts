// What the Stripe card says if the key did not pass the check. The server saves
// the text (last_verified_error) and the kind (last_verified_error_kind):
// Stripe refused the key, or could not be asked.
//
// It imports nothing else, so that it can be tested alone.

import type { CalloutTone } from './calloutTone'

export interface StripeVerifyNotice {
  tone: CalloutTone
  title: string
  body: string
  // The title of Details, which has last_verified_error. Say "Stripe's
  // response" only for 'rejected'. For 'unavailable' the text may be an error
  // of our own network, and a row from before migration 0178 can have JSON.
  detailsLabel: string
  // The message after Connect. It only points to the notice.
  toastLevel: 'error' | 'warning'
  toastTitle: string
}

export function stripeVerifyNotice(kind: string | undefined): StripeVerifyNotice {
  if (kind === 'unavailable') {
    // Stripe could not be reached, or answered with a 429 or a 5xx. So do not
    // say that it did not answer. The keys are saved, and nobody knows yet
    // whether they work, so this is amber and not red.
    return {
      tone: 'amber',
      title: "Couldn't check keys with Stripe",
      body: "Stripe couldn't check these keys just now, so they weren't tested. Paste them again in a minute to retry.",
      detailsLabel: 'Details',
      toastLevel: 'warning',
      toastTitle: 'Keys saved, not checked yet',
    }
  }
  // For 'rejected', and for old rows without a kind. Almost all of those were
  // refused too, and the advice is the same.
  return {
    tone: 'red',
    title: "Stripe didn't accept these keys",
    body: 'Copy the current secret and publishable keys from your Stripe dashboard and paste them below.',
    detailsLabel: kind === 'rejected' ? "Stripe's response" : 'Details',
    toastLevel: 'error',
    toastTitle: "Keys saved, but Stripe didn't accept them",
  }
}

// The notice is above the form with the keys.
export const STRIPE_VERIFY_TOAST_BODY = 'See the message above the form.'

// Whether cards can be charged in a mode. 'refused' means that Stripe refused
// the saved key, and also counts for old rows without a kind. A key that could
// not be checked is 'connected', because it was not refused. Settings says that
// it is not checked.
export type StripeKeyState = 'none' | 'refused' | 'connected'

export function stripeKeyState(
  creds: readonly { livemode: boolean; last_verified_error?: string; last_verified_error_kind?: string }[],
  livemode: boolean,
): StripeKeyState {
  const key = creds.find(c => c.livemode === livemode)
  if (!key) return 'none'
  if (key.last_verified_error && key.last_verified_error_kind !== 'unavailable') return 'refused'
  return 'connected'
}

// The banner in live mode while no card can be charged, or null. Without a key
// nothing is charged at all, and the invoice is emailed to the customer
// (emailInvoiceOnce in billing/engine.go). With a refused key the charge is
// tried, and Stripe refuses it. So the two need different words. Both are red,
// because amber is for test mode. While the keys load it is null.
export interface LiveStripeBanner {
  text: string
  cta: string
}

export function liveStripeBanner(state: StripeKeyState | undefined): LiveStripeBanner | null {
  if (state === 'refused') return { text: 'Stripe refused your live key, so card charges fail.', cta: 'Replace key' }
  if (state === 'none') {
    return { text: "Stripe isn't connected, so cards can't be charged. Customers get invoices by email to pay.", cta: 'Connect Stripe' }
  }
  return null
}
