# ADR-081: Minimal team invites (no RBAC)

Date: 2026-07-06
Status: Accepted (amended 2026-11-10, amended 2026-11-16, amended 2026-11-17, amended 2026-12-28)
Amends: ADR-011 (which shipped single-user auth and deferred invites)
Trigger: DP-readiness cut-reinstatement #2 ("Single dashboard seat" in the
DP-readiness register, maintained in the internal `velox-ops` repo) — a
self-hosted pilot puts the installing platform
engineer, the billing operator, and finance on one shared password within
30 days, and the append-only audit log becomes attribution-blind with one
user, undercutting a feature the README sells.

## Summary

Each person on a team has their own sign-in, so people do not share one password and audit rows name the real person. There is no role-based access control: every member has full access, and the recorded role is not enforced. Since the amendment of 2026-12-28 a person is added on the server, with `hardcount password-link --add EMAIL`, which prints a link that lets them choose a password; the emailed invites this record first decided are gone. Only a signed-in dashboard user can remove a member, because an API key has no person to attribute the act to. Removing a member ends their sessions in that workspace, and nobody can remove themselves. Two members who remove each other at the same instant can leave a workspace with none; the same command adds one back (amendment 2026-12-28). An address signs in to one workspace on a server, so adding a member of another workspace is refused (amendment 2026-11-17). Status: active, amending [ADR-011](011-email-password-auth-and-clean-api-keys.md); roles, MFA and SSO are not built.

## Decision

Ship the smallest thing that kills the shared password; keep RBAC cut.

1. **Invite by email, tokenized accept.** `POST /v1/members/invite` creates
   a `member_invitations` row (migration 0139; the 0035 ancestor belonged
   to the cut Members feature and was dropped in 0068) and sends an accept
   link through the transactional email outbox. Token discipline mirrors
   password reset: 32 random bytes, only sha256 stored, single-use via CAS
   on `accepted_at`, 7-day TTL (invites mint a NEW account for a colleague
   possibly on PTO; reset is 1h because it targets an existing one). One
   PENDING invite per (tenant, email), enforced by a partial-unique index.

2. **No RBAC — role recorded, not enforced.** Every member's session gets
   the full owner permission set (`auth.KeyTypeSession`, unchanged).
   Invited users are recorded as `role='member'` (user_tenants CHECK
   expanded owner→owner/admin/member in 0139) so the future role split has
   honest data, but nothing reads the role today and the UI says so.

3. **Membership endpoints are dashboard-session-only** (`auth.RequireSession`).
   Inviting and removing humans is a human act; API keys carry no user
   identity to attribute it to, and the audit trail needs a person. The
   inviter must still be a member when the invitation is saved (amendment
   2026-11-16).

4. **Accept is trust-tiered.** A NEW account sets its password during
   accept and gets a session minted (same trust as a completed password
   reset). An EXISTING account is attached but NOT logged in — possession
   of an inbox must not open an already-privileged account; they sign in
   with their own password.

5. **Removal revokes sessions.** Sessions pin (user, tenant), so deleting
   the membership row alone leaves live sessions working until expiry;
   `RemoveMember` calls `sessions.RevokeAllForUser`. Guards: no
   self-removal (lockout footgun), never the last member (unrecoverable
   workspace without psql).

6. **No enumeration oracles.** Invalid, expired, revoked, and consumed
   tokens all collapse into one generic 422. The accept endpoints ride the
   `/v1/auth` rate-limit block so token guessing is throttled like
   credential stuffing.

7. **Email failure is loud.** If the outbox enqueue fails, the invitation
   row is revoked before the error returns — a pending row with no email
   is a dead end that also blocks re-invites via the partial-unique index.
   Invites refuse to mint at all when `DASHBOARD_BASE_URL` is unset
   (accept links are never derived from request headers — same
   host-header-poisoning posture as password reset).

## Still cut (unchanged)

Role enforcement, per-role permission maps, invitation resend (revoke +
re-invite covers it), 2FA, SSO (ADR-014 direction stands). The permission
map swap-over point is documented at `internal/auth/permission.go`.

## Consequences

- Two humans on one tenant no longer share a credential; audit rows carry
  real per-person actors (`member.invited`, `member.joined`,
  `member.removed`, `member.invite_revoked`).
- When RBAC lands, users recorded as `member` will visibly LOSE access
  they implicitly had — the UI copy ("every member has full access — 
  per-role permissions are coming later") pre-frames that.
- v1's "each user belongs to exactly one tenant" login assumption
  (user/handler.go picks `tenants[0]`) now has a real multi-tenant case:
  an existing user accepting an invite to a second workspace. 0139 adds
  `user_tenants.created_at` and TenantsForUser orders by it, so login
  deterministically lands on the FIRST-joined workspace; a tenant
  switcher is future work and will ride the session's TenantID (already
  per-session, not per-user). On a single-tenant install — the pilot
  shape — the only existing-user accept is a removed member re-invited,
  which round-trips cleanly.

## Amendment 2026-11-10: each membership change is one transaction

Three membership writes were split across transactions, so a race or a
crash between the parts could leave a half-done state. Each is now one
transaction.

- **Removal (decision 5).** The last-member check counted members in one
  transaction and deleted in another. Two members removing each other at
  once both saw two members, and the account was left with none. Now
  `PostgresStore.RemoveMember` takes a per-tenant advisory lock
  (`user_tenants:<tenant>`, held to commit) and deletes with the count in
  the `DELETE` itself. The second removal waits, sees one member, and gets
  the same "cannot remove the last member" refusal. Session revocation is
  unchanged.
- **Accept (decision 1).** The accept used up the invitation in one
  transaction, then created the account and the membership in two more. A
  failure in between burned the token, and could leave an account in no
  workspace. Now the claim on `accepted_at`, the account and the
  membership commit together. A failed accept writes nothing, so the
  invitee can use the link again. The password is still checked, and now
  hashed, before the claim.
- **Invite email (decision 7).** The email was queued after the
  invitation committed, and a failed queue revoked the invitation. A crash
  in between left a pending invitation whose link was never sent. Now the
  `email_outbox` row is written on the invitation's transaction, which
  runs under `TxTenant` so the row gets the mode. A failed queue writes no
  invitation, and the revoke is gone.

## Amendment 2026-11-16: removal ends sessions in that workspace only

Removing a member ends their sessions in that workspace only, revokes the
invitations they sent that were not yet accepted, and writes its audit row,
in one transaction ([#1810](https://github.com/gethardcount/hardcount/pull/1810)).
`RevokeAllForUser` no longer exists.

## Amendment 2026-11-16: an invite replaces an expired invitation

A new invitation to an address whose invitation expired revokes the expired
one in the same transaction, so an expired invitation no longer blocks the
address. The invite's and the revoke's audit rows are written in the
transaction that makes the change
([#1817](https://github.com/gethardcount/hardcount/pull/1817)).

## Amendment 2026-11-16: the accept is one transaction; only a member can invite

The accept writes a new account's session and the `member.joined` audit row
in the transaction that claims the invitation, so a failure leaves the
invitation usable and no session behind. The invite reads the inviter's
membership row `FOR KEY SHARE` in its transaction, so an invite and the
removal of its sender cannot both commit with the invitation still open
([#1821](https://github.com/gethardcount/hardcount/pull/1821)).

## Amendment 2026-11-17: only a member can revoke an invitation or remove a member

`RevokeInvitation` and `RemoveMember` read the caller's membership row
`FOR KEY SHARE` in their transaction, as the invite does, and answer `403`
when it is gone. A removal's caller is a member and not the one removed, so
one member always stays. That replaces the member count in the `DELETE` and
the "cannot remove the last member" refusal of the 2026-11-10 amendment. Of
two members removing each other at once, the second waits for the first and
gets the `403` ([#1834](https://github.com/gethardcount/hardcount/pull/1834)).

## Amendment 2026-11-17: an address signs in to one workspace

An address signs in to one workspace on a server. Accepting an invitation is
refused, with `409` `member_elsewhere`, while the invited account is a member
of another workspace, and the accept page says so. Sign-in opens the
first-joined workspace and the dashboard has no workspace switcher, so a
second membership could not be reached.

The rule is enforced where the invited person opens the link, not where the
invitation is sent. An invitation to such an address is created and answered
like any other, so a member cannot learn from the invite's answer that an
address has an account in another workspace. The person who opens the link
owns the mailbox, and the accept page already tells them whether the address
has an account. The accept locks the user's row (`FOR UPDATE`, as sign-in
does) before it looks for a membership in another workspace, so two accepts
of one account into two workspaces at once end with one membership.

The "first-joined workspace" consequence above no longer arises from an
accept. An account that already holds two memberships keeps both and signs in
to the first-joined one
([#1839](https://github.com/gethardcount/hardcount/pull/1839)).

## Amendment 2026-12-28: a person is added on the server, not by an emailed invite

The emailed invite is removed: sending, revoking, previewing and accepting one, its email, and its page. A team adds a person a few times a year, and the invite needed working email, a second kind of token, four routes and a page to do it. `hardcount password-link --add EMAIL` does it on the server, with no email set up.

- One transaction adds the account or the membership, the reset token and both audit rows: `member.joined` with `via: command`, and `password_reset_requested`.
- The role is `member`, as an accepted invite gave.
- Until the person uses the link, their password is a random one nobody knows. That holds for a person removed earlier too, so the password from before the removal does not work again.
- Someone who is a member already is not changed: the command only prints a link.
- A member of another workspace is refused. With several workspaces on the server, the command asks for `--workspace ID`.

A removal takes no lock before its checks. The `FOR KEY SHARE` lock on the caller's membership ordered a removal against that member's invites. The advisory lock ordered two removals in one workspace, for two members who remove each other at the same instant. Without it, both can succeed and leave the workspace with no member. No one can then sign in to it, and `hardcount password-link --add EMAIL` adds a person back.

The `member_invitations` table and its rows stay, and nothing writes them. The audit log reads an old invite's address from there.
