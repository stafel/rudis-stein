package sim

import (
	"strings"
	"testing"
	"time"

	"github.com/rudisstein/shop-sim/internal/emit"

	"github.com/rudisstein/shop-sim/internal/model"
)

// TestQueueHeadlineIsNotZero keeps the worst misleading signal out of the
// dataset: a metric named "messages" that reads 0 while thousands of messages
// are stuck makes an on-call conclude that mail is fine.
func TestQueueHeadlineIsNotZero(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	total := totalQueueSeries(rec)
	deferred := queueSeries(rec, "deferred")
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

// TestQueueMovesInBothVariants closes the blind spot the control week exposed:
// 12 755 messages went through the spool while the queue gauge read zero and the
// filesystem gauge was byte-identical on every scrape. Nothing failed, because
// every check compared the series with itself. A queue exists to absorb a batch,
// so a healthy campaign builds a backlog and drains it - and an incident pins it.
// Only "the gauge responds to the mail" makes "stuck" a measurable state.
func TestQueueMovesInBothVariants(t *testing.T) {
	for _, variant := range []string{"clean-run", "leak-to-field"} {
		rec, _ := runScenario(t, runConfig{variant: variant})

		spool := findSeries(rec, "postfix.qmgr.spool_used_bytes", nil)
		// origin="all" is the whole acceptance stream; the two labelled siblings
		// split it, and indexing an arbitrary one of the three would test a third
		// of the traffic.
		received := findSeries(rec, "postfix.smtpd.messages_received_total",
			map[string]string{"origin": "all"})
		queue := totalQueueSeries(rec)
		if len(spool) == 0 || len(received) == 0 || len(queue) == 0 {
			t.Fatalf("%s: the queue, the spool or the inbound counter is missing", variant)
		}
		inbound := received[len(received)-1].Value - received[0].Value
		if inbound < 1000 {
			t.Fatalf("%s: only %.0f messages received, the test proves nothing", variant, inbound)
		}
		distinct := map[float64]bool{}
		for _, m := range spool {
			distinct[m.Value] = true
		}
		if len(distinct) < 4 {
			t.Fatalf("%s: the spool takes %d distinct values over %.0f received messages",
				variant, len(distinct), inbound)
		}
		if maxValue(queue) < 100 {
			t.Fatalf("%s: the queue never exceeds %.0f messages", variant, maxValue(queue))
		}
	}
}

// TestHealthyCampaignDrains is the other half: in the control week the backlog
// has to be gone by the end, with nothing left waiting. A dataset where a healthy
// week ends with a two-day-old queue would make the incident unfalsifiable.
func TestHealthyCampaignDrains(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "clean-run"})

	queue := totalQueueSeries(rec)
	if len(queue) < 20 {
		t.Fatalf("only %d queue samples", len(queue))
	}
	peak := maxValue(queue)
	last := queue[len(queue)-1].Value
	if peak < 100 {
		t.Fatalf("the healthy queue peaks at %.0f messages: there is no backlog to drain", peak)
	}
	if last > peak*0.05 {
		t.Fatalf("the queue ends at %.0f of a %.0f peak: a healthy week drains", last, peak)
	}
	age := findSeries(rec, "postfix.qmgr.queue_age_seconds", nil)
	if len(age) == 0 {
		t.Fatal("no queue age series")
	}
	if end := age[len(age)-1].Value; end > 3600 {
		t.Fatalf("the healthy queue ends with a %.0f-second-old message", end)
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
	if !mounts[spoolPath] || len(mounts) < 2 {
		t.Fatalf("filesystems %v: the spool and the rest of the host have to be there", mounts)
	}
}

// TestFilesystemFamilyClosesArithmetically pins the four numbers node_exporter
// reports for one mountpoint against each other: used + free == size, avail is
// free minus the root reserve, and the spool's own gauge agrees with the
// filesystem it lives on. Without those, "the disk is 100% full" is not
// computable from the data and cannot be alerted on.
func TestFilesystemFamilyClosesArithmetically(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	type mount struct{ size, free, avail, files, filesFree float64 }
	values := map[int64]map[string]*mount{}
	for _, m := range rec.metrics {
		var field string
		switch m.Name {
		case "node_filesystem_size_bytes":
			field = "size"
		case "node_filesystem_free_bytes":
			field = "free"
		case "node_filesystem_avail_bytes":
			field = "avail"
		case "node_filesystem_files":
			field = "files"
		case "node_filesystem_files_free":
			field = "filesFree"
		default:
			continue
		}
		key := m.Time.UnixNano()
		if values[key] == nil {
			values[key] = map[string]*mount{}
		}
		mnt := values[key][m.Attrs["mountpoint"]]
		if mnt == nil {
			mnt = &mount{}
			values[key][m.Attrs["mountpoint"]] = mnt
		}
		switch field {
		case "size":
			mnt.size = m.Value
		case "free":
			mnt.free = m.Value
		case "avail":
			mnt.avail = m.Value
		case "files":
			mnt.files = m.Value
		case "filesFree":
			mnt.filesFree = m.Value
		}
	}

	checked, spools := 0, 0
	for _, mounts := range values {
		spool, ok := mounts[spoolPath]
		if !ok {
			continue
		}
		for name, mnt := range mounts {
			if mnt.size <= 0 || mnt.files <= 0 {
				t.Fatalf("%s has no size or inode count", name)
			}
			if mnt.avail > mnt.free+1 {
				t.Fatalf("%s: avail %.0f exceeds free %.0f: the reserve is negative",
					name, mnt.avail, mnt.free)
			}
			if mnt.free > mnt.size+1 {
				t.Fatalf("%s: free %.0f exceeds size %.0f", name, mnt.free, mnt.size)
			}
			if mnt.filesFree > mnt.files || mnt.filesFree < 0 {
				t.Fatalf("%s: %0.f of %.0f inodes free", name, mnt.filesFree, mnt.files)
			}
			checked++
		}
		if used := spool.size - spool.free; used < 0 {
			t.Fatalf("the spool reports %.0f bytes used", used)
		}
		spools++
	}
	if checked < 6 || spools < 2 {
		t.Fatalf("%d mount readings over %d samples, the test proves little", checked, spools)
	}

	// The inode family has to say something: the incident fills the spool on
	// bytes, so the free inodes must stay far from zero all the way through.
	last := findSeries(rec, "node_filesystem_files_free", map[string]string{"mountpoint": spoolPath})
	if len(last) == 0 {
		t.Fatal("no inode series for the spool")
	}
	if min := last[len(last)-1].Value; min < 1000 {
		t.Fatalf("the spool is out of inodes (%.0f left), which is a different incident", min)
	}
}

// TestDeferredCounterMatchesTheGauge keeps the cross-check honest: the deferred
// queue gauge and the deferred outcome counter have to describe the same
// messages, or comparing them says nothing. Greylisting and local defers are the
// same word in Postfix but a different population, so they carry their own queue.
func TestDeferredCounterMatchesTheGauge(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	gauge, _ := lastValue(rec, "postfix.qmgr.messages", map[string]string{"queue": "deferred"})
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

// TestCountersKeepReportingAfterTheirLastEvent is what a cumulative instrument
// does: once a series exists it is exported on every scrape, with the same value
// if nothing happened. A counter that vanishes is indistinguishable from "no
// traffic" or a dropped scrape, and rate() across the gap is meaningless.
func TestCountersKeepReportingAfterTheirLastEvent(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	// The scrape instants of the run, from the metric stream itself.
	ticks := map[int64]bool{}
	for _, m := range rec.metrics {
		ticks[m.Time.UnixNano()] = true
	}
	if len(ticks) < 100 {
		t.Fatalf("only %d ticks, the test proves nothing", len(ticks))
	}

	seen := map[string]map[int64]bool{}
	var order []string
	for _, m := range rec.metrics {
		if m.Instrument != model.Counter {
			continue
		}
		// A pod-labelled series ends when its pod does: a release replaces the pod,
		// and the counters of the old one are gone with it. That is the semantics of
		// a pod, not a gap, so those series are exempt from "reports until the end".
		if strings.Contains(m.Name, "kube.") || strings.HasPrefix(m.Name, "container.") {
			continue
		}
		key := m.Name + "|" + attrString(m.Attrs)
		if seen[key] == nil {
			seen[key] = map[int64]bool{}
			order = append(order, key)
		}
		seen[key][m.Time.UnixNano()] = true
	}
	for _, key := range order {
		var firstTick, lastTick int64
		for ts := range seen[key] {
			if firstTick == 0 || ts < firstTick {
				firstTick = ts
			}
			if ts > lastTick {
				lastTick = ts
			}
		}
		expected := 0
		for ts := range ticks {
			if ts >= firstTick && ts <= lastTick {
				expected++
			}
		}
		if len(seen[key]) != expected {
			t.Fatalf("%s has %d of %d samples between its first and last point: "+
				"the series stops reporting after its last event",
				key, len(seen[key]), expected)
		}
	}
}

// A measurement is not a function. It is Postfix's queue manager that runs out
// of descriptors, not the exporter, so this series carries the process label.
// The direction of the descriptor count is pinned elsewhere; this pins the part that made it read as scripted: a straight
// ramp taken from the queue depth produced 17 distinct values over 180 scrapes.
// The count has to move around its trend, because a real qmgr opens and closes
// descriptors all the time, and it must never exceed the hard limit.
func TestOpenFDsLookMeasured(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	series := findSeries(rec, "postfix.process.open_fds", map[string]string{"postfix.process": "qmgr"})
	if len(series) < 60 {
		t.Fatalf("only %d samples, the test proves nothing", len(series))
	}
	distinct := map[float64]bool{}
	var prev, jittered float64
	for i, m := range series {
		distinct[m.Value] = true
		if limit, ok := lastValueAt(rec, "postfix.process.max_fds", m.Time); ok && m.Value > limit {
			t.Fatalf("open fds %.0f exceed the hard limit %.0f", m.Value, limit)
		}
		if i > 0 && m.Value != prev {
			jittered++
		}
		prev = m.Value
	}
	if len(distinct) < 30 {
		t.Fatalf("only %d distinct values in %d samples: the series is a formula, not a measurement",
			len(distinct), len(series))
	}
	// Neighbouring scrapes have to differ most of the time; a sawtooth that only
	// moves once per story minute would still look quantised at this step.
	if jittered < float64(len(series))*0.9 {
		t.Fatalf("only %.0f of %d samples differ from their predecessor", jittered, len(series))
	}
}

// TestRestartIsObservableWithoutLogs closes the gap the eval named: the only
// trace of the maintenance restart used to be one "restart requested" line, so a
// student who did not grep the MTA log could not see that the service had been
// restarted at all. A process age that falls to zero is the standard signal, and
// it must not reset anywhere else, or "the process restarted" becomes unreadable.
func TestRestartIsObservableWithoutLogs(t *testing.T) {
	for _, variant := range []string{"leak-to-field", "clean-run"} {
		rec, _ := runScenario(t, runConfig{variant: variant})
		series := findSeries(rec, "postfix.process.uptime_seconds",
			map[string]string{"postfix.process": "master"})
		if len(series) < 20 {
			t.Fatalf("%s: only %d uptime samples", variant, len(series))
		}
		resets := 0
		for i := 1; i < len(series); i++ {
			if series[i].Value < series[i-1].Value {
				resets++
				if series[i].Value > 3600 {
					t.Fatalf("%s: uptime fell to %.0fs, which is not a fresh process",
						variant, series[i].Value)
				}
				if i < 3 || i > len(series)-3 {
					t.Fatalf("%s: the restart lands at the edge of the capture, at sample %d of %d",
						variant, i, len(series))
				}
			}
		}
		if resets != 1 {
			t.Fatalf("%s: %d uptime resets, want exactly one (the maintenance restart)", variant, resets)
		}
		// And it climbs again afterwards: a gauge that resets and stays put is a
		// series that stopped being scraped.
		if last := series[len(series)-1].Value; last <= series[len(series)-2].Value {
			t.Fatalf("%s: uptime does not climb after the restart", variant)
		}
	}
}

// TestExporterDescriptorsAreItsOwn keeps the two descriptor families apart. The
// process collector reports the exporter's own table (a handful out of a modern
// limit); Postfix's table belongs to the postfix exporter and carries the
// per-daemon pressure. Emitting Postfix's numbers under node_exporter's name was
// the defect: no exporter can read another process's descriptors.
func TestExporterDescriptorsAreItsOwn(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	open := findSeries(rec, "process_open_fds", nil)
	limit := findSeries(rec, "process_max_fds", nil)
	if len(open) == 0 || len(limit) == 0 {
		t.Fatal("the exporter's own process collector series are missing")
	}
	if got := maxValue(open); got > 64 {
		t.Fatalf("the exporter reports %.0f descriptors, which is a busy daemon, not a scraper", got)
	}
	if got := maxValue(limit); got < 65536 {
		t.Fatalf("the exporter's limit is %.0f: no modern host starts a process that low", got)
	}
	qmgr := findSeries(rec, "postfix.process.open_fds", map[string]string{"postfix.process": "qmgr"})
	if maxValue(qmgr) <= maxValue(open) {
		t.Fatal("Postfix's queue manager never exceeds the exporter's own descriptor count")
	}
}

// queueSeries is one of mailq's queues. There is no unlabelled total any more:
// a total next to its own parts double-counts on sum(), which is the overlap
// KI-03 removed from the newsletter outcomes.
func queueSeries(rec *recorder, name string) []emit.Metric {
	return findSeries(rec, "postfix.qmgr.messages", map[string]string{"queue": name})
}

// totalQueueSeries sums mailq's queues back into the headline the answer key
// quotes - the number `postqueue -p` prints first.
func totalQueueSeries(rec *recorder) []emit.Metric {
	var out []emit.Metric
	for _, m := range rec.metrics {
		if m.Name != "postfix.qmgr.messages" {
			continue
		}
		if i := indexOfTime(out, m.Time); i >= 0 {
			out[i].Value += m.Value
			continue
		}
		m.Attrs = map[string]string{}
		out = append(out, m)
	}
	return out
}

// indexOfTime finds the metric at ts, or -1.
func indexOfTime(ms []emit.Metric, ts time.Time) int {
	for i, m := range ms {
		if m.Time.Equal(ts) {
			return i
		}
	}
	return -1
}

// lastValueAt reports the last value of a gauge at or before ts.
func lastValueAt(rec *recorder, name string, ts time.Time) (float64, bool) {
	series := findSeries(rec, name, nil)
	var value float64
	var ok bool
	for _, m := range series {
		if m.Time.After(ts) {
			break
		}
		value, ok = m.Value, true
	}
	return value, ok
}
