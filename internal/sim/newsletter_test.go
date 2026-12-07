package sim

import (
	"math"
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

// TestNewsletterOutcomesPartitionTheCampaign is the property the exercise needs:
// the outcomes add up to the campaign, so a failure ratio can be formed from
// them. `sent` used to be a superset of the other outcomes, which doubled the
// sum and made every ratio meaningless.
func TestNewsletterOutcomesPartitionTheCampaign(t *testing.T) {
	cases := []struct {
		variant string
		blocked float64
		bounced float64
	}{
		{variant: "leak-to-field", blocked: 6700, bounced: 0},
		{variant: "bounce-storm", blocked: 0, bounced: 6700},
		{variant: "clean-run", blocked: 0, bounced: 0},
	}
	for _, tc := range cases {
		rec, _ := runScenario(t, runConfig{variant: tc.variant})

		outcomes := map[string]float64{}
		for _, m := range rec.metrics {
			switch m.Name {
			case "newsletter.recipients":
				outcomes[m.Attrs["outcome"]] = m.Value
			}
		}
		for _, gone := range []string{"sent", "pending"} {
			if _, ok := outcomes[gone]; ok {
				t.Fatalf("%s: %q is still an outcome of the counter family", tc.variant, gone)
			}
		}
		if got := outcomes["blocked"]; math.Abs(got-tc.blocked) > 0.5 {
			t.Fatalf("%s: blocked = %.3f, want %.0f", tc.variant, got, tc.blocked)
		}
		if got := outcomes["bounced"]; math.Abs(got-tc.bounced) > 0.5 {
			t.Fatalf("%s: bounced = %.3f, want %.0f", tc.variant, got, tc.bounced)
		}
		total := outcomes["blocked"] + outcomes["delivered"] + outcomes["bounced"]
		if math.Abs(total-12400) > 0.5 {
			t.Fatalf("%s: terminal outcomes sum to %.3f, want 12400 (%v)", tc.variant, total, outcomes)
		}
	}
}

// TestNewsletterFamilyIsOneInstrument stops the instrument type from drifting:
// the same family name may not carry both a counter and a gauge.
func TestNewsletterFamilyIsOneInstrument(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	kinds := map[string]map[model.Instrument]bool{}
	for _, m := range rec.metrics {
		if kinds[m.Name] == nil {
			kinds[m.Name] = map[model.Instrument]bool{}
		}
		kinds[m.Name][m.Instrument] = true
	}
	for name, set := range kinds {
		if len(set) > 1 {
			t.Fatalf("family %s carries more than one instrument type: %v", name, set)
		}
	}
}
