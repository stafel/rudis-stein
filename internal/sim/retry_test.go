package sim

import (
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

// TestRetriesHaveFollowThrough pins the relay's retry loop: a 4xx is transient,
// so a refused confirmation has to be attempted again, and every attempt has to
// carry the message id that ties it to the first one. A log that says "will
// retry" and never does makes the relay's error rate look like a dead end.
func TestRetriesHaveFollowThrough(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	attempts := map[string]int{}  // message id -> attempts
	terminal := map[string]bool{} // messages the relay gave up on
	for _, l := range logsOf(rec, model.ServiceMailRelay) {
		id, ok := attrOf(l, "email.message_id")
		if !ok {
			continue
		}
		msgID, _ := id.(string)
		if v, ok := attrOf(l, "retry.attempt"); ok {
			n, _ := v.(int)
			if n > attempts[msgID] {
				attempts[msgID] = n
			}
		}
		if v, ok := attrOf(l, "retry.exhausted"); ok && v == true {
			terminal[msgID] = true
		}
	}
	if len(attempts) == 0 {
		t.Fatal("no relay attempt carries a message id: the loop is unobservable")
	}

	retried, gaveUp := 0, 0
	for id, n := range attempts {
		if n > 1 {
			retried++
		}
		if terminal[id] {
			gaveUp++
		}
	}
	if retried == 0 {
		t.Fatal("no message was retried although every confirmation was refused")
	}
	if gaveUp == 0 {
		t.Fatal("no message has a terminal failure line")
	}
	// A message that was given up on may not also be retried afterwards: the
	// loop has to end somewhere.
	for id := range terminal {
		if attempts[id] <= 1 {
			t.Fatalf("message %s exhausted after %d attempt(s)", id, attempts[id])
		}
	}
}

// TestRejectedSendsAreMeasured keeps a failing relay from looking fast: the send
// duration of a refused message is short (the MTA answers at RCPT), but it has to
// be observed, or the histogram says the relay is not sending anything at all.
func TestRejectedSendsAreMeasured(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	seen := map[string]bool{}
	for _, m := range rec.metrics {
		if m.Name != "messaging.client.send.duration" {
			continue
		}
		if m.Attrs["smtp.outcome"] == "" {
			t.Fatalf("send duration without an outcome label: %v", m.Attrs)
		}
		seen[m.Attrs["smtp.outcome"]] = true
	}
	for _, want := range []string{model.SMTPAccepted, model.SMTPRejected} {
		if !seen[want] {
			t.Fatalf("send duration has no %s series: %v", want, seen)
		}
	}
}
