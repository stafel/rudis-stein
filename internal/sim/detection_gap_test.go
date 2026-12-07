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
