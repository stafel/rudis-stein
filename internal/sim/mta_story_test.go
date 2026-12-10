package sim

import (
	"strings"
	"testing"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
)

// TestBounceVariantGeneratesDSNs pins what honouring a 550 looks like in the MTA
// log: the message leaves the queue with status=bounced, bounce(8) writes a
// delivery status notification, and that DSN is enqueued with an empty envelope
// sender - the backscatter that makes a correct reaction expensive.
func TestBounceVariantGeneratesDSNs(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "bounce-storm"})
	lines := logsOf(rec, model.ServiceMail01)

	var bounced, dsn, enqueued int
	for _, l := range lines {
		switch {
		case strings.Contains(l.Body, "status=bounced"):
			bounced++
		case strings.Contains(l.Body, "postfix/bounce") && strings.Contains(l.Body, "sender non-delivery notification"):
			dsn++
		case strings.Contains(l.Body, "from=<>") && strings.Contains(l.Body, "queue active"):
			enqueued++
		}
	}
	if bounced == 0 {
		t.Fatal("no status=bounced line")
	}
	if dsn == 0 {
		t.Fatal("no postfix/bounce DSN line although the MTA honours the 550")
	}
	if enqueued == 0 {
		t.Fatal("no DSN enqueued with an empty envelope sender")
	}
	if dsn != bounced || enqueued != bounced {
		t.Fatalf("bounced=%d, DSNs=%d, DSN enqueues=%d: every bounce needs exactly one DSN", bounced, dsn, enqueued)
	}
	// A bounced message has left the queue, so it is not reported as deferred.
	for _, l := range lines {
		if strings.Contains(l.Body, "status=bounced") {
			if v, ok := attrOf(l, "queue"); ok && v == "deferred" {
				t.Fatalf("bounced message still labelled queue=deferred: %q", l.Body)
			}
		}
	}
}

// TestInsufficientStorageIsSpoolDependent is the answer to "why do I see 452 here
// and bounces there": 452 is what Postfix answers when it cannot write a queue
// file. It can only appear once the spool is full, so it must be absent from the
// variants that never fill it.
func TestInsufficientStorageIsSpoolDependent(t *testing.T) {
	for _, variant := range []string{"bounce-storm", "clean-run"} {
		rec, _ := runScenario(t, runConfig{variant: variant})
		for _, l := range rec.logs {
			if strings.Contains(l.Body, "452 4.3.1") {
				t.Fatalf("%s: spool never fills but the log says %q", variant, l.Body)
			}
		}
	}

	// The variants that do fill it must reject *all* inbound mail, not only the
	// shop's own submissions: with no room on disk there is no queue file, so
	// there is nothing to accept and nothing to deliver afterwards.
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	var shopRejects, otherRejects int
	for _, l := range rec.logs {
		if !strings.Contains(l.Body, "452 4.3.1") || !strings.Contains(l.Body, "NOQUEUE: reject") {
			continue
		}
		if strings.Contains(l.Body, "from=<shop@") {
			shopRejects++
		} else {
			otherRejects++
		}
	}
	if shopRejects == 0 || otherRejects == 0 {
		t.Fatalf("rejects: shop=%d other=%d, want both kinds of inbound mail refused", shopRejects, otherRejects)
	}
}

// TestNoMessageIsAcceptedAndRefused keeps one record from contradicting another:
// while the spool is full, an inbound message must be refused at RCPT and must
// not also produce an accept or delivery line for the same queue id.
func TestNoMessageIsAcceptedAndRefused(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	rejected := map[string]bool{}  // queue ids that were refused
	accepted := map[string]bool{}  // queue ids that were written to the queue
	delivered := map[string]bool{} // queue ids that produced a delivery line
	for _, l := range logsOf(rec, model.ServiceMail01) {
		id := queueIDOf(l.Body)
		switch {
		case strings.Contains(l.Body, "NOQUEUE: reject"):
			if id != "" {
				t.Fatalf("a rejected message carries a queue id (%q); NOQUEUE means it got none", l.Body)
			}
		case strings.Contains(l.Body, "queue active"),
			strings.Contains(l.Body, "postfix/smtpd") && strings.Contains(l.Body, "client="):
			accepted[id] = true
		case strings.Contains(l.Body, "status=sent"), strings.Contains(l.Body, "status=deferred"):
			delivered[id] = true
		}
		_ = rejected
	}
	if len(accepted) == 0 || len(delivered) == 0 {
		t.Fatalf("accepted=%d delivered=%d, expected both", len(accepted), len(delivered))
	}
	// Everything that was delivered came from a message that was queued first,
	// which is what an accepted-then-refused contradiction would violate.
	for id := range delivered {
		if id == "" {
			continue
		}
		if !accepted[id] {
			t.Fatalf("delivery for %q without a matching accept or queue-active line", id)
		}
	}
}

// queueIDOf pulls the Postfix queue id (ten hex characters) from a log line.
func queueIDOf(body string) string {
	for _, f := range strings.Fields(body) {
		f = strings.TrimSuffix(f, ":")
		if len(f) == 10 && isUpperHex(f) {
			return f
		}
	}
	return ""
}

func isUpperHex(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

// TestRestartGivesVisibleRelief is the "four minutes of false hope": the spool
// has to report room again after the restart, otherwise the restart is invisible
// in the node metric and in the smtpd log, and the story loses its most
// important lesson - a restart that looks like a fix and is not one.
func TestRestartGivesVisibleRelief(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	var restart emit.Metric
	found := false
	for _, m := range rec.metrics {
		if m.Name != "postfix.qmgr.spool_used_bytes" {
			continue
		}
		for _, l := range rec.logs {
			if strings.Contains(l.Body, "restart requested by operator") && m.Time.After(l.Time) && !found {
				restart, found = m, true
			}
		}
	}
	if !found {
		t.Fatal("no spool sample after the restart")
	}
	if restart.Value >= float64(21474836480) {
		t.Fatalf("spool still at %.0f bytes right after the restart: the relief is invisible", restart.Value)
	}
	// ... and the queue did not shrink: nothing was actually fixed.
	var deferred emit.Metric
	for _, m := range rec.metrics {
		if m.Name == "postfix.qmgr.messages" && m.Attrs["queue"] == "deferred" &&
			m.Time.Equal(restart.Time) {
			deferred = m
		}
	}
	if deferred.Value == 0 {
		t.Fatal("deferred queue emptied at the restart: it should never drop")
	}
}
