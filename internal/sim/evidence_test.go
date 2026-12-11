package sim

import (
	"strings"
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

// The disclosure has to be selectable by a rule, not only readable on a span.
// The span carries it too, and that is the point of the exercise: the same fact
// has to be a series an alert can fire on, or "refuse a campaign addressed to
// more than N recipients" cannot be implemented.
func TestHeaderRecipientsIsAlertable(t *testing.T) {
	for _, tc := range []struct {
		variant string
		mode    string
		peak    float64
	}{
		{variant: "leak-to-field", mode: "to_field", peak: 12400},
		{variant: "bcc-flood", mode: "bcc_ok", peak: 1},
		{variant: "clean-run", mode: "bcc_ok", peak: 1},
	} {
		rec, _ := runScenario(t, runConfig{variant: tc.variant})
		series := findSeries(rec, "newsletter.message.header_recipients", nil)
		if len(series) == 0 {
			t.Fatalf("%s: the header-recipient gauge is not emitted", tc.variant)
		}
		var peak float64
		for _, m := range series {
			if got := m.Attrs["newsletter.mode"]; got != tc.mode {
				t.Fatalf("%s: newsletter.mode=%q, want %q", tc.variant, got, tc.mode)
			}
			if m.Value > peak {
				peak = m.Value
			}
			if m.Instrument != model.Gauge {
				t.Fatalf("%s: the header count is a %s; a rule wants a gauge", tc.variant, m.Instrument)
			}
		}
		if peak != tc.peak {
			t.Fatalf("%s: peak header recipients %.0f, want %.0f", tc.variant, peak, tc.peak)
		}
	}
	// A To:-header variant must not leave the gauge at 1 before the campaign:
	// the value has to move when the bulk message is built, or the series says
	// "nothing to see" through the one window the alert would have to catch.
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	series := findSeries(rec, "newsletter.message.header_recipients", nil)
	if len(series) < 2 {
		t.Fatalf("only %d samples", len(series))
	}
	moved := false
	for i := 1; i < len(series); i++ {
		if series[i].Value != series[i-1].Value {
			moved = true
			break
		}
	}
	if !moved {
		t.Fatal("the header gauge never moves; the bulk message is invisible in it")
	}
}

// The database is where the shop outage happens, so its log has to describe the
// outage. The audit line names the trigger; without a lock wait and a statement
// duration nothing names the mechanism or the aftermath.
func TestPostgresLogsTheOutageAftermath(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	var lock, duration, storm bool
	for _, l := range rec.logs {
		if l.Service != "postgres" {
			continue
		}
		body := strings.ToLower(l.Body)
		if strings.Contains(body, "still waiting for") {
			lock = true
			if l.Attrs == nil {
				t.Fatal("the lock wait carries no attributes; it cannot be filtered")
			}
		}
		if strings.Contains(body, "duration: ") {
			duration = true
		}
		if strings.Contains(body, "connection storm") {
			storm = true
		}
	}
	if !lock || !duration || !storm {
		t.Fatalf("postgres aftermath: lock=%v duration=%v storm=%v", lock, duration, storm)
	}

	// A week in which nothing broke must not invent one. The control variant is
	// the false-positive test at the dataset level.
	clean, _ := runScenario(t, runConfig{variant: "clean-run"})
	for _, l := range clean.logs {
		if l.Service == "postgres" {
			t.Fatalf("clean-run logged a database event: %q", l.Body)
		}
	}
}

// A Message-ID names a message, not the campaign that happens to be running. The
// relay's ids were built from the newsletter's campaign id, so every order
// confirmation carried `NL-2024-11.*@www.rudisautoteile.ch`: grepping for the campaign
// returned the whole relay log, and the campaign appeared to start four minutes
// before it did. A black-box run over the control week found it.
func TestRelayMessageIDsNameTheMessage(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	campaign := "NL-2024-11"
	var order, other int
	for _, l := range rec.logs {
		if l.Service != model.ServiceMailRelay {
			continue
		}
		attrs := map[string]string{}
		for _, a := range l.Attrs {
			if s, ok := a.Val.(string); ok {
				attrs[a.Key] = s
			}
		}
		id := attrs["email.message_id"]
		if id == "" {
			continue
		}
		if strings.Contains(id, campaign) {
			t.Fatalf("a relay message (%s) carries the campaign id: %q", attrs["email.kind"], id)
		}
		if attrs["email.kind"] == "order_confirmation" {
			order++
		} else {
			other++
		}
	}
	if order == 0 || other == 0 {
		t.Fatalf("only %d order and %d other relay lines: the test proves nothing", order, other)
	}
}
