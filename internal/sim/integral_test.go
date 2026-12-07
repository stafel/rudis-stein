package sim

import (
	"math"
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

// TestCountersOfThingsAreIntegral is the invariant behind every increase() and
// sum_over_time() a student will write: a message, a recipient, an order and an
// SMTP attempt happen one at a time, so their cumulative totals are integers.
// A total of 6606.4451 recipients means a rate was published where a counter
// belongs, and the drift accumulates into every derived number.
func TestCountersOfThingsAreIntegral(t *testing.T) {
	for _, variant := range []string{"leak-to-field", "bounce-storm", "clean-run"} {
		rec, _ := runScenario(t, runConfig{variant: variant})

		fractional := map[string]int{}
		checked := map[string]bool{}
		for _, m := range rec.metrics {
			if m.Instrument != model.Counter || len(m.Unit) == 0 || m.Unit[0] != '{' {
				continue
			}
			checked[m.Name] = true
			if m.Value != math.Floor(m.Value) {
				fractional[m.Name]++
			}
		}
		if len(checked) < 6 {
			t.Fatalf("%s: only %d count families found, the test proves little", variant, len(checked))
		}
		for name, n := range fractional {
			t.Fatalf("%s: %s has %d fractional samples", variant, name, n)
		}
	}
}

// TestDurationsAndCurrencyKeepTheirFractions is the other half of the rule: the
// fix is about units, not about rounding everything. A CPU really does
// accumulate a fraction of a second per scrape, and CHF really has cents.
func TestDurationsAndCurrencyKeepTheirFractions(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	sawFractional := false
	for _, m := range rec.metrics {
		switch m.Name {
		case "node_cpu_seconds_total", "shop.revenue.total":
			if m.Value != math.Floor(m.Value) {
				sawFractional = true
			}
		}
	}
	if !sawFractional {
		t.Fatal("seconds and currency are integers now: the rule was applied to the wrong families")
	}
}

// TestNewsletterFatesStillPartition guards the interaction between rounding and
// the partition invariant: rounding the fates independently would leave the
// family a recipient or two short of the campaign, so `pending` is the remainder.
func TestNewsletterFatesStillPartition(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	// Last value of each series, not the sum over time: these are cumulative.
	var fates, pending float64
	for _, m := range rec.metrics {
		switch m.Name {
		case "newsletter.campaign.pending":
			pending = m.Value
		}
	}
	fates = 0
	last := map[string]float64{}
	for _, m := range rec.metrics {
		if m.Name == "newsletter.recipients" {
			last[m.Attrs["outcome"]] = m.Value
		}
	}
	for _, v := range last {
		fates += v
	}
	if got := fates + pending; got != 12400 {
		t.Fatalf("fates %.0f + pending %.0f = %.0f, want exactly 12400", fates, pending, got)
	}
}
