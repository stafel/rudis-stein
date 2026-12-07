package sim

import (
	"testing"

	"github.com/rudisstein/shop-sim/internal/emit"
)

// TestOneSamplePerSeriesPerTimestamp enforces the invariant a time-series
// database relies on: within one scrape, a series appears at most once. Two
// points with the same labels and timestamp make every rate() ambiguous and are
// rejected outright by a real Prometheus, so the capture must never contain them.
//
// The usual cause is an internal grouping key that is finer than the emitted
// label set: distinct series collapse into one label set on the wire.
func TestOneSamplePerSeriesPerTimestamp(t *testing.T) {
	for _, variant := range []string{"leak-to-field", "bounce-storm", "clean-run"} {
		rec, _ := runScenario(t, runConfig{variant: variant})

		type key struct {
			// The resource is part of a series' identity: Prometheus gets it from
			// job/instance, the warehouse from the service column.
			service string
			name    string
			attrs   string
			at      int64
		}
		seen := map[key]int{}
		for _, m := range rec.metrics {
			k := key{m.Service, m.Name, attrString(m.Attrs), m.Time.UnixNano()}
			seen[k]++
			if seen[k] > 1 {
				t.Fatalf("%s: %s%s has %d samples at %s; the internal key is finer "+
					"than the emitted labels", variant, m.Name, attrString(m.Attrs),
					seen[k], m.Time.Format("15:04:05"))
			}
		}
	}
}

// TestClientLatencyKeepsItsStatusDimension pins the fix for the duplicate above:
// the latency histogram is grouped by upstream *and* status, so the status has
// to be part of the label set. Without it, a failing upstream looks the same as
// a healthy one and the points collide.
func TestClientLatencyKeepsItsStatusDimension(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	statuses := map[string]bool{}
	var series []emit.Metric
	for _, m := range rec.metrics {
		if m.Name != "http.client.request.duration" {
			continue
		}
		series = append(series, m)
		if m.Attrs["http.response.status_code"] == "" {
			t.Fatalf("client latency point without a status: %v", m.Attrs)
		}
		statuses[m.Attrs["http.response.status_code"]] = true
	}
	if len(series) == 0 {
		t.Fatal("shop-api emitted no client latency")
	}
	if !statuses["500"] {
		t.Fatalf("the 5xx dimension of client latency is missing: %v", statuses)
	}
}
