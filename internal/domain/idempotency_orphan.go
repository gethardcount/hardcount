package domain

import "time"

// IdempotencyOrphanAfter is how old an Idempotency-Key with no stored answer
// must be before a retry is told the first request's outcome is unknown
// (409 conflict_idempotency_unresolved).
//
// It is above what a guarded request can take, with the runs it waits for and
// its records (TestRequestLimit_EndsBeforeTheOrphanAge, in api/middleware).
const IdempotencyOrphanAfter = 15 * time.Minute
