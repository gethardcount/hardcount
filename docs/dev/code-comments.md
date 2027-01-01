# Code comments

How to write a comment in Go, TypeScript, shell scripts, Makefiles, Dockerfiles and CI YAML.

**A newcomer understands a comment on the first read, with only the code below it in view.** A newcomer knows the language, SQL, Postgres and Stripe, and has never opened this repository. A maintainer still finds every rule and trap that a change could break. When the two pull apart, keep the rule and say it in words the newcomer knows.

The [writing rules](writing-style.md#the-rules) apply too. Only review checks this page, with [the check](#the-check).

## The rules

1. **Try the code first.** A better name or a smaller step often makes the comment unnecessary. If a workaround or a second path takes many lines to explain, remove it or fix its cause.
2. **Open with what the code below does or decides, then say why:** the rule it keeps or the trap it avoids. Leave out what the line already says (`i++ // add one`).
3. **One idea per sentence, in plain words.** Name the thing itself, such as the function, the number or the column, not a nickname for it ("the reserve", "the card leg"). Several cases are a list, one line per case, in the order the code handles them.
4. **Keep it short, as a senior engineer would write it.** Most comments are one to three lines. A doc comment over about 15 lines, or a comment inside a function over about 8, needs a reason, such as a list of cases. Short never drops a rule or a trap.
5. **Describe today.** Leave out history, dates, PR and issue numbers, and the options you rejected. A design's reasons are in its decision record (an ADR, `docs/adr/`). Name it at the end, as in "(ADR-137)", when a reader may want it. The comment makes sense without it.
6. **Explain a rule once, where the code keeps it.** Other places name that function. An interface's method says what a caller must know. The method that implements it adds only what its own code needs, such as why a query takes a lock.
7. **A guard says what each of its checks stops.** A guard is a write with several conditions in its `WHERE`, or a function that refuses unless several conditions hold. Give each check one line, in the order the code tests them: what would go wrong without it. If you cannot say, the check may not be needed: raise it in review.
8. **A doc comment tells the caller what the name and types do not:** what must be true before the call, its errors, whether it runs in the caller's transaction, and whether concurrent calls are safe. Every package has one, and so does an exported name with something to tell. In Go it starts with the name ([Go Doc Comments](https://go.dev/doc/comment)). In TypeScript it is a `/** */` comment ([TSDoc](https://tsdoc.org)).
9. **State rules, not counts or places.** "Every writer calls this" stays true. "The seven writers call this" is wrong once there is an eighth.
10. **A wrong comment is a bug.** Change or delete the comment in the commit that changes the code.
11. **Leave tool markers as they are:** `//go:` directives, `eslint-disable`, `@ts-expect-error`, `# shellcheck` and `//nolint`.

To reword existing comments, see [Changing existing text](writing-style.md#changing-existing-text).

## The check

The author, and then the reviewer, reads the comment once with only the code below it in view. Both already know the file's own words, so they miss the ones a newcomer lacks. That is why a comment over three lines also gets a reader who has not opened the file: a colleague, or an AI session given only the comment and its code.

Rewrite the comment if any of them:

- read a sentence twice;
- had to open another file, or scroll, to know what a word refers to;
- met a word the file made up where the thing itself could be named;
- could not say, after the first line, what the code below does;
- found a line that could go without losing a rule or a trap.

## Examples

**Several ideas in a sentence, and made-up words** (from `internal/credit/service.go`):

```go
// Before
// GrantCommitForInvoiceTx appends the commit grant on the CALLER's tx, in the
// funding invoice's currency (ADR-129), expiring at expiresAt (nil: never).
// A top-up's payment runs it inside the settle transaction, so the grant
// commits or rolls back with the payment (ADR-078 D2).
//
// It checks nothing: every input comes from the funding invoice and its
// commit line, which buildLineItem and the line's CHECK validated when the
// invoice was created, and expiresAt lies after the payment. A payment that
// arrives must always be recorded with its grant, so nothing here refuses one.
// The store still refuses an empty currency, and the fund-once partial unique
// index (migration 0136) aborts the tx on a second grant for one invoice —
// never caught here: the tx is poisoned, and the whole payment rolls back. Flat
// args so the invoice store's consumer-side CommitFunder interface is
// satisfied directly (zero cross-domain imports).

// After
// GrantCommitForInvoiceTx adds the credit a paid top-up bought, in the
// transaction that records the payment, so neither is saved without the
// other. The credit never expires when expiresAt is nil.
//
// It does not check its inputs: they were checked when the invoice was made,
// and a payment that arrived must be recorded. A second grant for the same
// invoice breaks a unique index, which rolls the payment back.
```

**Cases packed into one sentence** (from `internal/api/middleware/idempotency.go`):

```go
// Before
// A key the reserve cannot store would get the 503 on every retry: one
// longer than an event's idempotency_key may be, counted the same way, or
// one that isn't UTF-8 (net/http accepts any byte from 0x80 up in a
// header), which Postgres text refuses.

// After
// Refuse a key Postgres can't store; otherwise reserveKey fails and the
// client gets a 503 "retry" that fails the same way every time:
//   - over 255 characters (the cap on a usage event's idempotency_key);
//   - not valid UTF-8 (Go accepts raw bytes in a header; Postgres text doesn't).
```

**A guard that says what each check stops** (from `internal/platform/leader/manager.go`, where one copy of the server takes the lease on a background job for one run of it, a tick):

```go
// sqlAcquire runs once per poll and takes the role's lease for one tick.
// One row back means this process leads the tick. It takes the lease
// only if all four hold:
//   - the role is not paused: a role stopped with leader_pause() starts
//     no tick;
//   - no lease is live: otherwise two replicas would lead at once;
//   - the last completed tick ended at least one interval ago: otherwise
//     a tick would start at every poll;
//   - not_before has passed: otherwise a tick whose heartbeat timed out,
//     or that panicked, would run again at once.
```
