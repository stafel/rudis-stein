package sim

import (
	"testing"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
)

// mtaFamilies are the metric families the mail server is expected to emit. The
// MTA is untraced, so this list *is* its observability surface.
var mtaFamilies = []string{
	"postfix.qmgr.messages",
	"postfix.qmgr.messages_deferred",
	"postfix.qmgr.queue_bytes",
	"postfix.qmgr.spool_used_bytes",
	"smtp.delivery.attempts_total",
	"smtp.delivery.result_total",
	"dovecot.imap.command.duration",
	"dovecot.imap.login.failures",
	"node_filesystem_avail_bytes",
	"node_cpu_seconds_total",
	"node_cpu_utilization_ratio",
	"process_open_fds",
	"postfix.process.open_fds",
	"postfix.process.uptime_seconds",
}

// TestMailServerEmitsItsMetricFamilies guards the one thing that would make the
// MTA invisible: it has no spans, so a missing metric family leaves a gap no
// trace can fill. Every family must appear in a full run, and every data point
// must be attributable to mail01.
func TestMailServerEmitsItsMetricFamilies(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	seen := map[string]int{}
	for _, m := range rec.metrics {
		if m.Service != model.ServiceMail01 {
			continue
		}
		seen[m.Name]++
		if m.Attrs["host.name"] == "" {
			t.Fatalf("%s has no host.name", m.Name)
		}
	}
	for _, name := range mtaFamilies {
		if seen[name] == 0 {
			t.Fatalf("mail01 never emitted %s (emitted: %v)", name, seen)
		}
	}

	// The two delivery counters are conditional by design; the queue metrics are
	// not, and a student watching a live run must see them from the first tick.
	for _, always := range []string{
		"postfix.qmgr.messages", "postfix.qmgr.messages_deferred",
		"postfix.qmgr.spool_used_bytes", "node_filesystem_avail_bytes",
	} {
		if seen[always] < 10 {
			t.Fatalf("%s emitted only %d times, it should be present in every tick", always, seen[always])
		}
	}
}

// TestNodeMetricsCarryTheirHost keeps the mail server's node_exporter-style
// metrics apart from the cluster's real node_exporter. Both use the same names,
// so the series must be attributable: `host.name` is emitted on the datapoint
// and `instance` comes from the resource's service.instance.id (a datapoint
// attribute named instance would be dropped by the collector).
func TestNodeMetricsCarryTheirHost(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	nodeNames := map[string]bool{
		"node_filesystem_avail_bytes":    true,
		"node_cpu_seconds_total":         true,
		"node_cpu_utilization_ratio":     true,
		"process_open_fds":               true,
		"process_max_fds":                true,
		"postfix.process.open_fds":       true,
		"postfix.process.max_fds":        true,
		"postfix.process.uptime_seconds": true,
	}
	checked := 0
	for _, m := range rec.metrics {
		if m.Service != model.ServiceMail01 || !nodeNames[m.Name] {
			continue
		}
		checked++
		if m.Attrs["host.name"] == "" {
			t.Fatalf("%s has no host.name; it would collide with the cluster's node_exporter", m.Name)
		}
		if m.Attrs["instance"] != "" {
			t.Fatalf("%s sets a datapoint instance attribute, which the collector silently drops", m.Name)
		}
	}
	if checked == 0 {
		t.Fatal("no node-level metrics emitted")
	}
}

// TestRegistryCoversEveryEmittedFamily is the cheap invariant that catches a
// renamed metric: whatever the engine emits must be in the family registry, or
// `plan` under-reports the volume and the answer key drifts from the data.
func TestRegistryCoversEveryEmittedFamily(t *testing.T) {
	known := map[string]string{}
	for _, f := range model.Families() {
		known[f.Service+"\x00"+f.Name] = string(f.Instrument) + "/" + f.Unit
		// A family can be exported by more than one service: every tier of the
		// shop speaks the same semconv pair, and that is the point of it.
		for _, also := range f.Also {
			known[also+"\x00"+f.Name] = string(f.Instrument) + "/" + f.Unit
		}
	}

	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	missing := map[string]bool{}
	for _, m := range rec.metrics {
		key := m.Service + "\x00" + m.Name
		if _, ok := known[key]; !ok {
			missing[key] = true
			continue
		}
		if want := known[key]; want != string(m.Instrument)+"/"+m.Unit {
			t.Fatalf("%s.%s emitted as %s/%q, registry says %s",
				m.Service, m.Name, m.Instrument, m.Unit, want)
		}
	}
	for key := range missing {
		t.Fatalf("emitted but not in the family registry: %q", key)
	}
}

var _ = emit.Metric{}
