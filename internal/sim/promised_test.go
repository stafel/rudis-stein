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
