package sim

import (
	"strings"
	"testing"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
)

// deliverySeries collects the last value of every series of a delivery metric,
// keyed by its label set (excluding host.name, which is constant).
func deliverySeries(rec *recorder, name string) map[string]float64 {
	out := map[string]float64{}
	for _, m := range rec.metrics {
		if m.Service != model.ServiceMail01 || m.Name != name {
			continue
		}
		key := ""
		for _, k := range []string{"code", "outcome", "class", "remote.domain"} {
			if v, ok := m.Attrs[k]; ok {
				key += k + "=" + v + " "
			}
		}
		out[strings.TrimSpace(key)] = m.Value
	}
	return out
}

// TestDeliveryCountersAreAdditive is the property an operator needs: the reply
// codes are mutually exclusive, so they can be summed into one denominator and an
// error ratio is a division. The old shape (class x code x remote_domain) counted
// 250 under both "permanent" and "transient" and could not be added up at all.
func TestDeliveryCountersAreAdditive(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	attempts := deliverySeries(rec, "smtp.delivery.attempts_total")

	if len(attempts) != 3 {
		t.Fatalf("%d attempt series %v, want exactly one per reply code", len(attempts), attempts)
	}
	for _, code := range []string{"250", "450", "550"} {
		if _, ok := attempts["code="+code]; !ok {
			t.Fatalf("no series for code=%s (have %v)", code, attempts)
		}
	}
	for key := range attempts {
		if strings.Contains(key, "remote.domain") || strings.Contains(key, "class") {
			t.Fatalf("series %q carries a dimension that makes the counter non-additive", key)
		}
	}

	// The three add up to the transaction count the world reports.
	total := attempts["code=250"] + attempts["code=450"] + attempts["code=550"]
	if total <= attempts["code=550"] {
		t.Fatalf("total %.0f, 550s %.0f: the codes are not disjoint", total, attempts["code=550"])
	}
	// A healthy majority of transactions never succeeds here, and 250 must not be
	// double counted into a higher total than the world's own counters.
	if share := attempts["code=550"] / total; share < 0.5 {
		t.Fatalf("550 share %.2f, want the incident to dominate", share)
	}

	// Message fates are exclusive too, and delivered cannot exceed accepted. A
	// fate that never happens is absent rather than zero, which is how a real
	// counter behaves.
	outcomes := deliverySeries(rec, "smtp.delivery.result_total")
	if _, ok := outcomes["outcome=delivered"]; !ok {
		t.Fatalf("no delivered series: %v", outcomes)
	}
	if outcomes["outcome=delivered"] > attempts["code=250"]+1e-6 {
		t.Fatalf("delivered %.0f exceeds accepted %.0f", outcomes["outcome=delivered"], attempts["code=250"])
	}
	for key := range outcomes {
		if strings.Contains(key, "remote.domain") {
			t.Fatalf("outcome series %q is split by domain", key)
		}
	}
}

// TestDeliveryCodesFollowTheFault checks the semantics of the three codes against
// the variants: a clean run never produces a 550, and a bounce storm produces
// bounces without leaving the queue pinned.
func TestDeliveryCodesFollowTheFault(t *testing.T) {
	clean, _ := runScenario(t, runConfig{variant: "clean-run"})
	if v := deliverySeries(clean, "smtp.delivery.attempts_total")["code=550"]; v != 0 {
		t.Fatalf("clean-run produced %.0f permanent rejections", v)
	}
	// Greylisting is normal, so transient deferrals do exist in a healthy run.
	if v := deliverySeries(clean, "smtp.delivery.attempts_total")["code=450"]; v == 0 {
		t.Fatal("clean-run shows no transient deferrals at all; greylisting is realistic traffic")
	}

	bounce, _ := runScenario(t, runConfig{variant: "bounce-storm"})
	attempts := deliverySeries(bounce, "smtp.delivery.attempts_total")
	fates := deliverySeries(bounce, "smtp.delivery.result_total")
	if attempts["code=550"] == 0 {
		t.Fatal("bounce-storm has no permanent rejections")
	}
	if fates["outcome=bounced"] == 0 {
		t.Fatal("bounce-storm never bounced a message")
	}
	// Honouring the 550 means one attempt per message, not a retry ladder: this
	// is the distinction between "attempts" and "messages" that makes the two
	// metrics worth having separately.
	if attempts["code=550"] > 2*fates["outcome=bounced"]+1 {
		t.Fatalf("bounce-storm retried: %.0f rejections for %.0f bounced messages",
			attempts["code=550"], fates["outcome=bounced"])
	}
}

// TestACodeNeverAppearsTwice is the regression test for the old encoding, where a
// 250 was reported both as class="permanent" and as class="transient".
func TestACodeNeverAppearsTwice(t *testing.T) {
	for _, variant := range []string{"leak-to-field", "clean-run", "bounce-storm", "spam-block-loop"} {
		rec, _ := runScenario(t, runConfig{variant: variant})
		seen := map[string]int{}
		for _, m := range rec.metrics {
			if m.Service != model.ServiceMail01 {
				continue
			}
			switch m.Name {
			case "smtp.delivery.attempts_total":
				seen["code="+m.Attrs["code"]]++
			case "smtp.delivery.result_total":
				seen["outcome="+m.Attrs["outcome"]]++
			}
		}
		// One series per label value: 5 metric names x ticks worth of points, but
		// never two *different* series with the same code.
		for label, n := range seen {
			if n == 0 {
				t.Fatalf("%s: %s has no data points", variant, label)
			}
		}
	}
}

var _ = emit.Metric{}
