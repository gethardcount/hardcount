package subscription

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// ADR-101 integration tests: every writer that changes the plan a
// subscription bills writes its billing interval in the same tx, and the
// table's constraints turn writer bugs into loud tx failures. Real Postgres —
// the exclusion constraints and the set_livemode/RLS plumbing ARE the
// subject.

var (
	ivPS = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	ivPE = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
)

type ivRead struct {
	planID   string
	startsAt time.Time
	endsAt   *time.Time
	source   string
}

func readSubIntervals(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, subID string) []ivRead {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT plan_id, starts_at, ends_at, source
		FROM billing_intervals WHERE subscription_id = $1 ORDER BY starts_at, created_at`, subID)
	if err != nil {
		t.Fatalf("read intervals: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ivRead
	for rows.Next() {
		var r ivRead
		if err := rows.Scan(&r.planID, &r.startsAt, &r.endsAt, &r.source); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

func ivPlan(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, code string, cents int64) domain.Plan {
	t.Helper()
	p, err := pricing.NewPostgresStore(db).CreatePlan(ctx, tenantID, domain.Plan{
		Code: code, Name: code, Currency: "USD",
		Status: domain.PlanActive,
	})
	if err != nil {
		t.Fatalf("create plan %s: %v", code, err)
	}
	return p
}

func ivCustomer(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, ext string) string {
	t.Helper()
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: ext, DisplayName: ext,
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	return cust.ID
}

// ivEndEq is the nil-safe ends_at comparison.
func ivEndEq(p *time.Time, want time.Time) bool { return p != nil && p.Equal(want) }

// bivPS/bivPE — ADR-101 fixture stamps for active-sub literals in this
// package's other integration tests (the interval writers refuse an
// active sub with no billing period).
func bivPS(t time.Time) *time.Time { return &t }

func bivPE(t time.Time) *time.Time {
	e := t.AddDate(0, 1, 0)
	return &e
}

func ivActiveSub(t *testing.T, store *PostgresStore, ctx context.Context, tenantID, custID, code, planID string) domain.Subscription {
	t.Helper()
	// Pin the create to the period start, matching the fixture period.
	sub, err := store.Create(clock.WithEffectiveNow(ctx, ivPS), tenantID, domain.Subscription{
		Code: code, DisplayName: code, CustomerID: custID,
		Status:                    domain.SubscriptionActive,
		StartedAt:                 &ivPS,
		CurrentBillingPeriodStart: &ivPS,
		CurrentBillingPeriodEnd:   &ivPE,
		PlanID:                    planID,
	})
	if err != nil {
		t.Fatalf("create sub %s: %v", code, err)
	}
	return sub
}

// A create opens the subscription's one interval, on its plan, at the
// period start.
func TestIntervals_CreateOpensTheInterval(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Create")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_create")
	planA := ivPlan(t, db, ctx, tenantID, "iv-create-a", 1000)
	store := NewPostgresStore(db)

	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-create", planA.ID)

	ivs := readSubIntervals(t, db, ctx, tenantID, sub.ID)
	if len(ivs) != 1 {
		t.Fatalf("want 1 interval, got %d", len(ivs))
	}
	if iv := ivs[0]; !iv.startsAt.Equal(ivPS) || iv.endsAt != nil || iv.source != "create" || iv.planID != planA.ID {
		t.Errorf("unexpected interval %+v, want [ivPS, open) on %s from create", iv, planA.ID)
	}
}

func TestIntervals_CancelSealsTheOpenInterval(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Cancel")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_cxl")
	planA := ivPlan(t, db, ctx, tenantID, "iv-cxl-a", 1000)
	store := NewPostgresStore(db)

	// Immediate mid-period cancel: the open interval seals at the cancel
	// instant.
	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-cxl1", planA.ID)
	at := ivPS.Add(15 * 24 * time.Hour)
	if _, err := cancelNow(clock.WithEffectiveNow(ctx, at), store, tenantID, sub.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if ivs := readSubIntervals(t, db, ctx, tenantID, sub.ID); len(ivs) != 1 || !ivEndEq(ivs[0].endsAt, at) {
		t.Fatalf("immediate cancel must seal the interval at %s: %+v", at, ivs)
	}

	// Cancel firing past the period end caps at the period end.
	sub2 := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-cxl2", planA.ID)
	late := ivPE.Add(48 * time.Hour)
	if _, err := cancelNow(clock.WithEffectiveNow(ctx, late), store, tenantID, sub2.ID); err != nil {
		t.Fatalf("late cancel: %v", err)
	}
	ivs := readSubIntervals(t, db, ctx, tenantID, sub2.ID)
	if len(ivs) != 1 || !ivEndEq(ivs[0].endsAt, ivPE) {
		t.Fatalf("late cancel must cap the seal at period end %s: %+v", ivPE, ivs)
	}

	// A cancel dated before the interval's start zero-widths the interval
	// instead of writing a negative range.
	sub3 := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-cxl3", planA.ID)
	if _, err := cancelNow(clock.WithEffectiveNow(ctx, ivPS.Add(-time.Hour)), store, tenantID, sub3.ID); err != nil {
		t.Fatalf("backdated cancel: %v", err)
	}
	ivs = readSubIntervals(t, db, ctx, tenantID, sub3.ID)
	if len(ivs) != 1 || !ivEndEq(ivs[0].endsAt, ivs[0].startsAt) {
		t.Fatalf("backdated cancel must zero-width the interval: %+v", ivs)
	}
}

// TestIntervals_ConstraintsRejectWriterBugs: the database refuses the rows a
// writer bug would leave, per subscription: two rows of one subscription
// that overlap (billing_intervals_no_overlap), two open rows of one
// subscription (billing_intervals_one_open), and a range that ends before
// it starts (billing_intervals_range_check). Rows of two subscriptions may
// overlap. The bad rows are inserted with raw SQL: no production writer makes
// these shapes, which is the point.
func TestIntervals_ConstraintsRejectWriterBugs(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Constraints")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_con")
	cust2 := ivCustomer(t, db, ctx, tenantID, "cus_iv_con2")
	planA := ivPlan(t, db, ctx, tenantID, "iv-con-a", 1000)
	store := NewPostgresStore(db)
	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-con", planA.ID)
	other := ivActiveSub(t, store, ctx, tenantID, cust2, "sub-iv-con-other", planA.ID)

	insert := func(subID string, start time.Time, end *time.Time) string {
		t.Helper()
		tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer postgres.Rollback(tx)
		_, err = tx.ExecContext(ctx, `INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source)
			VALUES ($1,$2,$3,$4,$5,'test')`, tenantID, subID, planA.ID, start, end)
		if err == nil {
			if err := tx.Commit(); err != nil {
				t.Fatalf("commit: %v", err)
			}
			return ""
		}
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.ConstraintName == "" {
			t.Fatalf("insert: %v, want a constraint violation or success", err)
		}
		return pg.ConstraintName
	}
	at := func(h int) *time.Time { v := ivPS.Add(time.Duration(h) * time.Hour); return &v }

	// A closed row that overlaps the subscription's open row.
	if got := insert(sub.ID, *at(1), at(2)); got != "billing_intervals_no_overlap" {
		t.Errorf("overlapping row of one subscription: refused by %q, want billing_intervals_no_overlap", got)
	}
	// A second open row. Every open row reaches infinity, so a second one
	// overlaps the first unless it is empty: one starting at infinity is the
	// shape only billing_intervals_one_open refuses.
	if got := insertInfinityOpen(t, db, ctx, tenantID, sub.ID, planA.ID); got != "billing_intervals_one_open" {
		t.Errorf("second open row of one subscription: refused by %q, want billing_intervals_one_open", got)
	}
	// Ends before it starts.
	if got := insert(sub.ID, ivPS.Add(-time.Hour), at(-2)); got != "billing_intervals_range_check" {
		t.Errorf("negative range: refused by %q, want billing_intervals_range_check", got)
	}
	// The two subscriptions' open rows cover the same time and both stand:
	// the constraints hold per subscription.
	for _, id := range []string{sub.ID, other.ID} {
		if ivs := readSubIntervals(t, db, ctx, tenantID, id); len(ivs) != 1 || !ivs[0].startsAt.Equal(ivPS) || ivs[0].endsAt != nil {
			t.Errorf("subscription %s: intervals %+v, want its one open row from ivPS", id, ivs)
		}
	}
}

// insertInfinityOpen inserts an open row of subscription subID that starts
// at 'infinity', and returns the constraint that refused it, or "".
func insertInfinityOpen(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, subID, planID string) string {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	_, err = tx.ExecContext(ctx, `INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, source)
		VALUES ($1,$2,$3,'infinity','test')`, tenantID, subID, planID)
	if err == nil {
		return ""
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		t.Fatalf("insert: %v, want a constraint violation", err)
	}
	return pg.ConstraintName
}

// Coverage reads a subscription's rows as one span: from the earliest start
// of a row that is not empty to the latest end of one, open while a row is
// open. A row a cancel or migration 00311 left empty bills nothing, so it
// moves neither end. A subscription with no row has no coverage.
//
// Mutation: drop either filter on empty rows, and the 00311 shape starts at
// 15:00, or the cancel's shape ends on May 10.
func TestIntervals_CoverageIsTheRowsAsOneSpan(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Coverage")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_cov")
	planA := ivPlan(t, db, ctx, tenantID, "iv-cov-a", 1000)
	store := NewPostgresStore(db)
	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-cov", planA.ID)

	at := func(day, hour int) time.Time { return ivPS.AddDate(0, 0, day-1).Add(time.Duration(hour) * time.Hour) }
	type row struct {
		start time.Time
		end   *time.Time
	}
	f := func(t *time.Time) string {
		if t == nil {
			return "open"
		}
		return t.Format("Jan 2 15:04")
	}
	for _, c := range []struct {
		name string
		rows []row
		want string
	}{
		{"one open row", []row{{ivPS, nil}}, "May 1 00:00 to open"},
		{"an empty row before the plan's start", []row{{at(10, 15), bivPS(at(10, 15))}, {at(10, 16), nil}}, "May 10 16:00 to open"},
		{"two rows with a gap", []row{{ivPS, bivPS(at(5, 0))}, {at(10, 0), bivPS(at(20, 0))}}, "May 1 00:00 to May 20 00:00"},
		{"an empty row after the last end", []row{{ivPS, bivPS(at(5, 0))}, {at(10, 0), bivPS(at(10, 0))}}, "May 1 00:00 to May 5 00:00"},
		{"only an empty row", []row{{at(5, 0), bivPS(at(5, 0))}}, "May 5 00:00 to May 5 00:00"},
		{"no row", nil, "none"},
	} {
		tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM billing_intervals WHERE subscription_id = $1`, sub.ID); err != nil {
			t.Fatalf("%s: delete rows: %v", c.name, err)
		}
		for _, r := range c.rows {
			if _, err := tx.ExecContext(ctx, `INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source)
				VALUES ($1, $2, $3, $4, $5, 'test')`, tenantID, sub.ID, planA.ID, r.start, r.end); err != nil {
				t.Fatalf("%s: insert row: %v", c.name, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		cov, ok, err := store.Coverage(ctx, tenantID, sub.ID)
		if err != nil {
			t.Fatalf("%s: Coverage: %v", c.name, err)
		}
		got := "none"
		if ok {
			got = f(&cov.Start) + " to " + f(cov.End)
		}
		if got != c.want {
			t.Errorf("%s: coverage %s, want %s", c.name, got, c.want)
		}
	}
}
