package sim

import (
	"strings"
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

// TestDeclaredCardinalityMatchesTheCapture keeps `plan` honest.
//
// `plan` decides whether a 4 GB VM survives a run, and it does so from the
// family registry: a family that declares four series and emits sixteen
// under-reports the volume by 4x, which is exactly what node_cpu_seconds_total
// did before it grew a `cpu` label. The registry is also the upper bound the
// answer key is written against, so an over-declaration is nearly as bad: it
// inflates the estimate until nobody believes it.
//
// The assertions are deliberately two-sided:
//   - every family emits no more series than it declares (the bug that matters),
//   - and no family declares an order of magnitude more than it emits (the bug
//     that erodes trust in the estimate).
func TestDeclaredCardinalityMatchesTheCapture(t *testing.T) {
	// Every declared series is one (service, name, attributes) tuple; a variant
	// that never reaches a status code simply produces fewer.
	declared := map[string]int{}
	for _, f := range model.Families() {
		declared[f.Name] += f.Cardinality
	}

	observed := map[string]map[string]bool{}
	perTick := map[int64]map[string]bool{}
	for _, variant := range []string{"leak-to-field", "clean-run", "bounce-storm"} {
		rec, _ := runScenario(t, runConfig{variant: variant})
		for _, m := range rec.metrics {
			key := m.Service + "\x00" + strings.Join(sortedKeys(m.Attrs), ",") +
				"\x00" + attrValues(m.Attrs)
			if observed[m.Name] == nil {
				observed[m.Name] = map[string]bool{}
			}
			observed[m.Name][key] = true

			tick := m.Time.UnixNano()
			if perTick[tick] == nil {
				perTick[tick] = map[string]bool{}
			}
			perTick[tick][m.Name+"\x00"+key] = true
		}
	}
	if len(observed) < 40 {
		t.Fatalf("only %d families observed, the test proves little", len(observed))
	}

	for name, series := range observed {
		limit, ok := declared[name]
		if !ok {
			t.Fatalf("%s is emitted but not declared in the family registry", name)
		}
		if len(series) > limit {
			t.Errorf("%s emits %d series but declares %d: `plan` under-reports the volume",
				name, len(series), limit)
		}
		if limit > 2*len(series)+2 {
			t.Errorf("%s declares %d series but only ever produced %d: the volume estimate is inflated",
				name, limit, len(series))
		}
	}

	// And the total: one scrape never carries more series than the registry
	// claims, which is what the VM-sizing arithmetic relies on.
	peak := 0
	for _, tick := range perTick {
		if len(tick) > peak {
			peak = len(tick)
		}
	}
	if peak > model.SeriesPerScrape() {
		t.Fatalf("a single scrape carried %d series, but SeriesPerScrape() declares %d",
			peak, model.SeriesPerScrape())
	}
	if model.SeriesPerScrape() > peak*2 {
		t.Fatalf("the registry declares %d series for a scrape that peaks at %d: the estimate is inflated",
			model.SeriesPerScrape(), peak)
	}
}

// attrValues renders an attribute map in key order, so two points of one series
// collapse together and two series never do.
func attrValues(attrs map[string]string) string {
	out := ""
	for _, k := range sortedKeys(attrs) {
		out += attrs[k] + ";"
	}
	return out
}
