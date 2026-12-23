package pricing

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// memStore is an in-memory Store for the service and handler tests. It
// models what those layers rely on: ids, tenant scoping and the write each
// call asks for. The plan price chokepoint's locks, "used", the tie check
// and the version rules live in SQL and are tested against Postgres
// (internal/api/plan_prices_*_e2e_test.go, price_store_integration_test.go).
type memStore struct {
	meters map[string]domain.Meter
	plans  map[string]domain.Plan
	prices map[string]domain.PlanPrice // by price id
	// used is what PlanUsed answers per plan id.
	used map[string]bool
	// writes records every price change WritePrice was handed.
	writes []PriceChange
}

func newMemStore() *memStore {
	return &memStore{
		meters: map[string]domain.Meter{},
		plans:  map[string]domain.Plan{},
		prices: map[string]domain.PlanPrice{},
		used:   map[string]bool{},
	}
}

func (m *memStore) CreateMeter(_ context.Context, tenantID string, meter domain.Meter, emit func(*sql.Tx, domain.Meter) error) (domain.Meter, error) {
	for _, existing := range m.meters {
		if existing.TenantID == tenantID && existing.EventName == meter.EventName {
			return domain.Meter{}, fmt.Errorf("%w: meter event_name %q", errs.ErrAlreadyExists, meter.EventName)
		}
	}
	meter.ID = fmt.Sprintf("hc_mtr_%d", len(m.meters)+1)
	meter.TenantID = tenantID
	m.meters[meter.ID] = meter
	if emit != nil {
		return meter, emit(nil, meter)
	}
	return meter, nil
}

func (m *memStore) CreateMeterTx(ctx context.Context, _ *sql.Tx, tenantID string, meter domain.Meter) (domain.Meter, error) {
	return m.CreateMeter(ctx, tenantID, meter, nil)
}

func (m *memStore) GetMeter(_ context.Context, tenantID, id string) (domain.Meter, error) {
	meter, ok := m.meters[id]
	if !ok || meter.TenantID != tenantID {
		return domain.Meter{}, errs.ErrNotFound
	}
	return meter, nil
}

func (m *memStore) GetMeterByEventName(_ context.Context, tenantID, eventName string) (domain.Meter, error) {
	for _, meter := range m.meters {
		if meter.TenantID == tenantID && meter.EventName == eventName {
			return meter, nil
		}
	}
	return domain.Meter{}, errs.ErrNotFound
}

func (m *memStore) GetMeterByEventNameTx(_ context.Context, _ *sql.Tx, eventName string) (domain.Meter, error) {
	for _, meter := range m.meters {
		if meter.EventName == eventName {
			return meter, nil
		}
	}
	return domain.Meter{}, errs.ErrNotFound
}

// window is one page of a fake's rows, as LIMIT/OFFSET would cut it.
func window[T any](all []T, limit, offset int) []T {
	if offset >= len(all) {
		return nil
	}
	return all[offset:min(offset+limit, len(all))]
}

func (m *memStore) ListMetersPage(_ context.Context, tenantID string, limit, offset int) ([]domain.Meter, int, error) {
	var all []domain.Meter
	for _, meter := range m.meters {
		if meter.TenantID == tenantID {
			all = append(all, meter)
		}
	}
	return window(all, limit, offset), len(all), nil
}

// UpdateMeterAudited runs the write and emit, and rolls the write back when
// emit fails, as the aborted transaction would. The real coupling is pinned
// against Postgres in intx_audit_integration_test.go.
func (m *memStore) UpdateMeterAudited(_ context.Context, tenantID, id string, name, unit *string, emit func(tx *sql.Tx, out domain.Meter) error) (domain.Meter, error) {
	before, ok := m.meters[id]
	if !ok || before.TenantID != tenantID {
		return domain.Meter{}, errs.ErrNotFound
	}
	meter := before
	if name != nil {
		meter.Name = *name
	}
	if unit != nil {
		meter.Unit = *unit
	}
	m.meters[id] = meter
	if emit != nil {
		if err := emit(nil, meter); err != nil {
			m.meters[id] = before
			return domain.Meter{}, fmt.Errorf("audit emission: %w", err)
		}
	}
	return meter, nil
}

func (m *memStore) createPlan(tenantID string, p domain.Plan) (domain.Plan, error) {
	for _, existing := range m.plans {
		if existing.TenantID == tenantID && existing.Code == p.Code {
			return domain.Plan{}, fmt.Errorf("%w: plan code %q", errs.ErrAlreadyExists, p.Code)
		}
	}
	p.ID = fmt.Sprintf("hc_pln_%d", len(m.plans)+1)
	p.TenantID = tenantID
	m.plans[p.ID] = p
	return p, nil
}

func (m *memStore) CreatePlanWithPrices(ctx context.Context, tenantID string, p domain.Plan, adds []PriceChange, emit func(*sql.Tx, domain.Plan, []domain.PlanPrice) error) (domain.Plan, []domain.PlanPrice, error) {
	created, prices, err := m.CreatePlanWithPricesTx(ctx, nil, tenantID, p, adds)
	if err == nil && emit != nil {
		err = emit(nil, created, prices)
	}
	return created, prices, err
}

func (m *memStore) CreatePlanWithPricesTx(_ context.Context, _ *sql.Tx, tenantID string, p domain.Plan, adds []PriceChange) (domain.Plan, []domain.PlanPrice, error) {
	created, err := m.createPlan(tenantID, p)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	out := make([]domain.PlanPrice, 0, len(adds))
	for _, ch := range adds {
		out = append(out, m.insertPrice(tenantID, created.ID, ch))
	}
	return created, out, nil
}

func (m *memStore) GetPlan(_ context.Context, tenantID, id string) (domain.Plan, error) {
	p, ok := m.plans[id]
	if !ok || p.TenantID != tenantID {
		return domain.Plan{}, errs.ErrNotFound
	}
	return p, nil
}

// GetPlanTx finds the plan in any tenant: the fake has no transaction to name
// one, so a test of what a transaction sees needs the real store.
func (m *memStore) GetPlanTx(_ context.Context, _ *sql.Tx, id string) (domain.Plan, error) {
	return m.GetPlan(context.Background(), m.plans[id].TenantID, id)
}

// PlanCodesTx returns every tenant's, for the same reason.
func (m *memStore) PlanCodesTx(context.Context, *sql.Tx) ([]string, error) {
	var out []string
	for _, p := range m.plans {
		out = append(out, p.Code)
	}
	return out, nil
}

func (m *memStore) ListPlansPage(_ context.Context, tenantID string, limit, offset int) ([]domain.Plan, int, error) {
	var all []domain.Plan
	for _, p := range m.plans {
		if p.TenantID == tenantID {
			all = append(all, p)
		}
	}
	return window(all, limit, offset), len(all), nil
}

func (m *memStore) UpdatePlan(_ context.Context, tenantID, id string, guard func(locked domain.Plan) (domain.Plan, error), emit func(*sql.Tx, domain.Plan, *domain.Plan) error) (domain.Plan, error) {
	p, ok := m.plans[id]
	if !ok || p.TenantID != tenantID {
		return domain.Plan{}, errs.ErrNotFound
	}
	next, err := guard(p)
	if err != nil {
		return domain.Plan{}, err
	}
	var lost *domain.Plan
	if next.DefaultForNewCustomers && !p.DefaultForNewCustomers {
		lost = m.clearDefault(tenantID)
	}
	m.plans[id] = next
	if emit != nil {
		return next, emit(nil, next, lost)
	}
	return next, nil
}

func (m *memStore) MakeDefaultTx(_ context.Context, _ *sql.Tx, planID string) (*domain.Plan, error) {
	p, ok := m.plans[planID]
	if !ok {
		return nil, errs.ErrNotFound
	}
	lost := m.clearDefault(p.TenantID)
	p.DefaultForNewCustomers = true
	m.plans[planID] = p
	return lost, nil
}

// clearDefault takes the default role from the tenant's plan that has it.
func (m *memStore) clearDefault(tenantID string) *domain.Plan {
	for id, p := range m.plans {
		if p.TenantID == tenantID && p.DefaultForNewCustomers {
			p.DefaultForNewCustomers = false
			m.plans[id] = p
			return &p
		}
	}
	return nil
}

func (m *memStore) PlanUsed(_ context.Context, _, planID string) (bool, error) {
	return m.used[planID], nil
}

// PlanPriceList returns nil: no recipe makes a plan in the memory store.
func (m *memStore) PlanPriceList(context.Context, string, string) (*domain.PlanPriceList, error) {
	return nil, nil
}

func (m *memStore) PlanUsedTx(_ context.Context, _ *sql.Tx, planID string) (bool, error) {
	return m.used[planID], nil
}

// LatestPricesTx keeps no removed prices, so it returns the plan's prices.
func (m *memStore) LatestPricesTx(_ context.Context, _ *sql.Tx, planID string) ([]domain.PlanPriceLatest, error) {
	var out []domain.PlanPriceLatest
	for _, p := range m.prices {
		if p.PlanID == planID {
			out = append(out, domain.PlanPriceLatest{PlanPrice: p})
		}
	}
	return out, nil
}

func (m *memStore) insertPrice(tenantID, planID string, ch PriceChange) domain.PlanPrice {
	p := domain.PlanPrice{
		ID: fmt.Sprintf("hc_prc_%d", len(m.prices)+1), TenantID: tenantID, PlanID: planID,
		MeterID: ch.MeterID, DimensionMatch: ch.Match, PriceShape: ch.Shape,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if p.DimensionMatch == nil {
		p.DimensionMatch = map[string]string{}
	}
	m.prices[p.ID] = p
	return p
}

// WritePrice records the change and applies it to the in-memory price. It
// answers "now" or "next_period" from used.
func (m *memStore) WritePrice(_ context.Context, tenantID, planID string, ch PriceChange, _ bool, emit func(tx *sql.Tx, r PriceWrite) error) (PriceWrite, error) {
	if p, ok := m.plans[planID]; !ok || p.TenantID != tenantID {
		return PriceWrite{}, errs.NotFound("plan")
	}
	m.writes = append(m.writes, ch)
	out := PriceWrite{Effective: EffectiveNow, Removed: ch.Op == PriceRemove}
	if m.used[planID] {
		out.Effective = EffectiveNextPeriod
	}
	switch ch.Op {
	case PriceAdd:
		out.Price = m.insertPrice(tenantID, planID, ch)
	default:
		p, ok := m.prices[ch.PriceID]
		if !ok || p.PlanID != planID {
			return PriceWrite{}, errs.NotFound("price")
		}
		before := p.PriceShape
		out.Before = &before
		if ch.Op == PriceEdit {
			p.PriceShape = ch.Shape
			m.prices[p.ID] = p
		} else {
			delete(m.prices, p.ID)
		}
		out.Price = p
	}
	if emit != nil {
		if err := emit(nil, out); err != nil {
			return PriceWrite{}, fmt.Errorf("audit emission: %w", err)
		}
	}
	return out, nil
}

// LockPlanTx and WritePricesLockedTx are never reached: their caller, the
// price list update, needs a real *sql.Tx.
func (m *memStore) LockPlanTx(context.Context, *sql.Tx, string) (domain.Plan, error) {
	return domain.Plan{}, errs.ErrNotFound
}

func (m *memStore) WritePricesLockedTx(context.Context, *sql.Tx, string, string, []PriceChange, bool, func(*sql.Tx, PriceWrite) error) ([]PriceWrite, error) {
	return nil, errs.ErrNotFound
}

func (m *memStore) ListPrices(_ context.Context, tenantID string, planIDs []string) (map[string][]domain.PlanPrice, error) {
	want := map[string]bool{}
	for _, id := range planIDs {
		want[id] = true
	}
	out := map[string][]domain.PlanPrice{}
	for _, p := range m.prices {
		if p.TenantID == tenantID && want[p.PlanID] {
			out[p.PlanID] = append(out[p.PlanID], p)
		}
	}
	return out, nil
}

func (m *memStore) PlanPricesFrom(ctx context.Context, tenantID, planID string, _, _ time.Time) (domain.PricesFromPin, error) {
	byPlan, err := m.ListPrices(ctx, tenantID, []string{planID})
	if err != nil {
		return domain.PricesFromPin{}, err
	}
	domain.ClaimOrder(byPlan[planID])
	return domain.PricesFromPin{AtPin: byPlan[planID]}, nil
}

func (m *memStore) LatestFromNow(context.Context, string, string, time.Time) (time.Time, error) {
	return time.Time{}, nil
}

func (m *memStore) LatestFromNowTx(context.Context, *sql.Tx, string, time.Time) (time.Time, error) {
	return time.Time{}, nil
}

// seedPlanWithPrice is a plan and one per_unit price on a fresh meter of the
// tenant, for tests that need a price to point at.
func seedPlanWithPrice(m *memStore, tenantID string) (domain.Plan, domain.PlanPrice) {
	meter, _ := m.CreateMeter(context.Background(), tenantID, domain.Meter{EventName: fmt.Sprintf("m%d", len(m.meters)+1), Name: "M"}, nil)
	plan, _ := m.createPlan(tenantID, domain.Plan{Code: fmt.Sprintf("p%d", len(m.plans)+1), Name: "P", Currency: "USD", Status: domain.PlanActive})
	price := m.insertPrice(tenantID, plan.ID, PriceChange{Op: PriceAdd, MeterID: meter.ID, Shape: domain.PriceShape{}})
	return plan, price
}
