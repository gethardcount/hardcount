# Rate limits

Hardcount does not limit calls made with an API key or a dashboard session.
It limits what one client address can send before anyone has signed in, and
how fast one customer can start purchases. A request over a limit gets `429`
and runs nothing.

## The limits

| Requests | Limit | Counted for each |
|---|---|---|
| Sign-in, sign-out, the test/live switch, password reset and invites (`/v1/auth…`), `/v1/bootstrap`, and the hosted invoice and credit pages (`/v1/public/…`), all together | 200 a minute | Client IP address |
| A purchase from a credit page: `POST /v1/public/cost-dashboard/{token}/topups`, on top of the limit above | 10 an hour | Customer |

No setting changes them. 200 a minute lets about 50 people behind one office
address each sign in, or open and pay an invoice, in the same minute.

**The count refills steadily.** A full allowance lets that many requests
through at once. After that, one comes back every 0.3 seconds for an address,
and every 6 minutes for a customer's purchases.

**Each server copy counts on its own, in memory.** With three copies, one
address can send up to 600 a minute. A restart clears the counts.

**Behind a load balancer or proxy, set `TRUST_PROXY`,** or every client shares
its address and one count ([Settings](../settings.md#why-trust_proxy-matters)).

A purchase counts once its body and token are good and the customer is not
archived, even if it is then refused, for example because the amount is under the smallest purchase.

Sign-in has a second, separate guard: after failed sign-ins for one email it
answers `429` with code `login_throttled`. See
[Errors](errors.md#429-too-many-requests).

## The 429 answer

```json
{
  "error": {
    "type": "rate_limit_error",
    "code": "rate_limited",
    "message": "too many requests — please retry after the rate limit resets",
    "request_id": "req_…"
  }
}
```

Its `Retry-After` header is the number of seconds until the next request can
pass, at least 1. Wait that long, then send the same request again. Nothing
ran and nothing was stored.

## Set your own limit

If you run Hardcount and want a limit on API calls, set it in the proxy or
load balancer in front. The Compose stack's nginx carries two for each
address, switched off: [how to switch them on](../production-one-vm.md#3-add-https-with-caddy).
Their `429` is nginx's own page, with no `Retry-After` header.

- **Give the usage routes room** (`/v1/usage-events…` and
  `/v1/integrations/litellm…`). LiteLLM can drop an event it was refused, and
  that usage is never billed.
- **Give the gate room too** (`GET /v1/gate`). To a gateway, a refused ask is
  no answer.
