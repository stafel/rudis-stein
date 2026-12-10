package sim

import (
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

// maxStep returns the largest single-step increase of a cumulative series.
func maxStep(rec *recorder, name string, attrs map[string]string) (peak, background float64) {
	var prev float64
	var steps []float64
	for _, m := range rec.metrics {
		if m.Name != name {
			continue
		}
		match := true
		for k, v := range attrs {
			if m.Attrs[k] != v {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		if d := m.Value - prev; d > 0 {
			steps = append(steps, d)
		}
		prev = m.Value
	}
	if len(steps) == 0 {
		return 0, 0
	}
	peak = steps[0]
	background = steps[0]
	for _, d := range steps {
		if d > peak {
			peak = d
		}
		if d > background && d < 100 {
			background = d
		}
	}
	return peak, background
}

// TestDestructiveStatementIsVisibleInMetrics is the preventive half of the
// exercise. The developer's DELETE is the one action an alert could have stopped
// before the shop died, so it has to be visible as a number: ordinary
// housekeeping deletes a row or two, and this one touches the whole campaign.
func TestDestructiveStatementIsVisibleInMetrics(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	peak, background := maxStep(rec, "db.client.rows_affected_total",
		map[string]string{"db.operation.name": "DELETE"})
	if peak == 0 {
		t.Fatal("no DELETE rows are reported at all")
	}
	if peak != 12400 {
		t.Fatalf("the destructive DELETE reports %.0f rows, want the whole campaign (12400)", peak)
	}
	// A threshold an operator could actually set has to separate the two.
	if background >= 100 {
		t.Fatalf("ordinary deletes reach %.0f rows: a threshold cannot separate them", background)
	}
	if peak < background*10 {
		t.Fatalf("peak %.0f is not an order of magnitude above the background %.0f", peak, background)
	}

	// The other statement kinds keep counting, so DELETE is a comparable series.
	for _, op := range []string{"SELECT", "INSERT", "UPDATE"} {
		if v, _ := lastValue(rec, "db.client.rows_affected_total",
			map[string]string{"db.operation.name": op}); v == 0 {
			t.Fatalf("%s affects no rows at all", op)
		}
	}
}

// TestQueryErrorsSeparateHealthyFromBroken keeps the error counter honest: a
// healthy database times out occasionally, and only a broken one resets
// connections. `syntax` is the control that must *not* move - a SQL syntax error
// is a deterministic bug, so a class that scales with an outage sends an on-call
// hunting for a bad migration during a disk-full incident.
func TestQueryErrorsSeparateHealthyFromBroken(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	timeouts, _ := lastValue(rec, "db.client.query.errors_total",
		map[string]string{"error.type": "timeout"})
	conn, _ := lastValue(rec, "db.client.query.errors_total",
		map[string]string{"error.type": "connection_reset"})
	syntax, _ := lastValue(rec, "db.client.query.errors_total",
		map[string]string{"error.type": "syntax"})

	if timeouts == 0 {
		t.Fatal("no background timeout at all: the healthy baseline cannot be compared against")
	}
	if conn <= timeouts*2 {
		t.Fatalf("%.0f connection resets do not stand out against %.0f background timeouts",
			conn, timeouts)
	}
	if syntax != 0 {
		t.Fatalf("%.0f syntax errors: the failure is a connection storm, not broken SQL", syntax)
	}
	// And the class is present, at zero, from the first scrape - so "no syntax
	// errors" is a statement the data supports instead of an absent series.
	series := findSeries(rec, "db.client.query.errors_total",
		map[string]string{"error.type": "syntax"})
	if len(series) < 100 {
		t.Fatalf("the syntax class has %d samples, so it only appears once it fires", len(series))
	}
	if series[0].Value != 0 {
		t.Fatalf("the syntax class starts at %.0f", series[0].Value)
	}
	// The healthiest control: a shop that never breaks has no failure classes.
	clean, _ := runScenario(t, runConfig{variant: "clean-run"})
	if v, ok := lastValue(clean, "db.client.query.errors_total",
		map[string]string{"error.type": "connection_reset"}); ok && v > 0 {
		t.Fatalf("clean-run reports %.0f connection resets", v)
	}
}

// TestPoolHasADenominatorAndALeadingIndicator covers the two things the pool
// series were missing: the limit it is read against, and the queue that grows
// before utilisation pins.
func TestPoolHasADenominatorAndALeadingIndicator(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	maxConns, ok := lastValue(rec, "db.client.connections.max", nil)
	if !ok || maxConns <= 0 {
		t.Fatal("the pool has no declared maximum, so utilisation is not expressible")
	}
	used, _ := lastValue(rec, "db.client.connections.usage", map[string]string{"state": "used"})
	if used > maxConns {
		t.Fatalf("used %.0f exceeds the declared maximum %.0f", used, maxConns)
	}

	waiting := findSeries(rec, "db.client.connections.waiting", nil)
	if len(waiting) < 10 {
		t.Fatal("no waiting series: pool saturation has no leading indicator")
	}
	first, last := waiting[0].Value, waiting[len(waiting)-1].Value
	if first < 0 || last <= first {
		t.Fatalf("waiting does not grow under pressure: %.0f -> %.0f", first, last)
	}
	if last >= maxConns {
		t.Logf("waiting %.0f at the end, against a pool of %.0f", last, maxConns)
	}
	_ = model.ServicePostgres
}
