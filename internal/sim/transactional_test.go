package sim

import (
	"strings"
	"testing"
	"time"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
)

// TestRelayHasABaselineToSpikeFrom is the reason the relay exists as a service:
// the newsletter is not the only mail the shop sends. Order confirmations,
// password resets and ticket acknowledgements flow through it all week, from
// several callers, so the campaign is a spike and not the whole signal.
func TestRelayHasABaselineToSpikeFrom(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	bySpan := map[string]emit.Span{}
	for _, sp := range rec.spans {
		bySpan[string(sp.SpanID)] = sp
	}

	callers := map[string]int{}
	campaign := 0
	for _, sp := range spansOf(rec, model.ServiceMailRelay) {
		parent, ok := bySpan[string(sp.ParentSpanID)]
		if !ok {
			continue
		}
		if parent.Name == "newsletter campaign" {
			campaign++
			continue
		}
		callers[parent.Service]++
	}

	// The campaign is one caller among several, and it does not dominate the
	// ordinary mail by two orders of magnitude.
	if len(callers) < 3 {
		t.Fatalf("only %d callers besides the campaign: %v", len(callers), callers)
	}
	for _, want := range []string{model.ServiceCheckout, model.ServiceShopAPI, model.ServiceCustomerAccount} {
		if callers[want] == 0 {
			t.Fatalf("%s never sends mail through the relay: %v", want, callers)
		}
	}
	if campaign == 0 {
		t.Fatal("the campaign produced no submissions")
	}

	// The load is spread over the whole story, not one burst: count the distinct
	// wall minutes that carry ordinary submissions.
	minutes := map[string]bool{}
	for _, sp := range spansOf(rec, model.ServiceMailRelay) {
		parent, ok := bySpan[string(sp.ParentSpanID)]
		if !ok || parent.Name == "newsletter campaign" {
			continue
		}
		minutes[sp.Start.Truncate(time.Minute).String()] = true
	}
	if len(minutes) < 20 {
		t.Fatalf("ordinary mail in only %d distinct minutes", len(minutes))
	}
}

// TestRelayMetricsExist keeps the relay from being a service that only shows up
// in traces: it carries its own golden signals, including the rejects.
func TestRelayMetricsExist(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	sent := map[string]float64{} // kind|outcome -> final value
	dur := map[string]float64{}  // kind -> observations
	for _, m := range rec.metrics {
		if m.Service != model.ServiceMailRelay {
			continue
		}
		switch m.Name {
		case "messaging.client.messages.sent":
			sent[m.Attrs["messaging.email.kind"]+"|"+m.Attrs["smtp.outcome"]] = m.Value
		case "messaging.client.send.duration":
			dur[m.Attrs["messaging.email.kind"]] += float64(m.Histogram.Count)
		}
	}

	for _, kind := range model.TransactionalEmails() {
		if sent[kind+"|"+model.SMTPAccepted] <= 0 {
			t.Fatalf("%s: no accepted series (have %v)", kind, sent)
		}
	}
	// The order confirmations are the bulk of the ordinary mail, and they are
	// the ones the incident takes away.
	if got := sent[model.MailOrderConfirmation+"|"+model.SMTPAccepted]; got < 50 {
		t.Fatalf("only %.0f accepted order confirmations", got)
	}
	// Durations are recorded for accepted mail only: a refusal has no transfer.
	if len(dur) == 0 {
		t.Fatal("no send.duration series")
	}
	for key := range dur {
		if strings.Contains(key, model.SMTPRejected) {
			t.Fatalf("duration recorded for a rejected send: %q", key)
		}
	}
}

// TestOrdinaryMailGets452WhenTheSpoolIsFull is the second correlation signal:
// the shop keeps selling, the relay keeps trying, and the MTA answers 452 with a
// transient reply. The relay's own log says so, and the MTA corroborates it.
func TestOrdinaryMailGets452WhenTheSpoolIsFull(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	var firstReject, firstCampaign time.Time
	for _, l := range rec.logs {
		if strings.Contains(l.Body, "452 4.3.1 Insufficient system storage") && firstReject.IsZero() {
			firstReject = l.Time
		}
		if strings.Contains(l.Body, "Campaign ") && strings.Contains(l.Body, "started") {
			firstCampaign = l.Time
		}
	}
	if firstReject.IsZero() {
		t.Fatal("the relay logged no 452: the second signal is missing")
	}
	if firstCampaign.IsZero() || firstReject.Before(firstCampaign) {
		t.Fatalf("452 at %s, before the campaign started at %s", firstReject, firstCampaign)
	}

	// Both sides of the transaction carry the same reply: the relay's warning
	// and the MTA's reject line.
	var relayWarn, mtaReject int
	for _, l := range rec.logs {
		if !strings.Contains(l.Body, "452 4.3.1") {
			continue
		}
		switch l.Service {
		case model.ServiceMailRelay:
			relayWarn++
			if l.Severity == "ERROR" {
				// The terminal line of the retry loop: the relay stopped trying,
				// and it has to say so instead of leaving the reader guessing.
				if v, ok := attrOf(l, "retry.exhausted"); !ok || v != true {
					t.Fatalf("the relay gave up without saying so: %q", l.Body)
				}
				continue
			}
			if l.Severity != "WARN" {
				t.Fatalf("relay 452 logged as %s", l.Severity)
			}
			if _, ok := attrOf(l, "retry.scheduled"); !ok {
				t.Fatalf("relay 452 without retry information: %q", l.Body)
			}
		case model.ServiceMail01:
			mtaReject++
			if !strings.Contains(l.Body, "NOQUEUE: reject") {
				t.Fatalf("MTA 452 not written as a reject: %q", l.Body)
			}
		}
	}
	if relayWarn == 0 || mtaReject == 0 {
		t.Fatalf("relay warnings=%d, MTA rejects=%d", relayWarn, mtaReject)
	}

	// The error spans follow: some submissions are refused while the spool is
	// full, and every one of them carries the reply.
	var errored int
	for _, sp := range spansOf(rec, model.ServiceMailRelay) {
		if sp.Status != emit.StatusError {
			continue
		}
		errored++
		if !strings.Contains(sp.StatusMsg, "452") {
			t.Fatalf("error span without the SMTP reply: %q", sp.StatusMsg)
		}
		if _, ok := spanAttr(sp, "email.queue_id"); ok {
			t.Fatal("a refused submission carries a queue id, but the MTA never queued it")
		}
	}
	if errored == 0 {
		t.Fatal("no error spans although the MTA refused mail")
	}
}

// TestOrdinaryMailRejectsFollowTheSpool is the control: the 452 is caused by a
// full spool, not by the newsletter. `clean-run` never fills it and never sees a
// reject; `spam-block-loop` fills it far more slowly with a plain trickle, and
// its rejects start correspondingly late.
func TestOrdinaryMailRejectsFollowTheSpool(t *testing.T) {
	clean, _ := runScenario(t, runConfig{variant: "clean-run"})
	for _, l := range clean.logs {
		if strings.Contains(l.Body, "452 4.3.1") {
			t.Fatalf("clean-run: unexpected 452 in %q", l.Body)
		}
	}
	for _, sp := range spansOf(clean, model.ServiceMailRelay) {
		if sp.Status == emit.StatusError {
			t.Fatal("clean-run: relay span failed although the spool never filled")
		}
	}
	// Ordinary mail still flows in the healthy variant: the baseline is not
	// incident-only.
	var accepted bool
	for _, m := range clean.metrics {
		if m.Service == model.ServiceMailRelay && m.Name == "messaging.client.messages.sent" &&
			m.Attrs["smtp.outcome"] == model.SMTPAccepted && m.Attrs["mail.recipient.address"] == "" {
			accepted = true
		}
	}
	if !accepted {
		t.Fatal("clean-run: the relay sent no ordinary mail at all")
	}

	// The reputation-only variant fills the spool with a trickle instead of a
	// campaign, so it does reject - but later, and at a lower rate.
	slow, _ := runScenario(t, runConfig{variant: "spam-block-loop"})
	firstReject := time.Time{}
	rejects := 0
	for _, l := range slow.logs {
		if l.Service == model.ServiceMail01 && strings.Contains(l.Body, "452 4.3.1") {
			rejects++
			if firstReject.IsZero() {
				firstReject = l.Time
			}
		}
	}
	if rejects == 0 {
		t.Fatal("spam-block-loop filled the spool but the relay never saw a reject")
	}
	fast, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	firstFast := time.Time{}
	for _, l := range fast.logs {
		if l.Service == model.ServiceMail01 && strings.Contains(l.Body, "452 4.3.1") {
			firstFast = l.Time
			break
		}
	}
	if firstFast.IsZero() {
		t.Fatal("leak-to-field produced no rejects")
	}
	// Relative to the run start, the campaign fills the spool much sooner than a
	// 3 msg/min trickle does.
	start := func(rec *recorder) time.Time {
		earliest := rec.logs[0].Time
		for _, l := range rec.logs {
			if l.Time.Before(earliest) {
				earliest = l.Time
			}
		}
		return earliest
	}
	slowDelay := firstReject.Sub(start(slow))
	fastDelay := firstFast.Sub(start(fast))
	if slowDelay <= fastDelay {
		t.Fatalf("spam-block-loop rejected after %s, leak-to-field after %s: the trickle should take longer",
			slowDelay, fastDelay)
	}
}
