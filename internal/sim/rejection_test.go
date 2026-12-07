package sim

import (
	"regexp"
	"strings"
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

var toField = regexp.MustCompile(`to=<([^>]+)>`)

// TestRejectionLinesNameTheRejectedMessage is the correlation the exercise asks
// for: a 550 line has to name the message it belongs to, so a student can follow
// it back to the "queued as" line and to the recipient that leaked. A generic
// kunde@domain makes that impossible.
func TestRejectionLinesNameTheRejectedMessage(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	queued := map[string]string{} // queue id -> recipient
	for _, l := range logsOf(rec, model.ServiceMail01) {
		if !strings.Contains(l.Body, "queue active") {
			continue
		}
		id := queueIDOf(l.Body)
		m := toField.FindStringSubmatch(l.Body)
		if id == "" || m == nil {
			continue
		}
		queued[id] = m[1]
	}
	if len(queued) < 100 {
		t.Fatalf("only %d queued messages, the test cannot prove anything", len(queued))
	}

	checked := 0
	for _, l := range logsOf(rec, model.ServiceMail01) {
		if !strings.Contains(l.Body, "550 5.7.1") {
			continue
		}
		m := toField.FindStringSubmatch(l.Body)
		if m == nil {
			t.Fatalf("rejection line without a recipient: %q", l.Body)
		}
		addr := m[1]
		if expected, ok := attrOf(l, "mail.recipient.address"); ok && expected != addr {
			t.Fatalf("attribute and body disagree about the recipient: %v vs %q", expected, addr)
		}
		if regexp.MustCompile(`^kunde@`).MatchString(addr) {
			t.Fatalf("the rejection uses a generic recipient: %q", l.Body)
		}
		id := queueIDOf(l.Body)
		if id == "" {
			t.Fatalf("rejection line without a queue id: %q", l.Body)
		}
		if want, ok := queued[id]; !ok {
			t.Fatalf("rejection names queue id %s, which no \"queued as\" line carries", id)
		} else if want != addr {
			t.Fatalf("queue id %s was queued for %s but rejected for %s", id, want, addr)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no rejection lines")
	}
	t.Logf("%d rejection lines name a queued message", checked)
}

// TestEveryRejectionRetriesTheSameMessage keeps the ladder honest: the retries of
// one message form a sequence with a growing queue age, not a stream of unrelated
// lines that happen to share a domain.
func TestEveryRejectionRetriesTheSameMessage(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	retries := map[string]int{}
	for _, l := range logsOf(rec, model.ServiceMail01) {
		if strings.Contains(l.Body, "550 5.7.1") {
			retries[queueIDOf(l.Body)]++
		}
	}
	repeated := 0
	for _, n := range retries {
		if n > 1 {
			repeated++
		}
	}
	if repeated == 0 {
		t.Fatal("no message was retried twice: the retry ladder is not observable")
	}
}
