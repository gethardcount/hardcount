package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/usage"
)

// TestUnpricedUsage_HourlyReport: the usage.unpriced webhook, run at chosen
// times.
//   - A run reports the hours that ended at least 5 minutes ago, by when
//     the usage arrived; each hour once, across runs and two servers. Each
//     mode keeps its own mark.
//   - The first report starts at the hour of the first row. Usage that
//     arrives after its hour was reported lands in the next span; a row
//     on the hour, in the span it starts. An hour with none sends nothing,
//     and after a pause one event covers every hour since the last.
//   - A line a price now takes is left out; a span with nothing else is
//     claimed with no event.
//   - A server clock ahead of the database's reports no further than the
//     database's time allows.
//
// Mutation: no margin → the run at 4 minutes past reports the hour. Move
// the mark without checking its old value → the stale claim succeeds. A
// span that takes its end → the hour with none sends the row on the hour.
// Do not move the mark when there is no event → the last event starts an
// hour early. Leave out the database's clock → the fast server sends.
func TestUnpricedUsage_HourlyReport(t *testing.T) {
	r := newLagRigBare(t, 0, WithInvoiceGrace(e2eGrace))
	tokens := r.newMeter("tokens")
	ai := r.planPricing("plan_ai", map[string]any{"meter_id": tokens, "dimension_match": map[string]any{"model": "m1"}})
	r.newSub(ai, lagP0)
	srv2 := NewServer(r.db, r.clk, nil)
	ctx := postgres.WithLivemode(context.Background(), true)

	h := lagP0.Add(2 * time.Hour)
	n := 0
	// arrive sends an event at at, and sets at as its arrival, which the
	// database's clock stamped.
	arrive := func(model string, ts, at time.Time, qty int64) {
		n++
		key := fmt.Sprint("e", n)
		r.postLabelled("tokens", key, ts, at, qty, map[string]any{"model": model})
		tx, err := r.db.BeginTx(ctx, postgres.TxBypass, "")
		if err != nil {
			t.Fatal(err)
		}
		defer postgres.Rollback(tx)
		if _, err := tx.Exec(`UPDATE usage_events SET ingested_at = $1 WHERE tenant_id = $2 AND idempotency_key = $3`, at, r.tenantID, key); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	seen := 0
	// run runs the report on each server at once, at h+at, and returns the
	// events it queued.
	run := func(at time.Duration, servers ...*Server) []map[string]any {
		t.Helper()
		r.clk.Set(h.Add(at))
		var wg sync.WaitGroup
		for _, s := range servers {
			wg.Go(func() {
				if _, errs := s.UnpricedReporter.ReportUnpricedUsage(ctx); len(errs) > 0 {
					t.Errorf("report at h+%v: %v", at, errs)
				}
			})
		}
		wg.Wait()
		var out []map[string]any
		for _, ev := range outboxEvents(t, r.db, r.tenantID) {
			if ev.Type == domain.EventUsageUnpriced {
				out = append(out, ev.Data["unpriced_usage"].(map[string]any))
			}
		}
		out, seen = out[seen:], len(out)
		return out
	}
	// want checks one event's span, and its one line's model and quantity.
	want := func(at time.Duration, got []map[string]any, from, to time.Duration, model, qty string) {
		t.Helper()
		if len(got) != 1 {
			t.Fatalf("run at h+%v: %d events, want 1: %v", at, len(got), got)
		}
		ev := got[0]
		lines := ev["lines"].([]any)
		l := lines[0].(map[string]any)
		gotFrom, _ := time.Parse(time.RFC3339, flowStr(ev, "from"))
		gotTo, _ := time.Parse(time.RFC3339, flowStr(ev, "to"))
		if !gotFrom.Equal(h.Add(from)) || !gotTo.Equal(h.Add(to)) ||
			len(lines) != 1 || l["labels"].(map[string]any)["model"] != model || flowStr(l, "quantity") != qty {
			t.Errorf("run at h+%v: %v, want from h+%v to h+%v, one line %s × %s", at, ev, from, to, model, qty)
		}
	}

	arrive("m2", h.Add(10*time.Minute), h.Add(10*time.Minute), 5)
	if got := run(time.Hour+4*time.Minute, r.srv); len(got) != 0 {
		t.Errorf("4 minutes after the hour: %v, want no event", got)
	}
	// Both servers run; one sends.
	want(65*time.Minute, run(65*time.Minute, r.srv, srv2), 0, time.Hour, "m2", "5")

	// A server that read the mark before it moved claims nothing.
	stale := func(was *time.Time) {
		ok, err := usage.NewPostgresStore(r.db).ClaimUnpricedReport(ctx, r.tenantID, was, h.Add(time.Hour), func(*sql.Tx) error { return nil })
		if ok || err != nil {
			t.Errorf("claim from %v after the mark moved: %v, %v; want false", was, ok, err)
		}
	}
	stale(nil)
	old := h
	stale(&old)
	if ok, err := usage.NewPostgresStore(r.db).ClaimUnpricedReport(postgres.WithLivemode(context.Background(), false), r.tenantID, nil, h.Add(time.Hour), nil); !ok || err != nil {
		t.Errorf("test mode's first claim: %v, %v; want true", ok, err)
	}

	// Sent at h+30m, it arrives after its hour was reported.
	arrive("m2", h.Add(30*time.Minute), h.Add(66*time.Minute), 7)
	if got := run(90*time.Minute, r.srv); len(got) != 0 {
		t.Errorf("the reported hour again: %v, want no event", got)
	}
	want(125*time.Minute, run(125*time.Minute, r.srv), time.Hour, 2*time.Hour, "m2", "7")
	// It arrives on the hour that ends the next span, so it is not in it.
	arrive("m2", h.Add(3*time.Hour), h.Add(3*time.Hour), 1)
	if got := run(185*time.Minute, r.srv); len(got) != 0 {
		t.Errorf("an hour with none: %v, want no event", got)
	}

	// A pause: one event from the last report.
	arrive("m2", h.Add(5*time.Hour), h.Add(310*time.Minute), 2)
	want(425*time.Minute, run(425*time.Minute, r.srv), 2*time.Hour, 7*time.Hour, "m2", "3")

	// m4 arrives, then a price takes it: the hour is claimed, with no event.
	arrive("m4", h.Add(430*time.Minute), h.Add(430*time.Minute), 4)
	r.must(http.MethodPost, "/v1/plans/"+ai+"/prices", h.Add(440*time.Minute), map[string]any{
		"meter_id": tokens, "dimension_match": map[string]any{"model": "m4"}, "unit_amount_cents": "1", "effective": "from_now",
	}, http.StatusCreated)
	if got := run(485*time.Minute, r.srv); len(got) != 0 {
		t.Errorf("only priced usage: %v, want no event", got)
	}
	arrive("m2", h.Add(490*time.Minute), h.Add(490*time.Minute), 6)
	want(545*time.Minute, run(545*time.Minute, r.srv), 8*time.Hour, 9*time.Hour, "m2", "6")

	// The server's clock is years ahead; the row arrives at the database's
	// time, within the hour that has not ended there.
	ahead := time.Now().AddDate(5, 0, 0)
	r.postLabelled("tokens", "ahead", h.Add(10*time.Hour), ahead, 1, map[string]any{"model": "m2"})
	if got := run(ahead.Sub(h), r.srv); len(got) != 0 {
		t.Errorf("a server clock ahead of the database's: %v, want no event", got)
	}
}
