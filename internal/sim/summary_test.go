package sim

import (
	"fmt"
	"sort"
	"testing"
	"time"
)

// TestPrintSummary is a development helper: it prints the incident's headline
// numbers so the documentation can cite values that actually occur.
func TestPrintSummary(t *testing.T) {
	if testing.Short() {
		t.Skip("summary")
	}
	t.Logf("%s", summary(t, "leak-to-field"))
}

func summary(t *testing.T, variant string) string {
	t.Helper()
	rec, stats := runScenario(t, runConfig{variant: variant})
	out := fmt.Sprintf("=== %s: %s\n", variant, stats)

	// spool and queue
	spool := findSeries(rec, "postfix.qmgr.spool_used_bytes", nil)
	deferred := findSeries(rec, "postfix.qmgr.messages_deferred", nil)
	active := findSeries(rec, "postfix.qmgr.messages", nil)
	if len(spool) > 0 {
		peak := 0.0
		var fullAt time.Time
		for _, m := range spool {
			if m.Value > peak {
				peak = m.Value
			}
			if fullAt.IsZero() && m.Value >= 21.0e9 {
				fullAt = m.Time
			}
		}
		out += fmt.Sprintf("spool peak %.1f GiB, first full at %s\n", peak/(1<<30), fullAt.Format(time.RFC3339))
	}
	if len(deferred) > 0 {
		out += fmt.Sprintf("deferred final %.0f peak %.0f\n", deferred[len(deferred)-1].Value, maxValue(deferred))
	}
	if len(active) > 0 {
		out += fmt.Sprintf("active queue peak %.0f final %.0f\n", maxValue(active), active[len(active)-1].Value)
	}

	// counters
	for _, outcome := range []string{"delivered", "bounced", "deferred"} {
		out += fmt.Sprintf("result %s = %.0f\n", outcome, sumLast(rec, "smtp.delivery.result_total", "outcome", outcome))
	}
	for _, dom := range []string{"gmx.ch", "bluewin.ch"} {
		v, _ := lastValue(rec, "smtp.delivery.attempts_total", map[string]string{"code": "550", "remote.domain": dom})
		out += fmt.Sprintf("550 attempts %s = %.0f\n", dom, v)
	}
	if v, ok := lastValue(rec, "shop.orders.completed", nil); ok {
		out += fmt.Sprintf("orders = %.0f\n", v)
	}

	// first 5xx sample and the audit line
	var first500, audit, firstTicket, ticketAfter time.Time
	for _, m := range rec.metrics {
		if m.Name == "http.server.request.count" && m.Attrs["http.response.status_code"] == "500" && first500.IsZero() {
			first500 = m.Time
		}
	}
	for _, l := range rec.logs {
		switch {
		case audit.IsZero() && len(l.Body) > 10 && contains(l.Body, "AUDIT"):
			audit = l.Time
		case firstTicket.IsZero() && contains(l.Body, "New ticket #"):
			firstTicket = l.Time
		case ticketAfter.IsZero() && !audit.IsZero() && l.Time.After(audit) && contains(l.Body, "Onlineshop nicht erreichbar"):
			ticketAfter = l.Time
		}
	}
	out += fmt.Sprintf("first 5xx sample %s, audit %s, first ticket %s, first outage ticket %s (delta %s)\n",
		first500.Format("15:04:05"), audit.Format("15:04:05"), firstTicket.Format(time.RFC3339), ticketAfter.Format("15:04:05"),
		ticketAfter.Sub(audit).Truncate(time.Second))

	// log and span distribution
	logs := map[string]int{}
	for _, l := range rec.logs {
		logs[l.Service]++
	}
	spans := map[string]int{}
	for _, s := range rec.spans {
		spans[s.Service]++
	}
	out += "logs by service: " + topMap(logs) + "\n"
	out += "spans by service: " + topMap(spans) + "\n"
	return out
}

// sumLast adds the final value of every series carrying the given label value.
func sumLast(rec *recorder, name, label, value string) float64 {
	last := map[string]float64{}
	for _, m := range rec.metrics {
		if m.Name != name || m.Attrs[label] != value {
			continue
		}
		key := attrString(m.Attrs)
		if m.Value > last[key] {
			last[key] = m.Value
		}
	}
	total := 0.0
	for _, v := range last {
		total += v
	}
	return total
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (len(sub) == 0 || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func topMap(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := ""
	for _, k := range keys {
		out += fmt.Sprintf("%s=%d ", k, m[k])
	}
	return out
}
