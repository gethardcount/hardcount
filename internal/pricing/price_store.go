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

// This file stores plan prices
// (docs/adr/130-usage-prices-belong-to-the-plan.md).
//
// A price is a plan_prices row, which says what it prices, and a list of
// versions, which say what it costs over time. A version's valid_from is when
// it takes effect. How a write adds one depends on whether the plan is used
// (planUsedSQL):
//   - Never used: the write applies at once. It replaces the price's versions
//     with one from the beginning of time ('-infinity').
//   - Used: the write adds a version that takes effect when it is written,
//     after every other version of the plan (nextVersionInstantTx).
//
// A used plan never becomes unused: nothing deletes a subscription or a
// billing interval, or moves one to another plan.
//
// A billing period is priced at its pin: the period's start, or when the
// subscription joined the plan if that is later. The version in force is the
// latest one with valid_from <= pin, so a new version counts from the
// subscriber's next period. If the version in force is a removal, the price
// is not billed.
//
// A version written "from now" (from_now) also counts inside the period, from
// its valid_from on. It splits the period into parts, and each part uses the
// versions in force at its start (domain.PricesFromPin.PricesAt).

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
	// inRequest is the price's place in a create request, such as
	// "prices[0]". It is empty for a saved price.
	inRequest string
}

// name is how an error names the price, so that the caller can find it. A
// price of a refused create request is never saved, so its ID would lead
// nowhere.
func (r priceRow) name() string {
	if r.inRequest != "" {
		return r.inRequest
	}
	return "Price " + r.price.ID
}

// scanPriceRow scans a price and one of its versions (priceIdentityColumns,
// then versionColumns), and then extra.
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
	// A price and its first version are written together, so one without a
	// version should not exist. Treat it as removed, so it is never billed.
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

// PlanPricesFrom returns the plan's prices from pin to until, read in one
// statement: the prices in force at pin, most labels first, and each from_now
// version with pin < valid_from < until, in time order.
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

// LatestFromNow returns when the plan's latest from_now version takes effect,
// looking only before until, or the zero time when there is none. A from_now
// version is a price change that also counts inside the current period.
//
// The period close and a final bill read it before they price the plan, and
// again in their transaction (LatestFromNowTx). If the two differ, a from_now
// version was saved in between that they did not price.
func (s *PostgresStore) LatestFromNow(ctx context.Context, tenantID, planID string, until time.Time) (time.Time, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return time.Time{}, err
	}
	defer postgres.Rollback(tx)
	return latestFromNowTx(ctx, tx, planID, until)
}

// LatestFromNowTx is LatestFromNow on the caller's transaction, after locking
// the plan FOR KEY SHARE. The lock waits for a price write in progress
// (LockPlanTx), so its version is seen. It also holds off the next write
// until the caller commits, so that write takes effect after the commit.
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

// PlanPin asks for a plan's prices from its pin, At, to Until.
type PlanPin struct {
	PlanID    string
	At, Until time.Time
}

// PinsRead is the answer of PricesFromPins.
type PinsRead struct {
	// ReadAt is the database's time at the start of the read. A price saved
	// after the read takes effect at ReadAt or later, so it cannot count at a
	// pin before ReadAt.
	ReadAt time.Time
	// Prices holds the prices of each pin, in the order asked.
	Prices []domain.PricesFromPin
}

// PricesFromPins is PlanPricesFrom for several pins in one read, with the
// time of the read. Usage ingest uses it before it writes.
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

// pricesFromPinsTx reads the prices of each pin in one statement, so they all
// come from one snapshot.
func pricesFromPinsTx(ctx context.Context, tx *sql.Tx, pins []PlanPin) ([]domain.PricesFromPin, error) {
	out := make([]domain.PricesFromPin, len(pins))
	planIDs := make([]string, len(pins))
	ats := make([]string, len(pins))
	untils := make([]string, len(pins))
	for i, p := range pins {
		planIDs[i] = p.PlanID
		// Cut to microseconds, as Postgres stores times.
		ats[i] = p.At.UTC().Format("2006-01-02T15:04:05.999999Z07:00")
		untils[i] = p.Until.UTC().Format("2006-01-02T15:04:05.999999Z07:00")
	}
	// The first SELECT finds the version in force at the pin. Its from_now_at
	// is NULL, because its valid_from may be '-infinity', which time.Time
	// cannot hold. The second finds the from_now versions after the pin.
	//
	// A price removed at the pin is left out. A from_now removal is kept: it
	// ends a price inside the span.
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

// ListPrices returns the plans' prices by plan ID, each in its latest version
// (Store).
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

// PricesOnMeters returns every plan's prices on the meters, each in its
// latest version. A price's latest version may start only with the next
// period. Removed prices are left out.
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

// latestPricesOnMeterTx returns every price of the plan on the meter, removed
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

// latestPriceTx returns one price of the plan with its latest version.
func latestPriceTx(ctx context.Context, tx *sql.Tx, planID, priceID string) (priceRow, error) {
	return scanPriceRow(tx.QueryRowContext(ctx, `
		SELECT `+priceIdentityColumns+`, `+versionColumns+`
		FROM plan_prices p
		LEFT JOIN LATERAL (`+latestVersion+`) v ON true
		WHERE p.id = $1 AND p.plan_id = $2`, priceID, planID))
}

// WritePrice applies ch to the plan's prices (Store). The top of this file
// says when it takes effect.
func (s *PostgresStore) WritePrice(ctx context.Context, tenantID, planID string, ch PriceChange, fromNow bool, emit func(tx *sql.Tx, r PriceWrite) error) (PriceWrite, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return PriceWrite{}, err
	}
	defer postgres.Rollback(tx)

	// Lock the plan first, and the meter second (the new price's foreign key
	// locks it FOR KEY SHARE), so two writes cannot deadlock.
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

// WritePricesLockedTx applies the changes in order on tx, which must hold the
// plan's lock, and runs emit after each. On a used plan every version takes
// effect at one instant, so the changes apply together: from each
// subscriber's next period, or with fromNow inside the current periods too. A
// never-used plan takes them at once either way.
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
		// Record when the plan's latest from_now version takes effect. A
		// customer created on or moved to the plan reads it with the plan
		// locked (CreateOnPlanTx). The credit check of LiteLLM requests
		// (internal/gate) reads it without a lock, to see that prices
		// changed.
		if _, err := tx.ExecContext(ctx, `UPDATE plans SET latest_from_now_at = $2 WHERE id = $1`, planID, *at); err != nil {
			return nil, fmt.Errorf("record the from_now instant of plan %s: %w", planID, err)
		}
	}
	return out, nil
}

// writeOneTx checks one change and writes its version, which takes effect at
// `at`, or from the beginning of time when at is nil. fromNow marks it
// from_now.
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

// changedPriceTx reads the price that ch edits or removes, with its latest
// version. A removed price is not found, except for one case: a price removed
// from the next period can be removed again from now, while a subscription
// may still be billed for it (inForceTx). Its rate is then the last one it
// had.
//
// An edit from now is checked like an add (checkAdd). The price may have been
// added for the next period, so this can be the first time it counts in the
// current ones.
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

// addIdentityTx returns the price an add writes to: a removed price with the
// same meter and dimension_match, or a new one. The bool is true for a
// removed price that comes back. It refuses an add that checkAdd refuses.
func (s *PostgresStore) addIdentityTx(ctx context.Context, tx *sql.Tx, tenantID, planID string, ch PriceChange, fromNow bool) (priceRow, bool, error) {
	// Check that the meter is the caller's. A foreign key check ignores
	// row-level security, so the insert alone would accept another tenant's
	// meter, or one of the other mode.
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

// checkAdd checks match against rows, the plan's other prices on the meter.
// It returns 409 price_exists when a price has the same labels, and 409
// price_conflict when one ties with it: both could take an event, and neither
// would win.
//
// A removed price counts only when inForce holds it, which is only for a
// from_now write: a subscription may still be billed for that price in its
// current period. For any other write, the removal takes effect before the
// new version does. A removed price with the same labels never counts: the
// add brings it back.
func checkAdd(rows []priceRow, match map[string]string, inForce map[string]bool) error {
	for _, r := range rows {
		same := domain.SameMatch(r.price.DimensionMatch, match)
		if r.removed && (same || !inForce[r.price.ID]) {
			continue
		}
		if same {
			return errs.AlreadyExists("dimension_match", fmt.Sprintf(
				"%s already prices this meter with the same dimension_match. Edit that price instead.", r.name())).WithCode(errs.CodePriceExists)
		}
		if domain.PricesTie(r.price.DimensionMatch, match) {
			return errs.AlreadyExists("dimension_match", fmt.Sprintf(
				"%s could take the same events with the same number of labels, so neither would win. "+
					"Add a label to make one of them more specific, or give a shared label a different value.", r.name())).WithCode(errs.CodePriceConflict)
		}
	}
	return nil
}

// inForceOfTx is inForceTx for the removed prices in rows.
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

// inForceTx returns which of these removed prices (ids) an active
// subscription of the plan may still be billed for. A subscription's pin, the
// instant its period is priced at, is the later of its period's start and its
// own start. A price is returned when, for some subscription:
//   - the pin is before the removal: otherwise it can never be billed; and
//   - the price is not removed at the pin, or at a later version of it. A
//     later version matters when a period is closed late: the next period
//     then starts in the past, maybe after that version.
//
// A from_now version counts at every instant checked, because it applies
// inside a period even when it was saved after the pin. A price both added
// and removed after the pin is returned too, so an add may be refused for a
// tie that would not happen.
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

// lastRateTx returns the rate a removed price had. The answer to its removal,
// and the audit row, show it.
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

// insertPriceTx inserts a price without a version. created_at is the time of
// the insert, not of the transaction, so the prices of one request keep the
// order they were sent in (domain.ClaimOrder).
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

// nextVersionInstantTx returns when a version written now on a used plan
// takes effect: now, and at least 1 microsecond after the plan's latest
// version. Call it with the plan locked, so versions take effect in the order
// they are saved.
//
// It reads clock_timestamp(), not now(), which is when the transaction
// started: of two writes at once, the one saved last could get the earlier
// time and never apply.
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

type writtenVersion struct {
	id        string
	createdAt time.Time
}

// writeVersionTx writes a version of the price that takes effect at `at`.
// With a nil at, for a never-used plan, it replaces all the price's versions
// with one from the beginning of time.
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

// newPlanPricesTx adds the first prices of a plan created on tx, each with
// one version from the beginning of time. It checks them against each other
// (checkAdd).
func (s *PostgresStore) newPlanPricesTx(ctx context.Context, tx *sql.Tx, plan domain.Plan, adds []PriceChange) ([]domain.PlanPrice, error) {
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
		p, err := insertPriceTx(ctx, tx, plan.TenantID, plan.ID, ch.MeterID, ch.Match)
		if err != nil {
			return nil, err
		}
		v, err := writeVersionTx(ctx, tx, plan.TenantID, p.ID, nil, false, false, ch.Shape)
		if err != nil {
			return nil, err
		}
		p.PriceShape = ch.Shape
		p.UpdatedAt = v.createdAt
		p.VersionID = v.id
		byMeter[ch.MeterID] = append(byMeter[ch.MeterID], priceRow{price: p, inRequest: fmt.Sprintf("prices[%d]", i)})
		out = append(out, p)
	}
	return out, nil
}
