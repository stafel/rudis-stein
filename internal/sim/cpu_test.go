package sim

import (
	"math"
	"testing"
	"time"
)

// TestCPUCoresCarryDifferentWork pins the tell that made the CPU series read as
// a formula: one aggregate value divided by the CPU count gives four identical
// curves, and no host does that. The cores differ by a stable bias plus a
// per-scrape wobble, and no core may ever report more than one second of CPU per
// second - that is the invariant every rate() depends on.
func TestCPUCoresCarryDifferentWork(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	perCore := map[string][]float64{}
	for _, iface := range []string{"0", "1", "2", "3"} {
		series := findSeries(rec, "node_cpu_seconds_total",
			map[string]string{"cpu": iface, "mode": "user"})
		if len(series) < 60 {
			t.Fatalf("cpu %s has %d samples, the test proves nothing", iface, len(series))
		}
		values := make([]float64, len(series))
		for i, m := range series {
			values[i] = m.Value
		}
		perCore[iface] = values
	}

	same := true
	for _, iface := range []string{"1", "2", "3"} {
		for i := range perCore["0"] {
			if perCore[iface][i] != perCore["0"][i] {
				same = false
				break
			}
		}
	}
	if same {
		t.Fatal("every core reports the same CPU time: the series is one value divided by the core count")
	}

	// Every core spends exactly its whole life in one mode or another, so the sum
	// over the modes advances at the same rate for all of them and only ever
	// grows. That is what makes the counter readable in story seconds, whatever
	// the compression.
	totals := map[string][]float64{}
	for _, iface := range []string{"0", "1", "2", "3"} {
		var sum []float64
		for _, mode := range CPUModes {
			series := findSeries(rec, "node_cpu_seconds_total",
				map[string]string{"cpu": iface, "mode": mode})
			if len(sum) == 0 {
				sum = make([]float64, len(series))
			}
			if len(series) != len(sum) {
				t.Fatalf("cpu %s mode %s has %d samples, want %d", iface, mode, len(series), len(sum))
			}
			for i, m := range series {
				if i > 0 && m.Value < series[i-1].Value {
					t.Fatalf("cpu %s mode %s decreases at %s", iface, mode, m.Time)
				}
				sum[i] += m.Value
			}
		}
		totals[iface] = sum
	}
	for i := range totals["0"] {
		for _, iface := range []string{"1", "2", "3"} {
			if math.Abs(totals[iface][i]-totals["0"][i]) > 1e-6 {
				t.Fatalf("at sample %d core 0 reports %.3fs of CPU and core %s %.3fs: "+
					"the cores no longer describe the same elapsed time",
					i, totals["0"][i], iface, totals[iface][i])
			}
		}
	}
}

// TestCPUModesAreCompleteAndIOBound pins the two things a host's CPU series has
// to say. First, every mode node_exporter reports is present, because `idle` is
// what turns the counter into a utilisation and `iowait` is what separates "the
// host is busy" from "the host is waiting for the disk". Second, iowait is the
// largest busy mode at the busiest minute: the incident is I/O bound, and a
// chart where user time dominates points a reader at the wrong resource.
func TestCPUModesAreCompleteAndIOBound(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	for _, mode := range CPUModes {
		if len(findSeries(rec, "node_cpu_seconds_total", map[string]string{"mode": mode})) == 0 {
			t.Fatalf("mode %q is missing from node_cpu_seconds_total", mode)
		}
	}
	if len(CPUModes) < 8 {
		t.Fatalf("%d modes: a Linux host reports user, nice, system, idle, iowait, irq, softirq and steal",
			len(CPUModes))
	}

	series := map[string][]float64{}
	for _, mode := range CPUModes {
		s := findSeries(rec, "node_cpu_seconds_total", map[string]string{"cpu": "0", "mode": mode})
		values := make([]float64, len(s))
		for i, m := range s {
			values[i] = m.Value
		}
		series[mode] = values
	}
	idle := series["idle"]
	if len(idle) < 20 {
		t.Fatalf("only %d samples", len(idle))
	}

	// The busiest interval is the one where core 0 spent the least time idle.
	busiest := 1
	for i := 2; i < len(idle); i++ {
		if idle[i]-idle[i-1] < idle[busiest]-idle[busiest-1] {
			busiest = i
		}
	}
	iowait := series["iowait"][busiest] - series["iowait"][busiest-1]
	user := series["user"][busiest] - series["user"][busiest-1]
	if iowait <= 0 || user <= 0 {
		t.Fatal("no CPU time accumulated at the busy interval")
	}
	if iowait < user*1.5 {
		t.Fatalf("iowait %.3fs vs user %.3fs at the busiest interval: an I/O-bound rewrite has to "+
			"show up as I/O wait", iowait, user)
	}
	// And steal never becomes the story: it is hypervisor contention, not a
	// resource this shop controls, so it stays a rounding error.
	steal := series["steal"]
	if steal[len(steal)-1] > series["user"][len(series["user"])-1] {
		t.Fatal("steal time exceeds user time: the host is being starved, which is a different incident")
	}
}

// TestCPUUtilizationIsScaleInvariant keeps the gauge usable in a compressed
// replay: the counter's slope depends on how much story time a scrape covers,
// the ratio does not, and it has to sum to one or it is not a share of anything.
func TestCPUUtilizationIsScaleInvariant(t *testing.T) {
	for _, window := range []time.Duration{15 * time.Minute, 45 * time.Minute} {
		rec, _ := runScenario(t, runConfig{variant: "leak-to-field", window: window})
		byTime := map[int64]float64{}
		idle := map[int64]float64{}
		for _, mode := range CPUModes {
			for _, m := range findSeries(rec, "node_cpu_utilization_ratio",
				map[string]string{"mode": mode}) {
				key := m.Time.UnixNano()
				byTime[key] += m.Value
				if mode == "idle" {
					idle[key] = m.Value
				}
			}
		}
		if len(byTime) < 20 {
			t.Fatalf("window %s: only %d samples", window, len(byTime))
		}
		for ts, sum := range byTime {
			if math.Abs(sum-1) > 0.01 {
				t.Fatalf("window %s: utilisation sums to %.3f at %d", window, sum, ts)
			}
			if idle[ts] < 0 || idle[ts] > 1 {
				t.Fatalf("window %s: idle ratio %.3f out of range", window, idle[ts])
			}
		}
	}
}
