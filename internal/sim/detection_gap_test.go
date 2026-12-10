package sim

import (
	"strings"
	"testing"
	"time"

	"github.com/rudisstein/shop-sim/internal/rng"
	"github.com/rudisstein/shop-sim/internal/scenario"
	"github.com/rudisstein/shop-sim/internal/timeline"
)

// mailSubjects are the ticket subjects that only make sense once the helpdesk has
// noticed the mail outage. The detection gap is the incident's central lesson:
// the machines knew on Saturday, the humans found out on Monday.
var mailSubjects = []string{
	"E-Mail-Client",
	"Postfach empfängt",
	"Newsletter-Mail nicht erhalten",
	"Webmail",
	"Abwesenheitsnotiz",
}

func isMailSubject(s string) bool {
	for _, m := range mailSubjects {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// TestMailIsNoticedOnlyOnMonday pins the story: local delivery is blocked from
// Saturday, but nobody notices until the Monday IMAP degradation. The ticket
// subjects are gated on that, not on the mailbox state.
func TestMailIsNoticedOnlyOnMonday(t *testing.T) {
	sc, err := scenario.Load("newsletter-leak")
	if err != nil {
		t.Fatalf("load scenario: %v", err)
	}
	res, err := sc.Resolve(scenario.ResolveOptions{Variant: "leak-to-field", Seed: sc.Metadata.Seed})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	tl, err := timeline.Build(sc)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	w := NewWorld(sc, res, tl)

	monday := w.phaseStart("imap-degradation")
	campaign := w.phaseStart("campaign")
	if monday < 0 || campaign < 0 {
		t.Fatal("the scenario lost its campaign or imap-degradation phase")
	}

	// The mailbox is already broken in the first hour of the spam loop, days
	// before the helpdesk hears about it.
	blockedAt := time.Duration(-1)
	for at := campaign; at < monday; at += time.Minute {
		if w.At(at).LocalBlocked {
			blockedAt = at
			break
		}
	}
	if blockedAt < 0 || blockedAt >= monday {
		t.Fatalf("local delivery should be blocked before Monday, got %s", blockedAt)
	}
	if w.At(blockedAt).MailNoticed {
		t.Fatal("the helpdesk noticed mail at the same time the machines did")
	}
	if w.At(campaign + 30*time.Minute).MailNoticed {
		t.Fatal("the helpdesk noticed the mail problem during the campaign")
	}
	if !w.At(monday + 10*time.Minute).MailNoticed {
		t.Fatal("the helpdesk still has not noticed on Monday morning")
	}
}

// TestSaturdayTicketsDoNotMentionMail is the same property at the subject level:
// while the shop is up and the outage is unnoticed, no ticket may name the mail
// problem, however blocked the mailboxes already are.
func TestSaturdayTicketsDoNotMentionMail(t *testing.T) {
	r := rng.New(20241201)

	for i := 0; i < 500; i++ {
		subject, _, _ := ticketSubject(r, Snapshot{ShopUp: true, LocalBlocked: true}, 0, i)
		if isMailSubject(subject) {
			t.Fatalf("ticket %d mentions mail before anyone noticed: %q", i, subject)
		}
	}
	// Control: once noticed, the complaints do appear, otherwise the gate would
	// simply have deleted the signal.
	seen := false
	for i := 0; i < 500 && !seen; i++ {
		subject, _, _ := ticketSubject(r, Snapshot{ShopUp: true, LocalBlocked: true, MailNoticed: true}, 0, i)
		seen = isMailSubject(subject)
	}
	if !seen {
		t.Fatal("no mail complaint at all once the helpdesk is supposed to have noticed")
	}
}

// TestRestartReliefOutlastsAScrape is the difference between a lesson and a
// curiosity: if the false-hope window is shorter than one scrape interval after
// compression, the metrics never show it and the exercise's subtlest point is
// unsampleable.
func TestRestartReliefOutlastsAScrape(t *testing.T) {
	sc, err := scenario.Load("newsletter-leak")
	if err != nil {
		t.Fatalf("load scenario: %v", err)
	}
	res, err := sc.Resolve(scenario.ResolveOptions{Variant: "leak-to-field", Seed: sc.Metadata.Seed})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	tl, err := timeline.Build(sc)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	w := NewWorld(sc, res, tl)
	restart := w.restartAt
	if restart < 0 {
		t.Fatal("no restart in the leak-to-field story")
	}
	if !graceRestart(restart+time.Minute, restart, scenario.RecoveryFalseHope) {
		t.Fatal("the relief does not last a single story minute")
	}
	// At the default 45 m window only the active story minutes are replayed, and
	// one scrape is 15 s. The relief has to cover several scrapes.
	scale, err := timeline.WindowScale(tl, 45*time.Minute)
	if err != nil {
		t.Fatalf("scale: %v", err)
	}
	wall := restartRelief.Seconds() / scale
	if wall < 30 {
		t.Fatalf("the relief lasts %.0fs of wall time at --window 45m: shorter than two scrapes", wall)
	}
}

// crashSignatures are the log lines that belong to the destructive-DELETE
// outage. Emitted during a healthy period they are pure noise: they page
// somebody for an incident that has not happened, and they dilute the one
// signal that marks the outage when it does.
var crashSignatures = []string{
	"panic:",
	"pq: terminating connection due to administrator command",
	"pq: canceling statement due to statement timeout",
	"FATAL: password authentication failed",
}

func isCrashSignature(body string) bool {
	for _, sig := range crashSignatures {
		if strings.Contains(body, sig) {
			return true
		}
	}
	return false
}

// TestCrashSignaturesOnlyFollowTheDestructiveCommand pins the order the story
// depends on: the audit line for the developer's DELETE comes first, then the
// shop breaks, then shop-api logs panics and dead connections. A panic before
// that line would contradict the root cause.
func TestCrashSignaturesOnlyFollowTheDestructiveCommand(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	var audit time.Time
	for _, l := range rec.logs {
		if strings.Contains(l.Body, "AUDIT statement executed") {
			audit = l.Time
			break
		}
	}
	if audit.IsZero() {
		t.Fatal("no audit line for the destructive command")
	}

	crashes := 0
	for _, l := range rec.logs {
		if !isCrashSignature(l.Body) {
			continue
		}
		if l.Time.Before(audit) {
			t.Fatalf("crash signature before the destructive command: %q at %s (audit at %s)",
				l.Body, l.Time.Format("15:04:05"), audit.Format("15:04:05"))
		}
		crashes++
	}
	if crashes == 0 {
		t.Fatal("the outage produced no crash signature at all")
	}

	// The healthy period still logs its rare failures, so a 500 is never silent.
	healthy := 0
	for _, l := range rec.logs {
		if l.Service == "shop-api" && l.Severity == "ERROR" && l.Time.Before(audit) {
			healthy++
		}
	}
	if healthy == 0 {
		t.Fatal("no shop-api error line at all during the healthy period: a 500 would be silent")
	}
}
