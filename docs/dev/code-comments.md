# Code comments

How to write a comment in Go, TypeScript, shell scripts, Makefiles, Dockerfiles and CI YAML.

A comment has two readers. A newcomer understands it on first read, without opening another file. A maintainer finds the rules and traps a change could break.

**The newcomer is the test.** A newcomer knows the language, SQL, Postgres and Stripe, and has never opened this repository. They do not know its internal names, its decision records (ADRs, `docs/adr/`) or its history. When a comment cannot serve both readers as written, keep the maintainer's rule and say it in words the newcomer knows.

The [writing rules](writing-style.md#the-rules) apply too, above all: no history, no capitals for emphasis. Only review checks this page, with [the check](#the-check) below. Older comments do not all follow it.

## The rules

1. **Open with what the code does, then say why.** The first words say what the lines below do or decide, in plain words: "Refuse a key Postgres can't store". Then the reason: the rule the code keeps or the trap it avoids. Leave out what the line already says (`i++ // add one`).
2. **Write it to be read once.** Short sentences, one idea each. Several cases are a list, one line per case, in the order the code handles them. Name the thing itself, such as the function, the number or the type, not a phrase the reader has to decode ("the reserve", "counted the same way"). Where the codebase's own word is the only name the thing has ("the sweep"), say what it is in a few plain words the first time the comment uses it ("the sweep, the job that clears ended holds").
3. **A long comment means the code needs work.** If a fallback, a workaround or a second path takes many lines to explain, remove the second path or fix the cause, and most of the comment goes too.
4. **Keep it short, as a senior engineer would write it.** Say what the code does and why in the fewest lines that still say it, and do not narrate how the code runs. Most comments are one to three lines, wrapped at about 80 columns. A doc comment over about 15 lines, or a comment inside a function over about 8, needs a reason. Design discussion, rejected options and plans go in a decision record (an ADR, `docs/adr/`). Short never drops a rule or a trap the maintainer needs. When a comment cannot be both short and complete, keep the rule and [say it in fewer words](writing-style.md#shorter-with-nothing-lost).
5. **A guard with several checks says what each one stops.** A guard is a database write that happens only if several conditions hold, such as an `UPDATE` with conditions in its `WHERE`. A function that refuses an action unless several conditions hold is one too. Give each check one line, in the order the code tests them: the check, then what would go wrong without it. Then name the checks that prevent the harm the guard exists for. If you cannot say what a check stops, it may not be needed: raise it in review. This list is a reason for a longer comment (rule 4).
6. **A doc comment tells the caller what they must know:** what the function returns or does, its preconditions, its errors, whether it uses the caller's transaction and whether concurrent calls are safe. Every exported name and package has one, in [Go Doc Comments](https://go.dev/doc/comment) form.
7. **In TypeScript,** an exported function, hook or component gets a `/** */` comment ([TSDoc](https://tsdoc.org)) when its name and types do not say enough.
8. **State rules, not counts or call sites.** "Every service guard calls this" stays true. "The seven call sites" is wrong once an eighth is added.
9. **A wrong comment is a bug.** Change the comment with the code: update or delete it in the same commit.
10. **Leave tool markers as they are:** `//go:` directives, `eslint-disable`, `@ts-expect-error`, `# shellcheck` and `//nolint`.

To reword or fix existing comments, see [Changing existing text](writing-style.md#changing-existing-text).

## The check

Before a comment merges, its author reads it once with only the comment and the code below it in view, and the rest of the file hidden. The reviewer does the same.

That read catches most problems and misses one kind. The author and a reviewer who knows the code already know the file's words, so they do not see which ones a newcomer lacks. So a comment over three lines also gets a reader who has not opened the file. That is a colleague from another part of the code, or an AI session started for this read and given only the comment and its code.

Rewrite the comment if any of these readers:

- read a sentence twice;
- had to open another file, or scroll, to know what a word refers to;
- met a word the file made up ("the owner", "the reservation") where the thing itself could be named ("the request holding the key");
- could not say, after the first line, what the code below does;
- found a line that could go without losing a rule or a trap.

A comment that is correct and still fails this check is not done.

## Examples

History and capitals where the reason belongs (adapted from `cmd/hardcount/main.go`):

```go
// Before
// Every service below is constructed unconditionally by api.NewServer —
// a nil can only mean a broken refactor. Wire unconditionally: the
// scheduler's own tick-time nil-guards are a seam for TEST
// configurations, and hiding a wiring bug behind them would skip a
// money-path worker silently, forever. (Seven dead nil-guards here did
// exactly that in theory until the 2026-08-11 module audit.)

// After
// api.NewServer always builds these services, so wire them without nil
// checks. A nil check here would hide a wiring bug by turning off a
// money-path worker without a word.
```

Correct, but too dense to read once (from `internal/api/middleware/idempotency.go`):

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

The second version opens with what the code does, gives each case its own line, and names the number and the function.

As short as the rule allows (same file):

```go
// Before
// An orphaned reservation never gets an answer, so a retry with the key
// would never learn what its owner did.

// After
// Tell the client the outcome is unknown when the row has been pending
// past idempotencyOrphanAfter: the first request, which holds the key,
// died or could not store its answer. The client checks whether the
// change happened, and retries with a new key only if it did not.
```

The second version opens with what the code does, names the constant, and says "the first request, which holds the key" where the first said "owner". It is two lines longer because it keeps the rule a maintainer needs: the client retries only if the change did not happen. A two-line draft of this comment said the request "died and will never answer" and "retry with a new key". It was shorter, and it was not true of the code.

A guard that does not say what each check stops (the opening lines of a comment in `internal/platform/leader/manager.go`). The statement below it lets one replica take the lease on a role, which is a background loop such as billing that one process at a time may run. A tick is one run of that loop. The statement's `WHERE` has four conditions:

```go
// Before
// sqlAcquire runs once per poll. One row back means this process leads
// the tick, and no row means the role is not due, held, or paused.

// After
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
// Only the second keeps two replicas from leading at once. The other
// three decide when a tick may start.
```

The second version gives each condition a line that says what would go wrong without it, and names the one that keeps two replicas from leading at once.
