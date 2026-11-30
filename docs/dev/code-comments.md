# Code comments

How to write a comment in Go, TypeScript, shell scripts, Makefiles, Dockerfiles and CI YAML.

A comment has two readers. A developer new to the code understands it on first read, without opening another file. A maintainer finds the rules and traps a change could break.

The [writing rules](writing-style.md#the-rules) apply too, above all: no history, no capitals for emphasis. Only review checks this page, with [the check](#the-check) below. Older comments do not all follow it.

## The rules

1. **Open with what the code does, then say why.** The first words say what the lines below do or decide, in plain words: "Refuse a key Postgres can't store". Then the reason: the rule the code keeps or the trap it avoids. Leave out what the line already says (`i++ // add one`).
2. **Write it to be read once.** Short sentences, one idea each. Several cases are a list, one line per case, in the order the code handles them. Name the thing itself, such as the function, the number or the type, not a phrase the reader has to decode ("the reserve", "counted the same way").
3. **A long comment means the code needs work.** If a guard, fallback or workaround takes many lines to explain, remove the second path or fix the cause, and most of the comment goes too.
4. **Keep it short.** Most comments are one to three lines, wrapped at about 80 columns. A doc comment over about 15 lines, or a comment inside a function over about 8, needs a reason. Design discussion, rejected options and plans go in a decision record (an ADR, `docs/adr/`). When you cut, [nothing a maintainer needs is dropped](writing-style.md#shorter-with-nothing-lost).
5. **A doc comment tells the caller what they must know:** what the function returns or does, its preconditions, its errors, whether it uses the caller's transaction and whether concurrent calls are safe. Every exported name and package has one, in [Go Doc Comments](https://go.dev/doc/comment) form.
6. **In TypeScript,** an exported function, hook or component gets a `/** */` comment ([TSDoc](https://tsdoc.org)) when its name and types do not say enough.
7. **State rules, not counts or call sites.** "Every service guard calls this" stays true. "The seven call sites" is wrong once an eighth is added.
8. **A wrong comment is a bug.** Change the comment with the code: update or delete it in the same commit.
9. **Leave tool markers as they are:** `//go:` directives, `eslint-disable`, `@ts-expect-error`, `# shellcheck` and `//nolint`.

To reword or fix existing comments, see [Changing existing text](writing-style.md#changing-existing-text).

## The check

Before a comment merges, its author reads it once as a Go developer who has never opened the file. The reviewer does the same. Rewrite the comment if either of them:

- read a sentence twice;
- had to open another file, or scroll, to know what a word refers to;
- could not say, after the first line, what the code below does.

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
