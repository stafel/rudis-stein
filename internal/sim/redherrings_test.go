package sim

import (
	"testing"

	"github.com/rudisstein/shop-sim/internal/emit"
)

// redHerringFamilies are the opt-in traps. They correlate with the incident and
// do not explain it, so a dataset that always carried them would teach a student
// to read noise as signal.
var redHerringFamilies = []string{
	"db.locks.waiting",
	"db.locks.waited_total",
	"node_load1",
	"node_memory_available_bytes",
	"node_network_receive_bytes_total",
	"shop.cache.hit_ratio",
}

// TestRedHerringsAreAbsentByDefault is the whole point of the gate: an
// unconfigured run must not contain a single sample of them. "Off" has to mean
// off, not "zero-valued" - a present series invites a query.
func TestRedHerringsAreAbsentByDefault(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	for _, name := range redHerringFamilies {
		if series := findSeries(rec, name, nil); len(series) > 0 {
			t.Fatalf("%s is present in a default run (%d samples)", name, len(series))
		}
	}
	// The DELETE histogram series is the other half of the trap.
	for _, m := range rec.metrics {
		if m.Name == "db.client.query.duration" && m.Attrs["db.operation.name"] == "DELETE" {
			t.Fatal("the DELETE latency series is present in a default run")
		}
	}
}

// TestRedHerringsAppearWhenAsked is the control: the trap has to work when it is
// enabled, or the flag is decoration.
func TestRedHerringsAppearWhenAsked(t *testing.T) {
	rec, _ := runScenario(t, runConfig{
		variant: "leak-to-field",
		nasty:   map[string]bool{"redherrings": true},
	})

	for _, name := range redHerringFamilies {
		if series := findSeries(rec, name, nil); len(series) < 10 {
			t.Fatalf("%s emitted %d samples with --nasty redherrings", name, len(series))
		}
	}
	deleteSeries := false
	for _, m := range rec.metrics {
		if m.Name == "db.client.query.duration" && m.Attrs["db.operation.name"] == "DELETE" {
			deleteSeries = true
		}
	}
	if !deleteSeries {
		t.Fatal("the DELETE latency series is missing with --nasty redherrings")
	}
}

// TestEveryRedHerringIsResolvable is what keeps the traps honest. A red herring
// that cannot be ruled out from the data that is always present is not a lesson,
// it is a dead end. Each one moves back when the event that caused it ends, while
// the incident does not.
func TestEveryRedHerringIsResolvable(t *testing.T) {
	rec, _ := runScenario(t, runConfig{
		variant: "leak-to-field",
		nasty:   map[string]bool{"redherrings": true},
	})

	// The real signal: the queue never drains, however the host metrics move.
	deferred := findSeries(rec, "postfix.qmgr.messages_deferred", nil)
	if len(deferred) == 0 || deferred[len(deferred)-1].Value == 0 {
		t.Fatal("the queue drained, so there is nothing to resolve against")
	}

	// Locks: they spike at the destructive command and are gone long before it ends.
	locks := findSeries(rec, "db.locks.waiting", nil)
	if len(locks) == 0 {
		t.Fatal("no lock series")
	}
	peak := maxValue(locks)
	if peak == 0 {
		t.Fatal("locks never spike, so the red herring carries no temptation")
	}
	if locks[len(locks)-1].Value != 0 {
		t.Fatalf("locks are still held (%.0f) at the end of the window", locks[len(locks)-1].Value)
	}

	// Host load: it falls back, the mail does not.
	load := findSeries(rec, "node_load1", nil)
	if len(load) == 0 || load[len(load)-1].Value >= maxValue(load) {
		t.Fatal("host load never recovers, so it cannot be ruled out")
	}

	// The cache: it tracks the 5xx rate instead of leading it, and returns.
	cache := findSeries(rec, "shop.cache.hit_ratio", nil)
	if len(cache) == 0 || cache[len(cache)-1].Value < 0.9 {
		t.Fatal("the cache hit ratio never recovers")
	}
	if minValue(cache) > 0.8 {
		t.Fatal("the cache never degrades, so the red herring is inert")
	}
}

func minValue(ms []emit.Metric) float64 {
	if len(ms) == 0 {
		return 0
	}
	v := ms[0].Value
	for _, m := range ms {
		if m.Value < v {
			v = m.Value
		}
	}
	return v
}
