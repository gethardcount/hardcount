package gate

import "testing"

// steadyFigure keeps a figure only when the customer's marks did not change
// while it was read. A period that closes during the read makes the figure
// read high, and a high reading would re-arm a warned customer.
func TestWarner_SteadyFigure(t *testing.T) {
	changed := func(w *world) {
		m := w.customers["acme"]
		m.Ledger += "."
		w.customers["acme"] = m
	}
	inGate(t, func(t *testing.T, w *world, _ *Service) {
		w.remaining = 5000
		w.onRead = func() { changed(w); w.remaining, w.onRead = 0, nil }
		f, ok, err := (&Warner{marks: w, figures: w}).steadyFigure(t.Context(), "t1", "acme")
		if err != nil || !ok || f.EstimatedRemainingCents != 0 || w.figures != 2 {
			t.Errorf("changed during the first read: %d left after %d reads (%v, %v), want 0 after 2", f.EstimatedRemainingCents, w.figures, ok, err)
		}
	})
	inGate(t, func(t *testing.T, w *world, _ *Service) {
		w.onRead = func() { changed(w) }
		if _, _, err := (&Warner{marks: w, figures: w}).steadyFigure(t.Context(), "t1", "acme"); err == nil || w.figures != maxReads {
			t.Errorf("changed under every read: %v after %d reads, want an error after %d", err, w.figures, maxReads)
		}
	})
}
