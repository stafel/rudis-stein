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
		// blocked is a range, not a number: how many refused messages fit in the
		// spool decides how many of the 6 700 recipients a 550 can stop, and the
		// spool is the constraint.
		blockedLo, blockedHi float64
		bouncedLo, bouncedHi float64
	}{
		{variant: "leak-to-field", blockedLo: 6500, blockedHi: 6700, bouncedLo: 0, bouncedHi: 0},
		{variant: "bounce-storm", blockedLo: 0, blockedHi: 0, bouncedLo: 6500, bouncedHi: 6700},
		{variant: "clean-run", blockedLo: 0, blockedHi: 0, bouncedLo: 0, bouncedHi: 0},
	}
	for _, tc := range cases {
		rec, _ := runScenario(t, runConfig{variant: tc.variant})

		outcomes := map[string]float64{}
		for _, m := range rec.metrics {
			switch m.Name {
			case "newsletter.recipients":
				outcomes[m.Attrs["outcome"]] = m.Value
			case "newsletter.campaign.pending":
				outcomes["pending"] = m.Value
			}
		}
		for _, gone := range []string{"sent"} {
			if _, ok := outcomes[gone]; ok {
				t.Fatalf("%s: %q is still an outcome of the counter family", tc.variant, gone)
			}
		}
		if _, ok := outcomes["pending"]; !ok {
			t.Fatalf("%s: no pending gauge, the partition cannot be checked", tc.variant)
		}
		if got := outcomes["blocked"]; got < tc.blockedLo || got > tc.blockedHi {
			t.Fatalf("%s: blocked = %.1f, want %.0f..%.0f", tc.variant, got, tc.blockedLo, tc.blockedHi)
		}
		if got := outcomes["bounced"]; got < tc.bouncedLo || got > tc.bouncedHi {
			t.Fatalf("%s: bounced = %.1f, want %.0f..%.0f", tc.variant, got, tc.bouncedLo, tc.bouncedHi)
		}
		// The four fates account for every recipient the campaign addressed,
		// including the ones the worker never got to hand over.
		total := outcomes["blocked"] + outcomes["delivered"] + outcomes["bounced"] + outcomes["pending"]
		if math.Abs(total-12400) > 1 {
			t.Fatalf("%s: fates sum to %.1f, want 12400 (%v)", tc.variant, total, outcomes)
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
