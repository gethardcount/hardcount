// The address to which Stripe sends its events, and the command for a server
// that Stripe cannot reach. An address on this computer (localhost) cannot be
// reached from the internet. There, `stripe listen` gets the events from Stripe
// and passes them on. It also prints the secret for step B
// (docs/guides/connect-stripe.md). The command names the events that Hardcount
// needs, because the Stripe CLI does not start without a choice.
//
// It imports nothing, so that it can be tested alone.

export function stripeWebhookUrl(apiOrigin: string, endpointId: string): string {
  return `${apiOrigin}/v1/webhooks/stripe/${endpointId}`
}

// isLocalAddress says whether an address is on this computer, where Stripe
// cannot reach it.
export function isLocalAddress(url: string): boolean {
  let host: string
  try {
    host = new URL(url).hostname
  } catch {
    return false
  }
  return host === 'localhost' || host.endsWith('.localhost') || host === '127.0.0.1' || host === '[::1]'
}

export function stripeListenCommand(webhookUrl: string, events: readonly string[]): string {
  return `stripe listen --events ${events.join(',')} --forward-to ${webhookUrl}`
}
