package sim

import (
	"encoding/hex"
	"testing"
)

// TestChildrenStayInsideTheirParents enforces the trace invariant every backend
// relies on: a child starts at or after its parent and ends at or before it.
// Violations are an instant "this data is fake" signal, and duration arithmetic
// in Tempo or Grafana assumes the nesting holds.
func TestChildrenStayInsideTheirParents(t *testing.T) {
	for _, variant := range []string{"leak-to-field", "bounce-storm", "clean-run"} {
		rec, _ := runScenario(t, runConfig{variant: variant})

		byID := map[string]int{}
		for i, s := range rec.spans {
			byID[hex.EncodeToString(s.SpanID)] = i
		}
		checked := 0
		for _, child := range rec.spans {
			if len(child.ParentSpanID) == 0 {
				continue
			}
			idx, ok := byID[hex.EncodeToString(child.ParentSpanID)]
			if !ok {
				continue
			}
			parent := rec.spans[idx]
			checked++
			if child.Start.Before(parent.Start) {
				t.Fatalf("%s: %s starts before its parent %s", variant, child.Name, parent.Name)
			}
			if child.End.After(parent.End) {
				t.Fatalf("%s: %s ends %s after its parent %s",
					variant, child.Name, child.End.Sub(parent.End), parent.Name)
			}
		}
		if checked < 10 {
			t.Fatalf("%s: only %d parent/child pairs checked", variant, checked)
		}
	}
}
