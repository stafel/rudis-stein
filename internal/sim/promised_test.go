package sim

import (
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

// TestPromisedButAbsentFamiliesExist pins the families the documentation names
// for this incident: a batch-job duration, a CI failure counter and the SLO the
// burn-rate alarm fires from. An exercise that asks a student to alert on a
// metric the dataset does not contain is unfixable by the student.
func TestPromisedButAbsentFamiliesExist(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	want := []string{
		"newsletter.job.duration",
		"delivery.build.failures",
		"delivery.pipeline.duration",
		"slo.error_budget.remaining",
	}
	seen := map[string]bool{}
	for _, m := range rec.metrics {
		seen[m.Name] = true
	}
	for _, name := range want {
		if !seen[name] {
			t.Fatalf("%s is promised by the documentation but never emitted", name)
		}
	}

	// The blocked outcome is the one that describes this incident: the spool
	// stopped the worker before the campaign finished.
	blocked := false
	for _, m := range rec.metrics {
		if m.Name == "newsletter.job.duration" && m.Attrs["outcome"] == "blocked" {
			blocked = true
		}
	}
	if !blocked {
		t.Fatal("the batch job never reports the blocked outcome")
	}
	if _, ok := lastValue(rec, "delivery.build.failures", nil); !ok {
		t.Fatal("no failed pipeline is counted")
	}
	budget := findSeries(rec, "slo.error_budget.remaining", nil)
	if len(budget) == 0 {
		t.Fatal("no error budget")
	}
	if budget[len(budget)-1].Value != 0 {
		t.Fatalf("the error budget is still at %.2f after a 100%% 5xx outage", budget[len(budget)-1].Value)
	}
	_ = model.ServiceDelivery
}

// TestErrorBudgetSeparatesHealthyFromBurning is the property the series exists
// for. A budget that is already empty before anything happens is a dead signal:
// it cannot tell a quiet period from an outage, so no burn-rate alarm could
// ever fire on it. Two things make it alive: the healthy 5xx baseline sits well
// inside the objective, and the share is measured over a window rather than
// cumulatively from the first sample.
func TestErrorBudgetSeparatesHealthyFromBurning(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	budget := findSeries(rec, "slo.error_budget.remaining", nil)
	if len(budget) < 10 {
		t.Fatalf("error budget emitted %d points", len(budget))
	}
	values := make([]float64, len(budget))
	for i, m := range budget {
		values[i] = m.Value
	}
	peak := values[0]
	for _, v := range values {
		if v > peak {
			peak = v
		}
	}
	if peak < 0.9 {
		t.Fatalf("the budget never gets above %.2f: the healthy error rate is not inside the objective",
			peak)
	}

	// It has to drain, and it has to drain during the outage rather than from
	// the first sample.
	firstZero := -1
	for i, v := range values {
		if v == 0 {
			firstZero = i
			break
		}
	}
	if firstZero < 0 {
		t.Fatal("the outage never spends the budget, so no burn-rate alarm would fire")
	}
	if firstZero < len(values)/2 {
		t.Fatalf("the budget is empty by sample %d of %d: it starts exhausted",
			firstZero, len(values))
	}
	if values[len(values)-1] != 0 {
		t.Fatalf("the budget is still at %.2f after a total outage", values[len(values)-1])
	}
}
