package sim

import (
	"testing"
)

// TestQueueHeadlineIsNotZero keeps the worst misleading signal out of the
// dataset: a metric named "messages" that reads 0 while thousands of messages
// are stuck makes an on-call conclude that mail is fine.
func TestQueueHeadlineIsNotZero(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	total := findSeries(rec, "postfix.qmgr.messages", nil)
	deferred := findSeries(rec, "postfix.qmgr.messages_deferred", nil)
	if len(total) == 0 || len(deferred) == 0 {
		t.Fatal("the queue series are missing")
	}
	if len(total) != len(deferred) {
		t.Fatalf("the queue series are not aligned: %d vs %d", len(total), len(deferred))
	}
	for i := range total {
		if total[i].Value < deferred[i].Value {
			t.Fatalf("at %s the queue reports %.0f but %0.f are deferred",
				total[i].Time.Format("15:04:05"), total[i].Value, deferred[i].Value)
		}
	}
	peak := maxValue(total)
	if peak < 1000 {
		t.Fatalf("the queue never rose above %.0f, the incident is invisible in it", peak)
	}
}

// TestQueueAgeGrows is the alerting signal the exercise asks for: the age of the
// oldest message, which says how long the queue has been stuck, not how big it is.
func TestQueueAgeGrows(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	age := findSeries(rec, "postfix.qmgr.queue_age_seconds", nil)
	if len(age) < 10 {
		t.Fatalf("queue age emitted %d points", len(age))
	}
	if age[0].Value != 0 {
		t.Fatalf("the queue age starts at %.0f, it should be zero on a clear queue", age[0].Value)
	}
	last := age[len(age)-1].Value
	if last < 24*3600 {
		t.Fatalf("the queue age ends at %.0fs, want days: the outage began on Saturday", last)
	}
	for i := 1; i < len(age); i++ {
		if age[i].Value < 0 {
			t.Fatalf("negative queue age at %s", age[i].Time)
		}
	}
}
