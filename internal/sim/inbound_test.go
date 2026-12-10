package sim

import (
	"math"
	"sort"
	"testing"
)

// TestMailServerReportsWhatItReceivesAndDelivers covers the headline symptom of
// the incident. "No new mail since Saturday" has to be visible in a metric, not
// only inferable from a queue that does not move: mail keeps arriving and stops
// reaching mailboxes, and those are two counters.
func TestMailServerReportsWhatItReceivesAndDelivers(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	received := findSeries(rec, "postfix.smtpd.messages_received_total",
		map[string]string{"origin": "all"})
	delivered := findSeries(rec, "postfix.local.status_total",
		map[string]string{"status": "sent"})
	if len(received) == 0 || len(delivered) == 0 {
		t.Fatalf("missing inbound series: received=%d delivered=%d", len(received), len(delivered))
	}
	if received[len(received)-1].Value < 1000 {
		t.Fatalf("only %.0f messages received, the MTA looks idle", received[len(received)-1].Value)
	}
	if delivered[len(delivered)-1].Value == 0 {
		t.Fatal("no mailbox delivery at all in the healthy phase")
	}
	// The gap: arrivals keep climbing while deliveries stop. If deliveries simply
	// tracked arrivals, the symptom would not be measurable.
	first := delivered[0].Value
	last := delivered[len(delivered)-1].Value
	receivedFirst := received[0].Value
	receivedLast := received[len(received)-1].Value
	if receivedLast-receivedFirst < 2*(last-first) {
		t.Fatalf("arrivals grew %.0f and deliveries %.0f: delivery never stalls",
			receivedLast-receivedFirst, last-first)
	}
}

// TestLoginFailuresHaveADenominator is the fix for a failure counter nobody can
// turn into a rate: attempts and failures are drawn from the same sessions.
func TestLoginFailuresHaveADenominator(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	attempts := findSeries(rec, "dovecot.imap.login.attempts", nil)
	failures := findSeries(rec, "dovecot.imap.login.failures", nil)
	if len(attempts) == 0 || len(failures) == 0 {
		t.Fatal("login attempts or failures are missing")
	}
	last := attempts[len(attempts)-1].Value
	if last < 100 {
		t.Fatalf("only %.0f authentication attempts", last)
	}
	got := failures[len(failures)-1].Value
	if got <= 0 || got >= last {
		t.Fatalf("failures %.0f of %.0f attempts is not a believable share", got, last)
	}
	for i := range attempts {
		if failures[i].Value > attempts[i].Value {
			t.Fatalf("more failures (%.0f) than attempts (%.0f) at %s",
				failures[i].Value, attempts[i].Value, attempts[i].Time)
		}
	}
}

// TestDescriptorsRiseWithTheQueue pins the direction of the "too many open
// files" signature: on a real MTA descriptor usage grows with queued work, so a
// series that falls while the queue fills teaches the wrong reflex.
func TestDescriptorsRiseWithTheQueue(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	fds := findSeries(rec, "postfix.process.open_fds", map[string]string{"postfix.process": "qmgr"})
	maxFDs := findSeries(rec, "postfix.process.max_fds", map[string]string{"postfix.process": "qmgr"})
	if len(fds) == 0 || len(maxFDs) == 0 {
		t.Fatal("descriptor series missing")
	}
	first, last := fds[0].Value, fds[len(fds)-1].Value
	if last <= first {
		t.Fatalf("descriptor usage fell from %.0f to %.0f while the queue filled", first, last)
	}
	limit := maxFDs[len(maxFDs)-1].Value
	if limit <= 0 {
		t.Fatalf("descriptor limit is %.0f", limit)
	}
	if last > limit {
		t.Fatalf("open fds %.0f exceed the limit %.0f", last, limit)
	}
	if last < limit*0.8 {
		t.Fatalf("usage peaked at %.0f of %.0f: no exhaustion to see", last, limit)
	}
}

// TestHelpdeskHasAMeasurableRate is the human half of the story. "The machines
// knew on Saturday, the humans noticed on Monday" is only a measurable claim if
// the helpdesk exports when it opened tickets: as a log stream the gap can be
// counted, but nothing can alert on it and nothing can be joined to the mail
// signals.
func TestHelpdeskHasAMeasurableRate(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	series := findSeries(rec, "ticketing.tickets.created_total", nil)
	if len(series) < 10 {
		t.Fatalf("ticketing emitted %d points; it used to emit none at all", len(series))
	}
	var prev float64
	var deltas []float64
	for _, m := range series {
		if m.Value != math.Floor(m.Value) {
			t.Fatalf("a ticket count of %.3f is not a whole ticket", m.Value)
		}
		if d := m.Value - prev; d > 0 {
			deltas = append(deltas, d)
		}
		prev = m.Value
	}
	if len(deltas) < 5 {
		t.Fatal("the ticket counter never rises")
	}

	// The ramp: some scrape opens far more tickets than the everyday trickle.
	sort.Float64s(deltas)
	quiet := deltas[len(deltas)/2]
	peak := deltas[len(deltas)-1]
	if quiet <= 0 {
		t.Fatalf("no everyday ticket trickle (median %.0f)", quiet)
	}
	if peak < quiet*2 {
		t.Fatalf("peak %.0f vs median %.0f tickets per scrape: no ramp for the detection gap",
			peak, quiet)
	}
}

// TestLocalDeliveryHasASuccessRatio is the delivery SLI. A success counter on its
// own flatlines and says nothing about why; with the fates labelled, the ratio is
// a division and the `deferred` half dates the moment delivery stopped.
func TestLocalDeliveryHasASuccessRatio(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	sent := findSeries(rec, "postfix.local.status_total", map[string]string{"status": "sent"})
	deferred := findSeries(rec, "postfix.local.status_total", map[string]string{"status": "deferred"})
	if len(sent) < 10 || len(deferred) < 10 {
		t.Fatalf("local delivery fates: sent=%d deferred=%d", len(sent), len(deferred))
	}

	var firstDeferred int = -1
	for i, m := range deferred {
		if m.Value > 0 {
			firstDeferred = i
			break
		}
	}
	if firstDeferred < 0 {
		t.Fatal("nothing was ever deferred, so the failure half of the ratio is empty")
	}
	// Before the failure the ratio is 1 (everything delivered); after it the
	// numerator stops moving while the denominator keeps growing.
	if got := sent[firstDeferred-1].Value; got <= 0 {
		t.Fatalf("no successful delivery before the failure (%.0f)", got)
	}
	ratioBefore := sent[firstDeferred-1].Value /
		(sent[firstDeferred-1].Value + deferred[firstDeferred-1].Value)
	lastSent := sent[len(sent)-1].Value
	lastDeferred := deferred[len(deferred)-1].Value
	ratioAfter := lastSent / (lastSent + lastDeferred)
	if ratioBefore < 0.99 {
		t.Fatalf("the ratio starts at %.3f, want ~1 while delivery works", ratioBefore)
	}
	if ratioAfter > ratioBefore/2 {
		t.Fatalf("the ratio went from %.3f to %.3f: the failure half is not visible", ratioBefore, ratioAfter)
	}
}
