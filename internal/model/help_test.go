package model

import "testing"

// TestEveryMetricCarriesHelpOrIsDeliberatelyBlank pins the metric descriptions.
//
// Grafana's metric browser and the panel query editor read Prometheus HELP
// metadata, which the collector fills from the OTLP Description field. A family
// with no description therefore shows up as a bare, type-less name, and a whole
// dataset of those looks generated - so the omission is treated as a defect
// unless it is one of the documented exceptions.
func TestEveryMetricCarriesHelpOrIsDeliberatelyBlank(t *testing.T) {
	// The one metric from a bought-in system. Its vendor ships no metadata, and
	// that asymmetry is realistic; inventing a description would be less honest
	// than leaving it empty.
	blankOnPurpose := map[string]bool{
		"ticketing.tickets.created_total": true,
	}

	for _, f := range Families() {
		help := Help(f.Name)
		switch {
		case blankOnPurpose[f.Name]:
			if help != "" {
				t.Errorf("%s is marked as blank on purpose, but has help %q", f.Name, help)
			}
		case help == "":
			t.Errorf("%s has no help text: add it to metricHelp in help.go", f.Name)
		}
	}
}

// TestHelpNamesAreRealMetrics keeps the help table from growing dead entries: a
// renamed metric would otherwise leave a description behind that nothing uses.
func TestHelpNamesAreRealMetrics(t *testing.T) {
	known := map[string]bool{}
	for _, f := range Families() {
		known[f.Name] = true
	}
	// Emitted but deliberately absent from Families(): these belong to the
	// opt-in traps, so they cost nothing in the default `plan` estimate. They
	// are still real series and still deserve a description.
	for _, name := range []string{
		"shop.request.info",                // --nasty cardinality
		"db.locks.waiting",                 // --nasty redherrings
		"db.locks.waited_total",            // --nasty redherrings
		"node_load1",                       // --nasty redherrings
		"node_memory_available_bytes",      // --nasty redherrings
		"node_network_receive_bytes_total", // --nasty redherrings
	} {
		known[name] = true
	}

	for _, name := range HelpNames() {
		if !known[name] {
			t.Errorf("metricHelp describes %q, which no family emits", name)
		}
	}
}

// TestHelpIsShortAndSingleLine keeps the text usable where it is displayed: a
// Grafana tooltip and a Prometheus HELP line are both one line.
func TestHelpIsShortAndSingleLine(t *testing.T) {
	for _, name := range HelpNames() {
		help := Help(name)
		if len(help) > 140 {
			t.Errorf("%s help is %d chars, too long for a HELP line", name, len(help))
		}
		for _, r := range help {
			if r == '\n' || r == '\t' {
				t.Errorf("%s help contains a control character", name)
				break
			}
		}
	}
}
