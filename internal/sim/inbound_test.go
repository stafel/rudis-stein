package sim

import (
	"testing"
)

// TestMailServerReportsWhatItReceivesAndDelivers covers the headline symptom of
// the incident. "No new mail since Saturday" has to be visible in a metric, not
// only inferable from a queue that does not move: mail keeps arriving and stops
// reaching mailboxes, and those are two counters.
func TestMailServerReportsWhatItReceivesAndDelivers(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	received := findSeries(rec, "postfix.smtpd.messages_received_total", nil)
	delivered := findSeries(rec, "postfix.local.deliveries_total", nil)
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

	fds := findSeries(rec, "process_open_fds", nil)
	maxFDs := findSeries(rec, "process_max_fds", nil)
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
