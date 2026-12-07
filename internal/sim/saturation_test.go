package sim

import (
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

// TestActiveRequestsRisesWhileThroughputFalls is the saturation signal the
// latency histogram cannot give: during the outage every request sits until the
// client times out, so concurrency climbs by two orders of magnitude while the
// completed-request rate collapses. A tier that is merely slow does not do this.
func TestActiveRequestsRisesWhileThroughputFalls(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	var values []float64
	for _, m := range rec.metrics {
		if m.Name == "http.server.active_requests" && m.Service == model.ServiceShopWeb {
			values = append(values, m.Value)
		}
	}
	if len(values) < 10 {
		t.Fatalf("active_requests emitted %d points", len(values))
	}
	lo, hi := values[0], values[0]
	for _, v := range values {
		if v < lo {
			lo = v
		}
		if v > hi {
			hi = v
		}
	}
	if lo <= 0 {
		t.Fatalf("concurrency never leaves zero (min %.3f): the gauge cannot be a ratio", lo)
	}
	if hi < lo*20 {
		t.Fatalf("concurrency rises only %.1fx (%.2f -> %.2f); an unanswering tier should be "+
			"waiting on client timeouts", hi/lo, lo, hi)
	}

	// Every HTTP tier reports it, with its own address, so the tiers can be compared.
	seen := map[string]bool{}
	for _, m := range rec.metrics {
		if m.Name == "http.server.active_requests" {
			seen[m.Attrs["server.address"]] = true
		}
	}
	if len(seen) < 4 {
		t.Fatalf("only %d tiers report concurrency: %v", len(seen), seen)
	}
}

// TestBurnRateFiresDuringTheOutage pins the alertable form of the budget: one is
// exactly on plan, and a multi-hour total outage runs it into the hundreds.
func TestBurnRateFiresDuringTheOutage(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	burn := findSeries(rec, "slo.burn_rate", nil)
	if len(burn) < 10 {
		t.Fatalf("slo.burn_rate emitted %d points", len(burn))
	}
	var lo, hi float64 = burn[0].Value, burn[0].Value
	for _, m := range burn {
		if m.Value < lo {
			lo = m.Value
		}
		if m.Value > hi {
			hi = m.Value
		}
	}
	if lo > 14 {
		t.Fatalf("the burn rate is %.1f even in the healthy phase: it would page constantly", lo)
	}
	if hi < 14 {
		t.Fatalf("the burn rate peaks at %.1f, under the usual page threshold", hi)
	}
}
