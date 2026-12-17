package pricing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// The plan price store. Its rules are recorded in
// docs/adr/130-usage-prices-belong-to-the-plan.md.
//
// A price is a plan_prices row, its identity, and a list of versions, its
// content over time. Which version prices a billing period depends on
// whether the plan has been used.
//
//   - On a plan no subscription has used, a write applies at once: the price
//     keeps one version, from the beginning of time ('-infinity'), and the
//     write replaces every earlier version. Every other price of the plan
//     keeps only its latest version, from the beginning of time too
//     (settleNeverUsedTx).
//   - On a used plan, a write appends a version that takes effect when it
//     commits: valid_from is clock_timestamp() read after the plan lock, and
//     at least 1 microsecond after the plan's latest valid_from, so versions
//     on a plan take effect in the order their writes commit.
//
// A plan is priced at its pin of the period: the period start, or the first
// instant in the period the subscription joined the plan. A version is in
// force at the pin when valid_from <= pin, and the latest such version wins. A
// price whose winning version is a removal takes no part.
//
// A from_now version, written with "from now", also counts inside
// the period, from its valid_from. It splits its meter's windows into parts,
// and a part is priced by the versions in force at its start: valid_from <=
// pin, or from_now and valid_from <= the part's start (the part rule,
// domain.PricesFromPin.PricesAt). PlanPricesFrom and PricesFromPins read
// what the rule needs in one snapshot.

// latestVersion is a price's latest version: its content from now on.
const latestVersion = `
	SELECT v.id, v.removed, v.unit_amount_cents, v.created_at
	FROM plan_price_versions v
	WHERE v.price_id = p.id
	ORDER BY v.valid_from DESC
	LIMIT 1`

const priceIdentityColumns = `p.id, p.tenant_id, p.plan_id, p.meter_id, p.dimension_match, p.created_at`

const versionColumns = `v.id, v.removed, v.unit_amount_cents, v.created_at`

// priceRow is a price with one of its versions.
type priceRow struct {
	price     domain.PlanPrice
	versionID string
	removed   bool
}

// scanPriceRow scans a price and one of its versions (priceIdentityColumns,
// then versionColumns), then any extra columns into extra.
func scanPriceRow(row rowScanner, extra ...any) (priceRow, error) {
	var (
		r         priceRow
		match     []byte
		versionID sql.NullString
		removed   sql.NullBool
		unit      decimal.NullDecimal
		updated   sql.NullTime
	)
	err := row.Scan(append([]any{&r.price.ID, &r.price.TenantID, &r.price.PlanID, &r.price.MeterID, &match, &r.price.CreatedAt,
		&versionID, &removed, &unit, &updated}, extra...)...)
	if err == sql.ErrNoRows {
		return priceRow{}, errs.ErrNotFound
	}
	if err != nil {
		return priceRow{}, err
	}
	if err := json.Unmarshal(match, &r.price.DimensionMatch); err != nil {
		return priceRow{}, fmt.Errorf("decode dimension_match of price %s: %w", r.price.ID, err)
	}
	if r.price.DimensionMatch == nil {
		r.price.DimensionMatch = map[string]string{}
	}
	// A price is written with its first version on one transaction, so a
	// price with none is not one any reader may bill.
	r.versionID = versionID.String
	r.price.VersionID = versionID.String
	r.removed = !versionID.Valid || removed.Bool
	r.price.UpdatedAt = updated.Time
	if r.removed {
		return r, nil
	}
	r.price.UnitAmountCents = unit.Decimal
	return r, nil
}

func scanPriceRows(rows *sql.Rows) ([]priceRow, error) {
	defer func() { _ = rows.Close() }()
	var out []priceRow
	for rows.Next() {
		r, err := scanPriceRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PlanPricesFrom returns the plan's prices over a span from its pin to
// until, from one snapshot (domain.PricesFromPin): the prices in force at
// the pin, in claim order, and each from_now version with pin < valid_from
// < until, in valid_from order. With until at or before the pin, it is the
// prices at the pin alone.
func (s *PostgresStore) PlanPricesFrom(ctx context.Context, tenantID, planID string, pin, until time.Time) (domain.PricesFromPin, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.PricesFromPin{}, err
	}
	defer postgres.Rollback(tx)
	r, err := pricesFromPinsTx(ctx, tx, []PlanPin{{PlanID: planID, At: pin, Until: until}})
	if err != nil {
		return domain.PricesFromPin{}, err
	}
	return r[0], nil
}

// LatestFromNow returns the valid_from of the plan's latest from_now
// version before until, or the zero time when it has none. The period close
// and a final bill read it before they price the plan, with until at their
// end, and again on their transaction (LatestFromNowTx): a difference means
// a from_now write they did not price committed after the first read.
func (s *PostgresStore) LatestFromNow(ctx context.Context, tenantID, planID string, until time.Time) (time.Time, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return time.Time{}, err
	}
	defer postgres.Rollback(tx)
	return latestFromNowTx(ctx, tx, planID, until)
}

// LatestFromNowTx is LatestFromNow on the caller's transaction, after it
// takes the plan's row FOR KEY SHARE. That lock waits for a price write in
// progress, which holds the row FOR UPDATE (LockPlanTx), so the read sees
// its version. And it holds off the next write until the caller commits, so
// that write's version takes effect after the commit (nextVersionInstantTx).
func (s *PostgresStore) LatestFromNowTx(ctx context.Context, tx *sql.Tx, planID string, until time.Time) (time.Time, error) {
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM plans WHERE id = $1 FOR KEY SHARE`, planID); err != nil {
		return time.Time{}, fmt.Errorf("lock plan %s: %w", planID, err)
	}
	return latestFromNowTx(ctx, tx, planID, until)
}

func latestFromNowTx(ctx context.Context, tx *sql.Tx, planID string, until time.Time) (time.Time, error) {
	var at sql.NullTime
	if err := tx.QueryRowContext(ctx, `
		SELECT max(v.valid_from) FROM plan_prices p JOIN plan_price_versions v ON v.price_id = p.id
		WHERE p.plan_id = $1 AND v.from_now AND v.valid_from < $2`, planID, until).Scan(&at); err != nil {
		return time.Time{}, fmt.Errorf("read plan %s's latest from_now version: %w", planID, err)
	}
	return at.Time, nil
}

// PlanPin is one read of a plan's prices: from its pin At to Until
// (PlanPricesFrom).
type PlanPin struct {
	PlanID    string
	At, Until time.Time
}

// PinsRead is PricesFromPins's answer.
type PinsRead struct {
	// ReadAt is the read's clock: its transaction's start, now(). A pin
	// before it had passed: a price saved after the read takes effect at or
	// after ReadAt (nextVersionInstantTx), so not at that pin.
	ReadAt time.Time
	// Prices holds each pin's prices (PlanPricesFrom), in pin order.
	Prices []domain.PricesFromPin
}

// PricesFromPins is PlanPricesFrom for several pins in one snapshot, with
// the read's clock. Usage ingest reads every pin of a customer's open
// period with it, once per request, before it writes.
func (s *PostgresStore) PricesFromPins(ctx context.Context, tenantID string, pins []PlanPin) (PinsRead, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return PinsRead{}, err
	}
	defer postgres.Rollback(tx)
	var out PinsRead
	if err := tx.QueryRowContext(ctx, `SELECT now()`).Scan(&out.ReadAt); err != nil {
		return PinsRead{}, fmt.Errorf("read the clock: %w", err)
	}
	out.Prices, err = pricesFromPinsTx(ctx, tx, pins)
	return out, err
}

// pricesFromPinsTx reads each pin's prices (PlanPricesFrom) on tx, in one
// statement, so from one snapshot.
func pricesFromPinsTx(ctx context.Context, tx *sql.Tx, pins []PlanPin) ([]domain.PricesFromPin, error) {
	out := make([]domain.PricesFromPin, len(pins))
	planIDs := make([]string, len(pins))
	ats := make([]string, len(pins))
	untils := make([]string, len(pins))
	for i, p := range pins {
		planIDs[i] = p.PlanID
		// Microseconds, truncated: what a timestamptz parameter carries.
		ats[i] = p.At.UTC().Format("2006-01-02T15:04:05.999999Z07:00")
		untils[i] = p.Until.UTC().Format("2006-01-02T15:04:05.999999Z07:00")
	}
	// The first branch is the version in force at the pin, with no
	// from_now_at: a version on a plan no one has used is at '-infinity',
	// which time.Time cannot hold. The second is each from_now version after
	// the pin. A price whose version at the pin is a removal takes no part
	// there; a from_now removal is kept, since it ends a price inside the
	// span.
	rows, err := tx.QueryContext(ctx, `
		SELECT `+priceIdentityColumns+`, `+versionColumns+`, v.from_now_at, r.ord
		FROM unnest($1::text[], $2::text[]::timestamptz[], $3::text[]::timestamptz[]) WITH ORDINALITY AS r(plan_id, at, until, ord)
		JOIN plan_prices p ON p.plan_id = r.plan_id
		CROSS JOIN LATERAL (
			(SELECT v.id, v.removed, v.unit_amount_cents, v.created_at, NULL::timestamptz AS from_now_at
			 FROM plan_price_versions v
			 WHERE v.price_id = p.id AND v.valid_from <= r.at
			 ORDER BY v.valid_from DESC
			 LIMIT 1)
			UNION ALL
			SELECT v.id, v.removed, v.unit_amount_cents, v.created_at, v.valid_from
			FROM plan_price_versions v
			WHERE v.price_id = p.id AND v.from_now AND v.valid_from > r.at AND v.valid_from < r.until
		) v
		WHERE NOT (v.from_now_at IS NULL AND v.removed)
		ORDER BY r.ord, v.from_now_at NULLS FIRST, p.id`, planIDs, ats, untils)
	if err != nil {
		return nil, fmt.Errorf("read prices of plans: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var fromNowAt sql.NullTime
		var ord int
		r, err := scanPriceRow(rows, &fromNowAt, &ord)
		if err != nil {
			return nil, fmt.Errorf("read prices of plans: %w", err)
		}
		pp := &out[ord-1]
		if !fromNowAt.Valid {
			pp.AtPin = append(pp.AtPin, r.price)
			continue
		}
		pp.FromNow = append(pp.FromNow, domain.PriceVersion{PlanPrice: r.price, ValidFrom: fromNowAt.Time, Removed: r.removed})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read prices of plans: %w", err)
	}
	for i := range out {
		domain.ClaimOrder(out[i].AtPin)
	}
	return out, nil
}

// ListPrices returns the prices of the plans taking part from now on.
func (s *PostgresStore) ListPrices(ctx context.Context, tenantID string, planIDs []string) (map[string][]domain.PlanPrice, error) {
	out := make(map[string][]domain.PlanPrice, len(planIDs))
	if len(planIDs) == 0 {
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT `+priceIdentityColumns+`, `+versionColumns+`
		FROM plan_prices p
		CROSS JOIN LATERAL (`+latestVersion+`) v
		WHERE p.plan_id = ANY($1::text[]) AND NOT v.removed
		ORDER BY p.plan_id, p.created_at, p.id`, planIDs)
	if err != nil {
		return nil, fmt.Errorf("list plan prices: %w", err)
	}
	found, err := scanPriceRows(rows)
	if err != nil {
		return nil, fmt.Errorf("list plan prices: %w", err)
	}
	for _, r := range found {
		out[r.price.PlanID] = append(out[r.price.PlanID], r.price)
	}
	return out, nil
}

// PricesOnMeters returns every price of any plan on the meters, each with
// its latest version: its content from now on. A price whose latest version
// removes it is left out. Home's list of usage no price bills reads it
// (usage.MeterPrices).
func (s *PostgresStore) PricesOnMeters(ctx context.Context, tenantID string, meterIDs []string) ([]domain.PlanPrice, error) {
	if len(meterIDs) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT `+priceIdentityColumns+`, `+versionColumns+`
		FROM plan_prices p
		CROSS JOIN LATERAL (`+latestVersion+`) v
		WHERE p.tenant_id = $1 AND p.meter_id = ANY($2::text[]) AND NOT v.removed
		ORDER BY p.plan_id, p.created_at, p.id`, tenantID, meterIDs)
	if err != nil {
		return nil, fmt.Errorf("prices on meters: %w", err)
	}
	found, err := scanPriceRows(rows)
	if err != nil {
		return nil, fmt.Errorf("prices on meters: %w", err)
	}
	out := make([]domain.PlanPrice, len(found))
	for i, r := range found {
		out[i] = r.price
	}
	return out, nil
}

// LatestPricesTx returns every price of the plan, removed ones included,
// each with its latest version, in the order they were added.
func (s *PostgresStore) LatestPricesTx(ctx context.Context, tx *sql.Tx, planID string) ([]domain.PlanPriceLatest, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+priceIdentityColumns+`, `+versionColumns+`
		FROM plan_prices p
		LEFT JOIN LATERAL (`+latestVersion+`) v ON true
		WHERE p.plan_id = $1
		ORDER BY p.created_at, p.id`, planID)
	if err != nil {
		return nil, fmt.Errorf("read prices of plan %s: %w", planID, err)
	}
	found, err := scanPriceRows(rows)
	if err != nil {
		return nil, fmt.Errorf("read prices of plan %s: %w", planID, err)
	}
	out := make([]domain.PlanPriceLatest, len(found))
	for i, r := range found {
		out[i] = domain.PlanPriceLatest{PlanPrice: r.price, Removed: r.removed}
	}
	return out, nil
}

// latestPricesOnMeterTx is every price row of the plan and meter, removed
// ones included, each with its latest version.
func latestPricesOnMeterTx(ctx context.Context, tx *sql.Tx, planID, meterID string) ([]priceRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+priceIdentityColumns+`, `+versionColumns+`
		FROM plan_prices p
		LEFT JOIN LATERAL (`+latestVersion+`) v ON true
		WHERE p.plan_id = $1 AND p.meter_id = $2
		ORDER BY p.created_at, p.id`, planID, meterID)
	if err != nil {
		return nil, fmt.Errorf("read prices of plan %s on meter %s: %w", planID, meterID, err)
	}
	return scanPriceRows(rows)
}

// latestPriceTx is one price of the plan with its latest version.
func latestPriceTx(ctx context.Context, tx *sql.Tx, planID, priceID string) (priceRow, error) {
	return scanPriceRow(tx.QueryRowContext(ctx, `
		SELECT `+priceIdentityColumns+`, `+versionColumns+`
		FROM plan_prices p
		LEFT JOIN LATERAL (`+latestVersion+`) v ON true
		WHERE p.id = $1 AND p.plan_id = $2`, priceID, planID))
}

// WritePrice applies ch to the plan's prices. See the top of this file.
func (s *PostgresStore) WritePrice(ctx context.Context, tenantID, planID string, ch PriceChange, fromNow bool, emit func(tx *sql.Tx, r PriceWrite) error) (PriceWrite, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return PriceWrite{}, err
	}
	defer postgres.Rollback(tx)

	// Lock order: the plan, FOR UPDATE as a writer of plan
	// content; then the meter, FOR KEY SHARE through the new price's foreign
	// key.
	if _, err := lockPlanTx(ctx, tx, planID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return PriceWrite{}, errs.NotFound("plan")
		}
		return PriceWrite{}, err
	}
	out, err := s.WritePricesLockedTx(ctx, tx, tenantID, planID, []PriceChange{ch}, fromNow, emit)
	if err != nil {
		return PriceWrite{}, err
	}
	if err := tx.Commit(); err != nil {
		return PriceWrite{}, err
	}
	return out[0], nil
}

// WritePricesLockedTx applies the changes in order on tx, which holds the
// plan's lock (lockPlanTx), and runs emit after each. On a used plan every
// version it writes takes effect at one instant, read once after the lock,
// so the changes apply together. With fromNow they count from that instant
// inside the running periods too (EffectiveFromNow); without, from each
// subscriber's next period. A plan no one has used takes them at once
// either way.
func (s *PostgresStore) WritePricesLockedTx(ctx context.Context, tx *sql.Tx, tenantID, planID string, changes []PriceChange, fromNow bool, emit func(tx *sql.Tx, r PriceWrite) error) ([]PriceWrite, error) {
	if len(changes) == 0 {
		return nil, nil
	}
	used, err := planUsedTx(ctx, tx, planID)
	if err != nil {
		return nil, err
	}
	effective := EffectiveNow
	var at *time.Time // nil: the plan was never used, so a version runs from the beginning of time
	if used {
		effective = EffectiveNextPeriod
		if fromNow {
			effective = EffectiveFromNow
		}
		t, err := nextVersionInstantTx(ctx, tx, planID)
		if err != nil {
			return nil, err
		}
		at = &t
	} else if err := settleNeverUsedTx(ctx, tx, planID); err != nil {
		return nil, err
	}

	out := make([]PriceWrite, 0, len(changes))
	for _, ch := range changes {
		w, err := s.writeOneTx(ctx, tx, tenantID, planID, at, effective == EffectiveFromNow, ch)
		if err != nil {
			return nil, err
		}
		w.Effective = effective
		if emit != nil {
			if err := emit(tx, w); err != nil {
				return nil, fmt.Errorf("audit emission: %w", err)
			}
		}
		out = append(out, w)
	}
	if effective == EffectiveFromNow {
		// Record at as the plan's latest from_now instant: it is after every
		// version on the plan (nextVersionInstantTx). A customer create or a
		// move reads it with the plan locked (CreateOnPlanTx), and the
		// gate's marks read it.
		if _, err := tx.ExecContext(ctx, `UPDATE plans SET latest_from_now_at = $2 WHERE id = $1`, planID, *at); err != nil {
			return nil, fmt.Errorf("record the from_now instant of plan %s: %w", planID, err)
		}
	}
	return out, nil
}

// writeOneTx checks one change and writes its version, from `at` (nil: from
// the beginning of time). fromNow marks the version from_now. An add or an
// edit from now is also checked against the prices the running periods may
// still bill (checkAdd).
func (s *PostgresStore) writeOneTx(ctx context.Context, tx *sql.Tx, tenantID, planID string, at *time.Time, fromNow bool, ch PriceChange) (PriceWrite, error) {
	var (
		target priceRow
		out    = PriceWrite{Removed: ch.Op == PriceRemove}
		err    error
	)
	switch ch.Op {
	case PriceAdd:
		target, out.ReAdded, err = s.addIdentityTx(ctx, tx, tenantID, planID, ch, fromNow)
		if err != nil {
			return PriceWrite{}, err
		}
	case PriceEdit, PriceRemove:
		target, err = s.changedPriceTx(ctx, tx, planID, ch, fromNow)
		if err != nil {
			return PriceWrite{}, err
		}
		before := target.price.PriceShape
		out.Before = &before
	default:
		return PriceWrite{}, fmt.Errorf("unknown price change %d", ch.Op)
	}

	shape := ch.Shape
	if ch.Op == PriceRemove {
		shape = target.price.PriceShape
	}
	v, err := writeVersionTx(ctx, tx, tenantID, target.price.ID, at, ch.Op == PriceRemove, fromNow, shape)
	if err != nil {
		return PriceWrite{}, err
	}
	out.Price = target.price
	out.Price.PriceShape = shape
	out.Price.UpdatedAt = v.createdAt
	out.Price.VersionID = v.id
	return out, nil
}

// changedPriceTx reads the price an edit or a removal changes, with its
// latest version. A price whose latest version is a removal is not found,
// with one exception: a removal from now of a price that an active
// subscription may still bill (inForceTx) ends it now. The answer's rate is
// then the price's content before it was removed (lastRateTx). An edit from
// now puts the price in force in the running periods, perhaps for the first
// time (its next-period add still waiting), so it is checked as an add is
// (checkAdd).
func (s *PostgresStore) changedPriceTx(ctx context.Context, tx *sql.Tx, planID string, ch PriceChange, fromNow bool) (priceRow, error) {
	target, err := latestPriceTx(ctx, tx, planID, ch.PriceID)
	if errors.Is(err, errs.ErrNotFound) {
		return priceRow{}, errs.NotFound("price")
	}
	if err != nil {
		return priceRow{}, err
	}
	if target.removed {
		if !fromNow || ch.Op != PriceRemove {
			return priceRow{}, errs.NotFound("price")
		}
		waiting, err := inForceTx(ctx, tx, planID, []string{target.price.ID})
		if err != nil {
			return priceRow{}, err
		}
		if !waiting[target.price.ID] {
			return priceRow{}, errs.NotFound("price")
		}
		if target.price.UnitAmountCents, err = lastRateTx(ctx, tx, target.price.ID); err != nil {
			return priceRow{}, err
		}
		return target, nil
	}
	if fromNow && ch.Op == PriceEdit {
		rows, err := latestPricesOnMeterTx(ctx, tx, planID, target.price.MeterID)
		if err != nil {
			return priceRow{}, err
		}
		others := slices.DeleteFunc(rows, func(r priceRow) bool { return r.price.ID == target.price.ID })
		inForce, err := inForceOfTx(ctx, tx, planID, others)
		if err != nil {
			return priceRow{}, err
		}
		if err := checkAdd(others, target.price.DimensionMatch, inForce); err != nil {
			return priceRow{}, err
		}
	}
	return target, nil
}

// addIdentityTx finds or makes the price row an add writes to, after the
// price checks: an identical dimension_match on the plan and meter is
// price_exists while that price takes part, and is added back (the same row,
// the same id) when it was removed; a price that ties with one that takes
// part is price_conflict. A from_now add also counts the prices still in
// force in the running periods (checkAdd).
func (s *PostgresStore) addIdentityTx(ctx context.Context, tx *sql.Tx, tenantID, planID string, ch PriceChange, fromNow bool) (priceRow, bool, error) {
	// The meter must be the caller's: a foreign key check does not apply
	// row-level security, so the insert alone would accept another tenant's
	// or the other mode's meter.
	if _, err := s.GetMeterTx(ctx, tx, ch.MeterID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return priceRow{}, false, errs.Invalid("meter_id", fmt.Sprintf("meter %q not found", ch.MeterID))
		}
		return priceRow{}, false, err
	}
	rows, err := latestPricesOnMeterTx(ctx, tx, planID, ch.MeterID)
	if err != nil {
		return priceRow{}, false, err
	}
	var inForce map[string]bool
	if fromNow {
		if inForce, err = inForceOfTx(ctx, tx, planID, rows); err != nil {
			return priceRow{}, false, err
		}
	}
	if err := checkAdd(rows, ch.Match, inForce); err != nil {
		return priceRow{}, false, err
	}
	for _, r := range rows {
		if domain.SameMatch(r.price.DimensionMatch, ch.Match) {
			return r, true, nil // a removed price, added back
		}
	}
	p, err := insertPriceTx(ctx, tx, tenantID, planID, ch.MeterID, ch.Match)
	if err != nil {
		return priceRow{}, false, err
	}
	return priceRow{price: p}, false, nil
}

// checkAdd checks a match that a write leaves in force against the plan's
// other prices on its meter (rows, each with its latest version): an identical
// match is 409 price_exists, a tie 409 price_conflict. A price whose latest
// version takes part counts. A removed one does not count for a next_period
// write: versions take effect in the order their writes commit, so the two are
// never in force at one pin. For a from_now write it counts when inForce holds
// it: an active subscription may still bill it in the running period. A
// removed price with the same match is the one an add brings back, so it ties
// with nothing.
func checkAdd(rows []priceRow, match map[string]string, inForce map[string]bool) error {
	for _, r := range rows {
		same := domain.SameMatch(r.price.DimensionMatch, match)
		if r.removed && (same || !inForce[r.price.ID]) {
			continue
		}
		if same {
			return errs.AlreadyExists("dimension_match", fmt.Sprintf(
				"Price %s already prices this meter with the same dimension_match. Edit that price instead.", r.price.ID)).WithCode(errs.CodePriceExists)
		}
		if domain.PricesTie(r.price.DimensionMatch, match) {
			return errs.AlreadyExists("dimension_match", fmt.Sprintf(
				"Price %s could take the same events with the same number of labels, so neither would win. "+
					"Add a label to make one of them more specific, or give a shared label a different value.", r.price.ID)).WithCode(errs.CodePriceConflict)
		}
	}
	return nil
}

// inForceOfTx is inForceTx for the removed prices of rows, the only ones
// checkAdd asks about.
func inForceOfTx(ctx context.Context, tx *sql.Tx, planID string, rows []priceRow) (map[string]bool, error) {
	var ids []string
	for _, r := range rows {
		if r.removed {
			ids = append(ids, r.price.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return inForceTx(ctx, tx, planID, ids)
}

// inForceTx returns which of the removed prices ids an active subscription
// of the plan may still bill. For each price, the statement:
//  1. takes the active subscriptions pinned before the price's removal. A
//     subscription's pin is the later of its period start and its start;
//     one pinned after the removal can never bill the price.
//  2. takes, for each, the instants to check: its pin, and the instant of
//     every version of the price written after the pin that is not a
//     removal.
//  3. counts the price in force at an instant when the latest of its
//     versions that are at or before the instant, or from_now, is not a
//     removal.
//
// The instants after the pin count because a close that runs late leaves
// the period start behind. So a price added and removed after the pin
// counts too, which errs toward refusing a tie.
func inForceTx(ctx context.Context, tx *sql.Tx, planID string, ids []string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id FROM plan_prices p
		CROSS JOIN LATERAL (SELECT max(valid_from) AS removed_at FROM plan_price_versions WHERE price_id = p.id) r
		WHERE p.plan_id = $1 AND p.id = ANY($2::text[]) AND EXISTS (
			SELECT 1 FROM subscriptions s
			CROSS JOIN LATERAL (SELECT GREATEST(s.current_billing_period_start, s.started_at) AS pin) k
			CROSS JOIN LATERAL (
				SELECT k.pin AS at
				UNION ALL
				SELECT w.valid_from FROM plan_price_versions w
				WHERE w.price_id = p.id AND w.valid_from > k.pin AND NOT w.removed) i
			WHERE s.plan_id = p.plan_id AND s.status = 'active' AND k.pin < r.removed_at AND NOT (
				SELECT v.removed FROM plan_price_versions v
				WHERE v.price_id = p.id AND (v.from_now OR v.valid_from <= i.at)
				ORDER BY v.valid_from DESC
				LIMIT 1))`, planID, ids)
	if err != nil {
		return nil, fmt.Errorf("read which prices of plan %s are in force: %w", planID, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// lastRateTx is the rate of the price's latest version that is not a
// removal: the price's content before it was removed. A removal's answer
// and audit row give it as the content before.
func lastRateTx(ctx context.Context, tx *sql.Tx, priceID string) (decimal.Decimal, error) {
	var rate decimal.Decimal
	if err := tx.QueryRowContext(ctx, `
		SELECT unit_amount_cents FROM plan_price_versions
		WHERE price_id = $1 AND NOT removed
		ORDER BY valid_from DESC
		LIMIT 1`, priceID).Scan(&rate); err != nil {
		return decimal.Decimal{}, fmt.Errorf("read the last rate of price %s: %w", priceID, err)
	}
	return rate, nil
}

// insertPriceTx writes a price's identity. Its created_at is the database's
// wall clock at the insert, not the transaction's start, so the prices of
// one POST /v1/plans keep the order they were sent in (domain.ClaimOrder).
func insertPriceTx(ctx context.Context, tx *sql.Tx, tenantID, planID, meterID string, match map[string]string) (domain.PlanPrice, error) {
	if match == nil {
		match = map[string]string{}
	}
	raw, err := json.Marshal(match)
	if err != nil {
		return domain.PlanPrice{}, fmt.Errorf("encode dimension_match: %w", err)
	}
	p := domain.PlanPrice{TenantID: tenantID, PlanID: planID, MeterID: meterID, DimensionMatch: match}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id, dimension_match, created_at)
		VALUES ($1, $2, $3, $4, $5, clock_timestamp())
		RETURNING id, created_at`,
		postgres.NewID("hc_prc"), tenantID, planID, meterID, raw).Scan(&p.ID, &p.CreatedAt)
	if err != nil {
		if postgres.IsUniqueViolation(err) {
			return domain.PlanPrice{}, errs.AlreadyExists("dimension_match", "This plan already prices this meter with the same dimension_match.").WithCode(errs.CodePriceExists)
		}
		return domain.PlanPrice{}, fmt.Errorf("insert price: %w", err)
	}
	return p, nil
}

// settleNeverUsedTx puts every price of a never-used plan at its latest
// version, from the beginning of time, and clears the plan's from_now
// instant (latest_from_now_at).
//
// A write to a never-used plan applies at once, so no older version may
// stay in force at an earlier pin. Otherwise a price removed while the plan
// was used would still take events at those pins, beside a price added now
// that ties with it.
//
// Older versions exist only on a plan that was used and is never-used
// again. Before v0.13.0 a plan change scheduled onto a plan made it used;
// when the change was canceled or replaced before it applied, or its
// subscription ended first, the plan was never-used again, with the
// versions written meanwhile. Migration 00260
// (v0.12.0), which deleted billing intervals and scheduled changes, did the
// same. Since v0.13.0 nothing makes a used plan never-used again.
//
// No period of the plan has been priced, so nothing billed read the
// versions it drops. A version it keeps loses from_now: from the beginning
// of time, it counts everywhere, so the plan has no from_now instant
// either.
func settleNeverUsedTx(ctx context.Context, tx *sql.Tx, planID string) error {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM plan_price_versions v
		USING plan_prices p
		WHERE p.id = v.price_id AND p.plan_id = $1
		  AND v.id <> (SELECT l.id FROM plan_price_versions l WHERE l.price_id = v.price_id ORDER BY l.valid_from DESC LIMIT 1)`,
		planID); err != nil {
		return fmt.Errorf("drop the older price versions of plan %s: %w", planID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE plan_price_versions v SET valid_from = '-infinity', from_now = false
		FROM plan_prices p
		WHERE p.id = v.price_id AND p.plan_id = $1 AND v.valid_from <> '-infinity'`,
		planID); err != nil {
		return fmt.Errorf("put the prices of plan %s from the beginning of time: %w", planID, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plans SET latest_from_now_at = NULL WHERE id = $1 AND latest_from_now_at IS NOT NULL`, planID); err != nil {
		return fmt.Errorf("clear the from_now instant of plan %s: %w", planID, err)
	}
	return nil
}

// nextVersionInstantTx returns when a version written now on the used plan
// takes effect. It reads clock_timestamp(), not now(): now() is the
// transaction's start, so of two racing writes the one saved last could get
// the earlier time and never apply. Read after the plan lock, and at least 1
// microsecond after the plan's latest version, so versions on a plan take
// effect in the order their writes commit.
func nextVersionInstantTx(ctx context.Context, tx *sql.Tx, planID string) (time.Time, error) {
	var at time.Time
	if err := tx.QueryRowContext(ctx, `
		SELECT GREATEST(clock_timestamp(), COALESCE(MAX(v.valid_from), '-infinity') + interval '1 microsecond')
		FROM plan_price_versions v JOIN plan_prices p ON p.id = v.price_id
		WHERE p.plan_id = $1`, planID).Scan(&at); err != nil {
		return time.Time{}, fmt.Errorf("read the time of plan %s's next price version: %w", planID, err)
	}
	return at, nil
}

// writtenVersion is the version a write appended or put in place.
type writtenVersion struct {
	id        string
	createdAt time.Time
}

// writeVersionTx writes the price's next version. With at nil (a plan never
// used) it replaces the price's versions with one from the beginning of
// time; otherwise it appends one from at, marked from_now when fromNow.
func writeVersionTx(ctx context.Context, tx *sql.Tx, tenantID, priceID string, at *time.Time, removed, fromNow bool, shape domain.PriceShape) (writtenVersion, error) {
	v := writtenVersion{id: postgres.NewID("hc_ppv")}
	validFrom := any("-infinity")
	if at == nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM plan_price_versions WHERE price_id = $1`, priceID); err != nil {
			return writtenVersion{}, fmt.Errorf("replace versions of price %s: %w", priceID, err)
		}
	} else {
		validFrom = *at
	}

	// A removal stores no rate.
	var unit decimal.NullDecimal
	if !removed {
		unit = decimal.NullDecimal{Decimal: shape.UnitAmountCents, Valid: true}
	}
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO plan_price_versions (id, tenant_id, price_id, valid_from, removed, unit_amount_cents, from_now)
		VALUES ($1, $2, $3, $4::timestamptz, $5, $6, $7)
		RETURNING created_at`,
		v.id, tenantID, priceID, validFrom, removed, unit, fromNow).Scan(&v.createdAt); err != nil {
		return writtenVersion{}, fmt.Errorf("write a version of price %s: %w", priceID, err)
	}
	return v, nil
}

// WritePricesTx adds prices to a plan created on tx. The plan has never
// been used, so each price takes one version from the beginning of time.
// The adds are checked against each other as WritePrice checks one add
// against the plan's prices.
func (s *PostgresStore) WritePricesTx(ctx context.Context, tx *sql.Tx, planID string, adds []PriceChange) ([]domain.PlanPrice, error) {
	var tenantID string
	if err := tx.QueryRowContext(ctx, `SELECT tenant_id FROM plans WHERE id = $1`, planID).Scan(&tenantID); err != nil {
		return nil, fmt.Errorf("read plan %s: %w", planID, err)
	}
	out := make([]domain.PlanPrice, 0, len(adds))
	byMeter := map[string][]priceRow{}
	for i, ch := range adds {
		if _, ok := byMeter[ch.MeterID]; !ok {
			if _, err := s.GetMeterTx(ctx, tx, ch.MeterID); err != nil {
				if errors.Is(err, errs.ErrNotFound) {
					return nil, errs.Invalid(fmt.Sprintf("prices[%d].meter_id", i), fmt.Sprintf("meter %q not found", ch.MeterID))
				}
				return nil, err
			}
		}
		if err := checkAdd(byMeter[ch.MeterID], ch.Match, nil); err != nil {
			var de *errs.DomainError
			if errors.As(err, &de) {
				de.Field = fmt.Sprintf("prices[%d].dimension_match", i)
			}
			return nil, err
		}
		p, err := insertPriceTx(ctx, tx, tenantID, planID, ch.MeterID, ch.Match)
		if err != nil {
			return nil, err
		}
		v, err := writeVersionTx(ctx, tx, tenantID, p.ID, nil, false, false, ch.Shape)
		if err != nil {
			return nil, err
		}
		p.PriceShape = ch.Shape
		p.UpdatedAt = v.createdAt
		p.VersionID = v.id
		byMeter[ch.MeterID] = append(byMeter[ch.MeterID], priceRow{price: p})
		out = append(out, p)
	}
	return out, nil
}
