package subscription

import (
	"context"
	"database/sql"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// NewTestService is NewService with stand-ins for the parts wire.go sets: a
// biller that bills nothing, a due biller that closes nothing, an audit
// logger that writes nothing, an account in UTC, and no billing profile. A
// test replaces the ones it is about with the setters.
func NewTestService(store Store, clk clock.Clock) *Service {
	s := NewService(store, clk)
	s.SetBiller(&fakeBiller{})
	s.SetDueBiller(idleDueBiller{})
	s.SetAuditLogger(quietAudit{})
	s.SetSettingsReader(fakeSettings{tz: "UTC"})
	s.SetProfileReader(errProfileReader{err: errs.ErrNotFound})
	return s
}

type idleDueBiller struct{}

func (idleDueBiller) BillDueNow(context.Context, string, string) (int, error) { return 0, nil }

type quietAudit struct{}

func (quietAudit) LogInTx(context.Context, *sql.Tx, audit.Entry) error { return nil }
