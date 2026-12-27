# ADR-095: Login-security roadmap & MFA design — minimal-complete for a self-hostable B2B money dashboard

Date: 2026-07-17
Status: Accepted as the DESIGN OF RECORD. The **decision** is settled — pull **MFA + offline breached-password forward** out of ADR-094's indefinite "deferred," build them in the *safe-complete* form below, and mark the consumer-scale controls **never** for this product shape. **Phasing amended 2026-07-18 (landing gates).** Split the deferred work. The two Phase-0 **floor** items — the embedded breached-password set + prod-TLS/`Secure` cookie — are **decoupled from the MFA bundle** and made a **hard pre-first-deployment gate**: cheap, non-weaponizable, **zero rework** when MFA lands, so deferring them alongside Phase 1 buys nothing. **Phase 1** (homegrown TOTP MFA **+** the ADR-094 per-account throttle, shipped as one unit) stays deferred but is itself a **hard gate — no first external/production deployment ("first DP") goes live without it** — the moment the NIST §5.2.2 per-account-failure gap stops being theoretical (rotating IPs otherwise give unlimited per-account guesses). *(Withdrawn 2026-10-18: MFA no longer gates go-live, and the throttle ships on its own. See the [amendment](#amendment-2026-10-18-mfa-is-no-longer-a-go-live-gate).)* No code ships from this ADR; these are the landing conditions. **Corrected 2026-10-18:** the process caveat's claim that `ClientIP` was already fixed was false; see the [amendment](#amendment-2026-10-18-the-session-ip-was-not-fixed). **Phase 0(a) shipped 2026-10-18:** the embedded breached-password list replaced the `commonPasswords` stub; see the [amendment](#amendment-2026-10-18-the-breached-password-list-shipped). **Corrected 2026-10-18:** `pquerna/otp` is Apache-2.0, not MIT, and `zitadel/saml` serves the identity-provider side; see the [amendment](#amendment-2026-10-18-two-library-facts). **Phase 0(b) shipped 2026-10-18:** staging and production always mark the session cookie `Secure`, and the Compose quickstart runs as `local`; see the [amendment](#amendment-2026-10-18-the-session-cookie-is-always-secure-in-production). **Amended 2026-10-18 (go-live gate):** MFA is built when a trigger fires, not before go-live; see the [amendment](#amendment-2026-10-18-mfa-is-no-longer-a-go-live-gate). **Amended 2026-10-18 (sign-in limiter without Redis):** the per-address `/v1/auth` limiter counts in the process when Redis is down or not configured. Production has required Redis to start since 2026-08-30. See the [amendment](#amendment-2026-10-18-the-sign-in-limiter-without-redis). **Amended 2026-12-27:** one in-memory limit of 200 requests a minute per address covers everything before sign-in, and Redis is gone; see the [amendment](#amendment-2026-12-27-one-limit-before-sign-in-in-memory).
Relates: ADR-011 (email+password auth), ADR-014 (homegrown/embedded SSO+MFA, no SaaS vendor, air-gap constraint), ADR-081 (team invites, **no RBAC** — every member holds full permissions), ADR-093 (CSRF gate), ADR-094 (login brute-force protection — this ADR **refines** its deferred plan).

## Summary

This ADR is the design of record. MFA is not built. The breached-password check shipped on 2026-10-18 (Phase 0(a)). When a password is set or reset, Hardcount refuses about 30,000 passwords of 12 or more characters, in any letter case. They come from the top million of a leaked-password list, compiled into the binary. The `Secure` cookie shipped the same day (Phase 0(b)). In staging and production the session cookie is always `Secure`, so browsers send it only over HTTPS or to `localhost`. Plain HTTP is for `APP_ENV=local`, which the Compose quickstart now uses. Hardcount keeps its existing login protections and adds two controls that were previously deferred: multi-factor authentication (MFA) with time-based one-time codes (TOTP), and a check that rejects known-breached passwords when a password is set. By default both run inside the `hardcount` binary with no outside service, because self-hosted deployments may have no internet access. MFA must ship complete, not as bare TOTP. A correct password only opens a short-lived partial session, which is capped on wrong codes and guarded against code reuse. Recovery codes and a break-glass reset command cover lost devices. MFA is forced on the bootstrap operator, and sensitive actions such as revealing Stripe keys ask the user to re-authenticate. Consumer-scale controls such as CAPTCHA, automatic account lockout and risk-based login are never built for this operator-only dashboard. Amended 2026-07-18: the embedded breached-password set and required TLS with a `Secure` cookie in production must ship before the first deployment, separately from MFA. Amended 2026-10-18: MFA is no longer a go-live gate. It is built when an operator or partner asks for two-factor sign-in, or a customer's security review requires it. Before go-live, Hardcount ships what protects sign-in with no setup: the breached-password check, TLS with a `Secure` cookie in production, and the per-account login throttle, which now ships on its own. The throttle slows repeated failures down instead of locking the account. As shipped (ADR-094 amendment of the same date), it counts per IP and account together and per account over all addresses, and a browser that signed in before is counted on its own. A team that wants two-factor sign-in sooner can put the dashboard behind its own SSO or VPN; Hardcount requires neither. Corrected 2026-10-18: the TOTP library `pquerna/otp` is Apache-2.0, not MIT, and needs v1.5.0 or later; the SAML library named for Phase 2 is withdrawn, as in ADR-014. Amended 2026-10-18: the per-address sign-in limiter on `/v1/auth` never stops limiting. It counts in Redis, shared by every copy, while Redis answers. When a Redis call fails, or no Redis is configured, it counts in the process with the same limit, so each copy counts on its own. Production has required a reachable Redis to start since 2026-08-30, for the other rate limiters. Amended 2026-10-31: sign-in and bootstrap have their own limit, `HARDCOUNT_RATE_LIMIT_AUTH_PER_MIN`, still 100 a minute per address, and the general API and dashboard limit is 1,000 a minute ([amendment](#amendment-2026-10-31-sign-in-gets-its-own-limit-the-general-limit-is-1000-a-minute)). Amended 2026-12-27: Hardcount no longer uses Redis. Everything reached without signing in shares one in-memory limit of 200 requests a minute per address, and calls with a key or a session have none ([amendment](#amendment-2026-12-27-one-limit-before-sign-in-in-memory)).

## Context

Hardcount's login surface is a **small, known, operator-only B2B dashboard** guarding Stripe keys and customer PII — not a consumer sign-in wall. A design review during the MANUAL_TEST walkthrough asked two questions ADR-094 left open: (1) should MFA + breached-password be pulled forward, given a serious B2B customer's security review will gate on them for a money product; and (2) which of ADR-094's deferred controls are genuinely needed for *this* shape versus consumer-scale over-engineering to cut.

To answer them without hand-waving, an **adversarial design panel** ran (four independent designs from different lenses — MVP, compliance/SOC2, self-host/air-gap, attacker-economics — each red-teamed, then synthesized). This ADR records the synthesized result.

### Process caveat (and corrections)

Two honesty notes about the panel:

- **One lens dropped** (attacker-economics) to a tooling failure; the synthesis ran on three fully red-teamed lenses. The remaining critiques covered the attacker-economics angle well, but the design **should get a fresh red-team pass at build time** (Phase 1), which happens naturally.
- **The panel agents inspected a stale worktree branch** (`fix/org-tz-seam-overbill`, predating this session's merges), so several of its "verified in-tree, current-state" claims are **wrong for `main`** and were re-verified. Corrections:
  - It flagged the weaponizable email-keyed lockout as "still live, no removal migration." **False on `main`** — `internal/user/lockout.go`, `users.locked_until`, and `ErrAccountLocked` were removed (#497→#499, migration 0154). That "remove the lockout" item is **done**.
  - It flagged `ClientIP` as trusting a spoofable leftmost `X-Forwarded-For`. **Already fixed on `main`** — `middleware.TrustedRealIP` only honors XFF from allow-listed trusted proxies. *(False for the session IP; fixed 2026-10-18. See the [amendment](#amendment-2026-10-18-the-session-ip-was-not-fixed).)*
  - Genuinely still open: the breached-password check is still the ~10-entry `commonPasswords` stub in `ValidatePassword`.

  Net: the panel's "Phase 0 NOW" list is *mostly already shipped*; only the breached-password set and a TLS/Secure-cookie prod check remain.

## Decision — the minimal-complete design

Keep the lean floor, pull exactly two things forward (MFA + breached-password), build MFA in a form that survives a security review, and refuse the consumer-scale machinery.

### Phase 0 — floor (mostly already shipped)

Keep bcrypt-12, the per-IP `/v1/auth` limiter, constant-time anti-enumeration (identical 401 + dummy bcrypt), the min-12 / 72-byte / common-password policy, the CSRF gate, session-revoke-on-reset, single-use hashed reset tokens, and `TrustedRealIP`.

**Remaining Phase-0 work — a HARD pre-first-deployment gate (amended 2026-07-18), NOT bundled with MFA:** (a) replace the `commonPasswords` stub with the embedded offline breached set (below); (b) mandate TLS in production — `Secure` cookie in prod, plain-HTTP is **dev-only**. Reject the framing of plain-HTTP LAN as a *feature*: over HTTP the session cookie and TOTP are sniffable and MFA buys nothing against a LAN adversary.

Why decoupled from Phase 1: today's live password floor is a **~10-entry `commonPasswords` stub**, so human-pattern passwords (`Nimbus@2026!`, `Password1234`) pass min-12 and land squarely in a distributed guesser's first attempts. The embedded breached set is **cheap, non-weaponizable, and needs zero rework when MFA arrives** — so deferring it *with* the MFA bundle costs real protection for no benefit. It is the one item that must not wait.

### The strategic pull-forward: homegrown TOTP MFA (Phase 1)

MFA is the one control that covers the **stolen/stuffed correct-password** threat that bcrypt, policy, and any throttle cannot — and the line-item a B2B security review gates on for a Stripe-key holder. **Landing gate (amended 2026-07-18): Phase 1 = MFA + the ADR-094 per-account throttle as one unit, and no first DP ships without it live.** A throttle alone is half a fix (it caps distributed *guessing*, not a *correct stolen* password); MFA alone leaves distributed guessing uncapped. With **no RBAC** (ADR-081) any one member's password is a full-org-compromise target, so this gate hardens before real teams exist. Build it in its **safe-complete** form; the pieces below are inseparable (shipping TOTP without them is the trap all three panel designs initially fell into):

- **Method:** TOTP per RFC 6238 (HMAC-SHA1, 6 digits, 30 s step, ±1 step skew, 160-bit `crypto/rand` secret), via a **vendored in-process pure-Go lib** (e.g. `pquerna/otp`, MIT). "Homegrown" (ADR-014) means *in-process, no SaaS, no runtime network* — not hand-rolled crypto. TOTP is the baseline over WebAuthn (origin-agnostic, no attestation/RP-ID config); WebAuthn/passkeys is a **later** additive phishing-resistant factor, not the baseline. **Not** SMS/email OTP.
- **Enrollment:** self-service in Settings→Security. Server mints the secret, stores it **AES-256-GCM-encrypted** (`HARDCOUNT_SECRET_ENCRYPTION_KEY`; **fail-loud at boot** if MFA is enabled and the key is unset), marked *pending*, and returns an `otpauth://` URI + a **locally-rendered** QR data-URI (no external QR service; issuer/label from the deployment's configured name, validated so two self-hosted instances don't collide in an authenticator app). The user must enter one current code to **confirm binding** before activation (catches mis-scans).
- **Verification state machine — the load-bearing part** (omitted by every source design, flagged by every critique): a correct password mints a **short-TTL (~5 min), single-use, server-side partial-session bound to the RESOLVED user id** (never a client-supplied id) with **no dashboard access**; only a valid TOTP or recovery code upgrades it to the real `httpOnly hardcount_session` cookie. **Enforce at session-mint, not per-handler** (avoids a missed-gate hole).
- **MFA needs its OWN throttle** (the key insight): a 6-digit TOTP with ±1 skew is ~3 live codes per million — an **online-brute-forceable** secret the attacker attacks *after* passing the password. So the partial-session carries a **per-session OTP-attempt cap** (e.g. 5 wrong → invalidate, force password re-auth) plus a **single-use / last-consumed-timestep replay guard**. This cap is **non-weaponizable** — it only slows the already-password-authenticated OTP step, nothing like the removed account lockout.
- **Recovery:** 10 single-use, ≥128-bit, hashed-at-rest recovery codes, shown once at confirm, burned on use, regenerate-invalidates-prior + fires a notification. **Primary offline recovery — deliberately not email/SMS** (SMTP is optional here, and email shares the compromise surface — the same circularity that rules out email-OTP). Lost-everything fallback: a **break-glass MFA-reset subcommand in the MAIN `hardcount` binary** (so single-operator containers aren't bricked — not a separate `hardcount-admin` a locked-down PaaS may lack), audited (`mfa_break_glass_reset`) on every use. **Password reset must NOT short-circuit MFA** (post-reset login still presents the second factor).
- **Enforcement + the no-RBAC implication (ADR-081):** a per-user enrolled flag + an org-level `require_mfa` policy. Because there is **no RBAC** (every member holds full permissions), disabling MFA, toggling `require_mfa` off, or resetting another member's MFA must require **step-up re-auth or CLI break-glass** — never a bare shared-permission action, or one compromised member strips the org's second factor. **MFA is forced on the platform/bootstrap operator that holds the Stripe keys** — not left to a default-off toggle. Recommend `require_mfa` **default-ON for new orgs** (with an unmissable enroll nag), **default-OFF only for the very first bootstrapping operator** so they can't self-lock on day one.
- **Step-up re-auth for crown-jewel actions:** reveal/rotate Stripe keys, change payout/bank details, disable MFA, toggle `require_mfa`, view/rotate API keys, invite/remove members. Login is otherwise the only gate — a stolen 7-day session or an unlocked laptop would otherwise mean full key exfiltration with no re-challenge.
- **Audit vocabulary (repo-specific must-do):** the audit vocabulary is **closed and totality/CHECK-constraint-gated**. Adding MFA requires extending it — `mfa_enrolled`, `mfa_disabled`, `mfa_challenge_failed`, `recovery_code_used`, `mfa_break_glass_reset` — **with its CHECK-expansion migration in the same commit**, or the events are literally unrecordable and fail the totality test. Reference `user_id`, never plaintext email.
- **Security-notification emails** (best-effort, degrade gracefully when SMTP is absent): MFA disabled, recovery codes regenerated, password changed, new-device login. The one real-time signal that catches a silent takeover — passive audit rows nobody reads don't.

### Offline breached-password (Phase 0/1)

Reject known-breached passwords **at password-SET time only** (bootstrap-create, reset-confirm, future change-password), reusing the existing `ValidatePassword` seam. Ship an **embedded** (compiled into the binary — not a mountable sidecar that can be absent and silently fail-open) **exact-match ordered top-N (~1M by prevalence)** set (binary search / map: zero false positives, can't be absent, no filter tuning). Refresh out-of-band by rebuilding in a release — **never fetched at runtime**. **No** login-time recheck (MFA is the better answer to "a password later got breached"; login-time adds latency + a timing oracle + forced resets). **No** runtime `api.pwnedpasswords.com` call by default (air-gap); the HIBP k-anonymity API is at most an explicit opt-in for internet-connected deployments.

### Minimal `(IP × account)` soft throttle — conditional, simplified

The non-weaponizable account-facing brake for **non-MFA** users and a bcrypt-DoS damper: a Postgres-backed increasing-delay / temporary-429 on `(IP × account)` — **no bare account lock, and NO IP-prefix bucketing**. Prefix bucketing (/24, /64) is botnet-defeating consumer-scale sophistication for a distributed-guessing pressure that doesn't exist at zero customers; plain `(IP × account)` is the pre-launch-complete shape. This **refines ADR-094**, which specified prefix keying. Build it with the MFA package or when observed pressure appears — whichever first.

## Phased roadmap (with triggers)

- **Phase 0 — floor (mostly done):** remaining = embedded breached-password set + TLS/Secure-cookie in prod. *Trigger: immediate; small self-contained PRs.*
- **Phase 1 — the MFA package (committed pre-launch):** homegrown TOTP in the safe-complete form above (confirm-on-enroll, encrypted secret, partial-session, OTP-attempt cap, replay guard, recovery codes, break-glass, force-on-bootstrap-operator + `require_mfa`, step-up for crown jewels, audit-vocab extension + CHECK migration, security-notification emails, minimal `(IP × account)` throttle). *Trigger: **before onboarding the first external operator or the first DP security review** — built ahead of the deadline, not scrambled under it.*
- **Phase 2 — DP-triggered, additive:** embedded in-process OIDC/SAML SSO (`zitadel/oidc` + `zitadel/saml`, ADR-014); WebAuthn/passkeys as an additive phishing-resistant factor for HTTPS deployments; optional opt-in HIBP k-anonymity (off by default); RBAC to properly scope the `require_mfa` / MFA-disable boundaries. *Trigger: a named DP demand (SSO/SAML, hardware-key MFA) or a compliance control the enforced-MFA + top-N set doesn't satisfy.*
- **Phase 3 — conditional (only under observed pressure):** a self-hosted proof-of-work step-up rung, IP-prefix bucketing on the throttle, login-time breached recheck — each only if the concrete pressure shows in logs, none with CAPTCHA or a SaaS vendor. *Trigger: credential-stuffing / distributed guessing actually observed.*

## Do NOT build (never — for this product shape)

Structurally mismatched to an operator-only, air-gapped, tiny-user-set money engine; revisit only on a fundamental pivot to public/consumer signup:

- **Bare per-account hard lockout** (auto-lock after N fails) — weaponizable DoS (OWASP anti-pattern); never touches live sessions so it can't stop a compromised account. (Already removed; do not reintroduce.)
- **Aggregate credential-stuffing detection** (HLL fan-in / EWMA) — needs millions of accounts for a base rate; nothing to fan in at N-operators.
- **Graduated challenge ladder** (tarpit → CAPTCHA/PoW → step-up) — machinery for a public-signup population to grade; Hardcount has none.
- **CAPTCHA** (reCAPTCHA/hCaptcha/Turnstile) — outbound third-party calls break the air-gap constraint.
- **Risk-based/adaptive auth, device fingerprinting, impossible-travel, trusted-device remember-me** — need telemetry volume + a fraud model a known-operator set never produces.
- **SMS or email OTP as an MFA factor** — SIM-swap-weak / paid gateway / SMTP-optional and re-secures the account via the reset channel (circular).
- **Full 850M-hash HIBP corpus + login-time recheck**, and **runtime HIBP API as the default** — ~1 GB / maintenance burden that stops paying off once MFA is enforced; outbound HTTPS breaks air-gap.
- **IP-prefix bucketing on the throttle** — consumer-scale botnet defense for pressure that doesn't exist (Phase-3 conditional at most).
- **Edge-first bcrypt-DoS appliance / WAF tier** — incoherent with a single-binary self-host model (no shared edge to place it at).
- **Redis as a hard dependency** for throttling/lockout — self-host stays single-binary + Postgres. *(Production has required Redis to start since 2026-08-30; the sign-in limiter does not need it. See the [amendment](#amendment-2026-10-18-the-sign-in-limiter-without-redis).)*
- **Dedicated MFA-secret KMS/HSM/pepper-rotation subsystem** — one env AES-GCM key is enough for secret-at-rest.
- **SaaS auth vendor** (Auth0/WorkOS/Clerk/Cognito/Duo/Stytch) — ADR-014 hard constraint.

## Open decisions (to settle at Phase 1)

- **`HARDCOUNT_SECRET_ENCRYPTION_KEY` lifecycle:** document a backup + rotate-with-reencrypt runbook, and make a missing/changed key **degrade per-login-gracefully** (block MFA users, keep non-MFA login and the billing engine up) rather than boot-crash. A real mass-brick path if unspecified.
- **`require_mfa` default:** recommended default-ON for new orgs (enroll nag), default-OFF only for the first bootstrapping operator. Confirm acceptable vs. opt-in.
- **Clock drift:** air-gapped boxes drift without NTP; ±1 step is thin. Document a clock-sync requirement + a "server clock may be off" diagnostic rather than widening skew (which enlarges the brute-force window).
- **Breach-corpus shape/size:** embedded exact-match top-N (recommended) vs bloom filter; confirm N.
- **The Bearer `hc_` API-key surface is owned-but-separate** — it's the credential that actually moves money, and MFA protects only the *dashboard* door. Name it explicitly (rotation/scoping/leak-response) so a security review isn't surprised.

## Relationship to ADR-094

This ADR **refines** ADR-094's deferred plan: **MFA + breached-password move from "deferred" to Phase 1 "next";** the consumer-scale items (ladder, HLL/EWMA, CAPTCHA, risk-based, edge tier) are reclassified **never** for our shape; the throttle is **simplified to plain `(IP × account)`** (prefix bucketing → Phase-3 conditional). ADR-094 remains the record of the brute-force-throttle reasoning; ADR-095 is the record of the *whole* login-security posture and the MFA design.

## Amendment 2026-10-18: the session IP was not fixed

The process caveat above says the panel's `ClientIP` finding was "Already fixed on `main`". It was not, and the panel was right. `middleware.TrustedRealIP` rewrites `r.RemoteAddr` and leaves the headers as they came. `session.ClientIP` read the raw `X-Forwarded-For` header itself and kept its left-most entry, which the client writes. It did so from 2026-04-29, when sessions first stored an IP. `TrustedRealIP` came later (#112, 2026-06-01) and never changed it. Login and invite accept stored that value in `dashboard_sessions.ip`.

The rate limiter and the audit log were already safe when this ADR was written. Both read `r.RemoteAddr` after `TrustedRealIP` has run; the audit log has done so since #226 (2026-06-12). The session IP is a record only. Nothing reads it, and a session is not bound to it.

Fixed in #1203. `session.ClientIP` is deleted. Login and invite accept now store `audit.ExtractClientIP(r)`, the address the audit row records, without the port. Found by the build-vs-library audit of 2026-10-17.

## Amendment 2026-10-18: the breached-password list shipped

Phase 0(a) is done (#1222). `ValidatePassword` no longer uses the 10-entry `commonPasswords` stub. It checks an embedded list, `internal/user/breachedpw/passwords.txt`, whenever a password is set: bootstrap (the CLI and `POST /v1/bootstrap`), reset confirm and invite accept. Login does not check it, as decided above. The refusal text is unchanged: "is one of the most common passwords. Pick a different one".

Where it differs from the design above, and why:

- **Source.** `ignis-1M.txt` from `ignis-sec/Pwdb-Public`, MIT licence: the top million passwords by count in about a billion leaked credentials. The package comment pins its commit and SHA-256, and the licence sits next to the list.
- **Only entries a user could choose.** `ValidatePassword` refuses anything shorter than 12 bytes before it looks at the list, so the list keeps only entries of 12 bytes or more: 29,983 of the million. At that size an exact list costs less than tuning a bloom filter, which settles the "Breach-corpus shape/size" open decision.
- **Any letter case.** Entries are stored in lower case and the password is lower-cased before the lookup, as the stub did. `PASSWORD1234` is refused because `password1234` is listed. This refuses more than an exact match would, never less.
- **The stub's entries stay.** Its entries of 12 bytes or more are added, so `admin12345678`, which the source lacks, is still refused.
- **Cost.** The list is 427,514 bytes. The `hardcount` binary grew by 430,192 bytes, from 56.07 MB to 56.50 MB (darwin/arm64). The first password set allocates a slice of about 480 KB, and a lookup is a binary search.

To refresh the list, download a newer source and rebuild in a release with `go run ./internal/user/breachedpw/gen`; it is never fetched at runtime.

## Amendment 2026-10-18: two library facts

- **`pquerna/otp` is Apache-2.0, not MIT** (the MFA "Method" bullet). Apache-2.0 allows vendoring too, so the choice stands. Pin v1.5.0 or later. v1.5.0 (2025-05-16) fixes key generation: a short read from the random source could leave part of a generated secret not random ([pquerna/otp#100](https://github.com/pquerna/otp/pull/100)).
- **`zitadel/saml` serves the identity-provider side** (Phase 2). Its README calls it "a server implementation" of SAML, and its feature table covers only the identity provider. Hardcount would be the service provider, which checks the assertion the tenant's identity provider signs. [ADR-014's amendment](014-sso-direction-embedded-oidc-saml.md#amendment-2026-10-18-the-saml-library-serves-the-other-side) withdraws it; `zitadel/oidc` stands.

Found by the build-vs-library audit of 2026-10-17.

## Amendment 2026-10-18: the session cookie is always Secure in production

Phase 0(b) is done (#1226). In `staging` and `production` the session cookie is `Secure` on every response that sets it (sign-in and invite accept) or clears it (logout), whatever page the browser is on. In `local` it never is. An unrecognised `APP_ENV`, such as `dev`, still gets no `Secure`, and a near miss of `production`, such as `prod`, still stops start-up.

What changed. Since #1045 (2026-10-14) the cookie dropped `Secure` when the browser's `Origin` or `Referer` was plain http at a loopback address. The Compose quickstart ran in production mode at `http://localhost`, and Safari does not keep a `Secure` cookie over plain HTTP, even at localhost. That exception is removed. The quickstart now writes `APP_ENV=local` into its `.env`, so Safari still signs in there.

How "plain HTTP is dev-only" holds. The browser enforces it: it does not keep a `Secure` cookie at a plain-HTTP address. Chrome and Firefox treat `http://localhost` as secure and keep it there, which covers an SSH tunnel to the server; Safari does not. Hardcount cannot see the browser's scheme when it starts, so it checks the addresses it is given. In staging and production, each of `DASHBOARD_BASE_URL`, `CUSTOMER_PORTAL_URL`, `HOSTED_INVOICE_BASE_URL`, `PAYMENT_UPDATE_URL`, `PAYMENT_UPDATE_RETURN_URL` and `HARDCOUNT_API_BASE_URL` that starts with `http://` logs a start-up warning naming it. It warns rather than refuses: the cookie rule already keeps sign-in off plain HTTP, and a refusal would stop billing on an upgrade over a setting that may only feed email links.

## Amendment 2026-10-18: MFA is no longer a go-live gate

On 2026-10-18 the owner, Sagar, was asked whether to build MFA now or let partners go live without it. His decision, in his words: "go for pragmatic approaches but still people can use hardcount in production with ease..".

What changes:

- **MFA no longer gates go-live.** The 2026-07-18 rule that no first external or production deployment goes live without Phase 1 is withdrawn.
- **MFA is built when a trigger fires:** an operator or a partner asks for two-factor sign-in, or a customer's security review requires it. This replaces the Phase 1 trigger in the roadmap above. The design above stays the design of record: when MFA is built, it is built in its safe-complete form.
- **Before go-live, Hardcount ships what protects sign-in with no setup:**
  - the breached-password check (Phase 0(a), shipped in #1222);
  - TLS with a `Secure` session cookie in production (Phase 0(b), shipped in #1226);
  - the `(IP × account)` login throttle, as designed in the throttle section above.
- **No VPN or SSO requirement.** Production use must stay easy, so Hardcount requires neither. A team that wants two-factor sign-in can put the dashboard behind its own SSO or VPN. [Who can sign in to the dashboard](../production-one-vm.md#who-can-sign-in-to-the-dashboard) says which path to put behind it, and which paths must stay reachable from outside.

**Why the throttle now ships on its own.** The 2026-07-18 amendment shipped the throttle and MFA as one unit, because each alone is half a fix. That is still true of what each covers, but it no longer decides when each ships:

- The throttle caps distributed guessing against one account, so rotating addresses no longer buy unlimited guesses. It needs no setup from the operator and nothing from team members, so it ships before go-live and production stays easy.
- MFA covers what the throttle cannot: a correct password that was stolen or reused. It asks every member to enroll an authenticator app. Until MFA is built, a stolen password is covered only for a team that puts the dashboard behind its own SSO or VPN.

**What stays open.** By default, a stolen or phished password signs in. With no RBAC (ADR-081), one member's password opens the whole account. This decision accepts that gap until a trigger fires.

## Amendment 2026-10-18: the sign-in limiter without Redis

The "Do NOT build" list above rules out Redis as a hard dependency for throttling. Production already has one. Since #863 (2026-08-30), a production copy refuses to start without a reachable Redis (`internal/config/config.go`, `cmd/hardcount/main.go`), because the general and hosted-invoice limiters refuse every request without it. Sign-in was the other way round: its per-address limiter let every request through while Redis was down, so an outage made password guessing unlimited.

Fixed in #1255. The per-address limiter on `/v1/auth` now behaves like this:

| Redis | What the sign-in limiter does |
|---|---|
| Configured and answering | Counts in Redis, shared by every copy: 100 requests a minute per address by default (`HARDCOUNT_RATE_LIMIT_GENERAL_PER_MIN`). Unchanged. |
| Configured, but a call fails | Counts that request in the process, with the same limit. Each copy counts on its own, so with N copies one address gets up to N times the limit until Redis answers again. Each such request logs `rate_limiter: redis error, counting in this process`. |
| Not configured (outside production only) | Counts in the process, as in the row above. Before, it let every request through. |

The in-process count is a token bucket from `golang.org/x/time/rate` with the Redis limit's rate and burst, so it allows the same requests as the Redis count, per copy. The process drops an address's bucket once it has refilled, so memory holds only recent addresses.

**Why two counts are acceptable here.** ADR-094 removed a lockout whose count was split between Redis and memory: during a Redis flap the split loosened a 5-attempt lock to about twice that. The sign-in limiter differs in three ways:

- The alternative is no limit at all while Redis is down. The split loosens the limit by a known factor: the number of copies, or one more while Redis answers only some calls.
- It is keyed on the address, never on an account, so nobody can use it to lock an operator out.
- It stores no email.

**What stays as it was.**

- In production, the general and hosted-invoice limiters still answer 429 to every request while Redis is down, and the ingest limiter still lets every request through.
- Production still refuses to start without a reachable Redis.
- The `(IP × account)` throttle designed above keeps its count in Postgres when it is built, so it will not depend on Redis either.

## Amendment 2026-10-20: the client address comes from chi

`TrustedRealIP`, named in the Context and Decision above, is replaced by chi's `ClientIPFromXFF` (or `ClientIPFromRemoteAddr` when `TRUST_PROXY` is unset or `none`), wrapped as `middleware.TrustedClientIP`. chi is pinned at v5.5.0. Two things change:

- `X-Forwarded-For` is read only when the TCP peer is a `TRUST_PROXY` address, across every header line, right to left past trusted hops. An entry that is not a bare IP stops the walk, and the address is then the proxy's.
- `X-Real-IP` is not read.

`r.RemoteAddr` stays the TCP peer. Every reader, including the rate-limit key, audit and session rows, the access log and trace spans, takes the address from the request's record (`request.Of(ctx).ClientIP()`), which falls back to the TCP peer when chi resolved none.

## Amendment 2026-10-31: sign-in gets its own limit; the general limit is 1,000 a minute

Sign-in and first setup keep 100 requests a minute per address, on a setting of their own. The general API and dashboard limit goes from 100 to 1,000 requests a minute.

**Why.** Until now the sign-in limiter used the general limit, `HARDCOUNT_RATE_LIMIT_GENERAL_PER_MIN`, 100 a minute by default. That number was too small for the dashboard. One dashboard page sends about 10 requests (settings, overview, plans, customers and others). Every operator of an account shares one bucket per mode (test or live). So one operator browsing at a normal pace was refused with 429 after about 10 pages a minute, and the pages stayed on their loading placeholders. Development did not show it: without Redis, outside production, the general limiter lets every request through.

**What changed.**

| Surface | Counted per | Limit | Setting |
|---|---|---|---|
| API and dashboard (`/v1`, exports, the event stream) | API key, or account and mode for a dashboard session | 1,000 a minute (was 100) | `HARDCOUNT_RATE_LIMIT_GENERAL_PER_MIN` |
| Sign-in, password reset, invites (`/v1/auth`) and `POST /v1/bootstrap` | client address | 100 a minute (unchanged) | `HARDCOUNT_RATE_LIMIT_AUTH_PER_MIN` (new) |

**Why 1,000 a minute.** It is about 16 requests a second. Stripe documents a global limit of 100 requests a second per account in live mode and 25 a second in a sandbox ([Stripe rate limits](https://docs.stripe.com/rate-limits), read 2026-10-31). 1,000 a minute stays under even Stripe's sandbox limit, because a self-hosted install often runs on one small Postgres. It is still room for about 100 dashboard pages a minute per account and mode, which several operators browsing together do not reach. An integration counts on its own API key, so it does not take from the dashboard.

**Why sign-in keeps 100 and its own setting.** The per-address limiter is the outer layer of password-guessing protection; the per-account throttle above is the inner one. Raising the general limit must not loosen it, so it reads its own setting. Its behavior without Redis is unchanged: it counts in the process and never refuses everything.

**Shared buckets.** Sign-in and bootstrap count in one Redis namespace, `auth`, with the same rate. So one address spends one allowance across both, as before, when both used `general`. They could not stay in `general`. That namespace now holds a different rate, and two rates on one GCRA key (the algorithm the Redis limiter uses) corrupt each other's state. While Redis is down in production, bootstrap answers 429 like the general limiter and sign-in counts in the process, as before.

**Retry-After now gives the real wait.** A refused request's `Retry-After` said when the whole bucket would be full again: 61 seconds at any per-minute limit. It now says when the next request will pass, rounded up to a whole second: 1 second at 1,000 a minute, 12 seconds at 5 a minute. The dashboard waits for it before it loads a refused page again.

## Amendment 2026-12-27: one limit before sign-in, in memory

This replaces the amendments "the sign-in limiter without Redis" (2026-10-18) and "sign-in gets its own limit" (2026-10-31). Hardcount no longer uses Redis.

- **One limit covers everything reached without signing in:** `/v1/auth`, `POST /v1/bootstrap` and `/v1/public`. They share one count for each client address, 200 requests a minute, with no setting (`internal/api/middleware/address_limit.go`). Sign-in had 100 a minute and the public pages 60.
- **Why 200.** About 50 people behind one office address can each sign in, or open and pay an invoice (about four requests), in the same minute.
- **Password guessing on one account is no easier.** The per-account throttle (ADR-094) caps it in Postgres, for all copies together, and it did not change. The address limit slows one address that tries many accounts, and each try costs it a bcrypt check.
- **Each copy counts on its own,** so N copies allow one address N times the limit.
- **Calls with an API key or a session have no limit.**
