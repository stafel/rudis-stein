package sim

import (
	"testing"
)

// TestQueueHeadlineIsNotZero keeps the worst misleading signal out of the
// dataset: a metric named "messages" that reads 0 while thousands of messages
// are stuck makes an on-call conclude that mail is fine.
func TestQueueHeadlineIsNotZero(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	total := findSeries(rec, "postfix.qmgr.messages", nil)
	deferred := findSeries(rec, "postfix.qmgr.messages_deferred", nil)
	if len(total) == 0 || len(deferred) == 0 {
		t.Fatal("the queue series are missing")
	}
	if len(total) != len(deferred) {
		t.Fatalf("the queue series are not aligned: %d vs %d", len(total), len(deferred))
	}
	for i := range total {
		if total[i].Value < deferred[i].Value {
			t.Fatalf("at %s the queue reports %.0f but %0.f are deferred",
				total[i].Time.Format("15:04:05"), total[i].Value, deferred[i].Value)
		}
	}
	peak := maxValue(total)
	if peak < 1000 {
		t.Fatalf("the queue never rose above %.0f, the incident is invisible in it", peak)
	}
}

// TestQueueAgeGrows is the alerting signal the exercise asks for: the age of the
// oldest message, which says how long the queue has been stuck, not how big it is.
func TestQueueAgeGrows(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	age := findSeries(rec, "postfix.qmgr.queue_age_seconds", nil)
	if len(age) < 10 {
		t.Fatalf("queue age emitted %d points", len(age))
	}
	if age[0].Value != 0 {
		t.Fatalf("the queue age starts at %.0f, it should be zero on a clear queue", age[0].Value)
	}
	last := age[len(age)-1].Value
	if last < 24*3600 {
		t.Fatalf("the queue age ends at %.0fs, want days: the outage began on Saturday", last)
	}
	for i := 1; i < len(age); i++ {
		if age[i].Value < 0 {
			t.Fatalf("negative queue age at %s", age[i].Time)
		}
	}
}

// TestHostMetricsLookLikeNodeExporter pins the shape that decides whether these
// series can be joined with the cluster's own node_exporter: one series per cpu
// and mode, one per filesystem, and no per-process label the process collector
// could not produce.
func TestHostMetricsLookLikeNodeExporter(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	modes := map[string]bool{}
	cpus := map[string]bool{}
	for _, m := range rec.metrics {
		if m.Name != "node_cpu_seconds_total" {
			continue
		}
		modes[m.Attrs["mode"]] = true
		cpus[m.Attrs["cpu"]] = true
		if m.Attrs["cpu"] == "" {
			t.Fatal("node_cpu_seconds_total without a cpu label")
		}
		if m.Attrs["mode"] == "" {
			t.Fatal("node_cpu_seconds_total without a mode label")
		}
	}
	if len(modes) < 3 || !modes["idle"] {
		t.Fatalf("cpu modes %v: a node reports idle alongside the busy ones", modes)
	}
	if len(cpus) < 2 {
		t.Fatalf("only %d cpus reported", len(cpus))
	}

	mounts := map[string]bool{}
	for _, m := range rec.metrics {
		if m.Name == "node_filesystem_avail_bytes" {
			mounts[m.Attrs["mountpoint"]] = true
		}
		if m.Name == "process_open_fds" && m.Attrs["process"] != "" {
			t.Fatalf("process_open_fds is labelled by process name: %v", m.Attrs)
		}
	}
	if !mounts["/var/spool"] || len(mounts) < 2 {
		t.Fatalf("filesystems %v: the spool and the rest of the host have to be there", mounts)
	}
}

// TestDeferredCounterMatchesTheGauge keeps the cross-check honest: the deferred
// queue gauge and the deferred outcome counter have to describe the same
// messages, or comparing them says nothing. Greylisting and local defers are the
// same word in Postfix but a different population, so they carry their own queue.
func TestDeferredCounterMatchesTheGauge(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	gauge, _ := lastValue(rec, "postfix.qmgr.messages_deferred", nil)
	stuck, ok := lastValue(rec, "smtp.delivery.result_total",
		map[string]string{"outcome": "deferred", "queue": "deferred"})
	if !ok {
		t.Fatal("result_total{outcome=deferred} carries no queue label")
	}
	if gauge <= 0 || stuck <= 0 {
		t.Fatalf("gauge %.0f, counter %.0f", gauge, stuck)
	}
	if ratio := stuck / gauge; ratio < 0.9 || ratio > 1.1 {
		t.Fatalf("gauge %.0f and counter %.0f disagree by %.0f%%", gauge, stuck, (ratio-1)*100)
	}
	// The transient population is separate and must not be silently dropped.
	if _, ok := lastValue(rec, "smtp.delivery.result_total",
		map[string]string{"outcome": "deferred", "queue": "incoming"}); !ok {
		t.Fatal("the greylisting and local-defer population vanished from the counter")
	}
}
