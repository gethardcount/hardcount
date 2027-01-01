package audit

import (
	"context"

	"github.com/gethardcount/hardcount/internal/platform/request"
)

// markEmitted tells the AuditCoverage detector that the request has written
// its audit row. Only Log and LogInTx call it, after the insert. internal/arch
// stops other packages from setting the mark (request.MarkAudited), so none
// can claim a row that does not exist. Without a request, as in a job, it does
// nothing.
func markEmitted(ctx context.Context) { request.MarkAudited(ctx) }

// MarkSkip tells the AuditCoverage detector that this request changed nothing,
// so it needs no audit row. Call it for a POST that only reads, such as a
// preview, or when there was nothing to change, such as a sign-out without a
// session. Otherwise the detector would report a missing row. Never call it
// where something was changed.
//
// Every caller must be listed with its reason in markSkipCallers
// (internal/arch/audit_prose_gates_test.go), which fails for a caller that is
// not.
func MarkSkip(ctx context.Context) { request.MarkAudited(ctx) }

// WasHandled reports whether the request wrote an audit row or called
// MarkSkip. Call it only in a request; it panics without one (request.Of).
func WasHandled(ctx context.Context) bool { return request.Of(ctx).Audited() }
