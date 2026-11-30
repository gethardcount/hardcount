package domain

import "time"

// IdempotencyOrphanAfter is how old an Idempotency-Key with no stored answer
// must be before a retry is told the first request's outcome is unknown
// (409 conflict_idempotency_unresolved).
//
// It is above every run of a guarded request that has a deadline. The tests
// named TestBudgets_EndBeforeTheIdempotencyOrphanAge, in the creditnote and
// invoice packages, add up the longest runs and fail if one reaches it.
//
// Some steps after a commit have no deadline: a void's, a write-off's, a
// finalize's collect, a cancel's final invoice and a card settle. Nothing
// here caps those.
const IdempotencyOrphanAfter = 15 * time.Minute
