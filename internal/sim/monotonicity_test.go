package sim

import (
	"testing"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
)

// documentedResets are the only series allowed to fall: the backup restore
// rewinds the shop's own business counters, which is the data-loss lesson and
// not an instrumentation defect.
var documentedResets = map[string]bool{
	"shop.orders.completed": true,
	"shop.revenue.total":    true,
}

// TestCumulativeCountersNeverDecrease is the property a cumulative counter has
// by definition. A series that falls makes rate() and increase() produce
// garbage, and a student who checks monotonicity - a real Prometheus reflex -
// finds a counter going backwards in the healthy phase.
func TestCumulativeCountersNeverDecrease(t *testing.T) {
	for _, variant := range []string{"leak-to-field", "bounce-storm", "clean-run"} {
		rec, _ := runScenario(t, runConfig{variant: variant})

		last := map[string]float64{}
		seen := map[string]bool{}
		for _, m := range rec.metrics {
			if m.Instrument != model.Counter || documentedResets[m.Name] {
				continue
			}
			key := m.Name + "|" + attrString(m.Attrs)
			seen[key] = true
			if prev, ok := last[key]; ok && m.Value < prev {
				t.Fatalf("%s: counter %s fell from %.0f to %.0f at %s",
					variant, key, prev, m.Value, m.Time.Format("15:04:05"))
			}
			last[key] = m.Value
		}
		if len(seen) < 10 {
			t.Fatalf("%s: only %d counter series, the test would not prove anything", variant, len(seen))
		}
	}
}

// TestBidirectionalSeriesAreGauges keeps a value that is allowed to fall out of
// the counter families. `pending` is the classic case: it is the work the
// newsletter worker still has to hand over, so it drops to zero whenever a
// campaign finishes.
func TestBidirectionalSeriesAreGauges(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	var pending []emit.Metric
	for _, m := range rec.metrics {
		switch m.Name {
		case "newsletter.recipients":
			if m.Attrs["outcome"] == "pending" {
				t.Fatalf("pending is still an outcome of the counter family %s", m.Name)
			}
		case "newsletter.campaign.pending":
			pending = append(pending, m)
			if m.Instrument != model.Gauge {
				t.Fatalf("newsletter.campaign.pending is a %v; it falls by design", m.Instrument)
			}
		}
	}
	if len(pending) < 10 {
		t.Fatalf("newsletter.campaign.pending emitted %d points", len(pending))
	}
	// It must fall: the campaign hands its recipients over. It need not reach
	// zero, because a full spool blocks the worker and that is the incident.
	if maxValue(pending) <= 0 || pending[len(pending)-1].Value >= maxValue(pending) {
		t.Fatalf("the campaign gauge never drained: max %.0f, last %.0f",
			maxValue(pending), pending[len(pending)-1].Value)
	}
}
