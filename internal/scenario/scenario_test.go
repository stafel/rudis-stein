package scenario

import (
	"strings"
	"testing"
	"time"
)

func load(t *testing.T) *Scenario {
	t.Helper()
	sc, err := Load("newsletter-leak")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return sc
}

func TestLoadEmbedded(t *testing.T) {
	sc := load(t)
	if sc.Metadata.Seed == 0 {
		t.Fatal("seed missing")
	}
	if got, want := sc.Cast.Subscribers, 12400; got != want {
		t.Fatalf("subscribers = %d, want %d", got, want)
	}
	if len(sc.VariantNames()) != 5 {
		t.Fatalf("want 5 presets, got %v", sc.VariantNames())
	}
}

// TestTimingsMatchTheDocumentation guards the numbers in SCENARIO.md: 7037
// minutes of story, 987 of them active.
func TestTimingsMatchTheDocumentation(t *testing.T) {
	sc := load(t)
	if got, want := sc.StoryDuration(), 7037*time.Minute; got != want {
		t.Fatalf("story duration = %s, want %s", got, want)
	}
	if got, want := sc.ActiveDuration(), 987*time.Minute; got != want {
		t.Fatalf("active duration = %s, want %s", got, want)
	}
}

// TestVariantsShareTimings enforces the rule that variants change faults only.
func TestVariantsShareTimings(t *testing.T) {
	sc := load(t)
	story := sc.StoryDuration()
	active := sc.ActiveDuration()
	for _, name := range sc.VariantNames() {
		res, err := sc.Resolve(ResolveOptions{Variant: name, Seed: sc.Metadata.Seed})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := res.Axes.Validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if sc.StoryDuration() != story || sc.ActiveDuration() != active {
			t.Fatalf("%s changed the timeline", name)
		}
	}
}

func TestResolveDefault(t *testing.T) {
	sc := load(t)
	res, err := sc.Resolve(ResolveOptions{Seed: sc.Metadata.Seed})
	if err != nil {
		t.Fatal(err)
	}
	if res.Name() != sc.DefaultVariant {
		t.Fatalf("resolved %q, want the default %q", res.Name(), sc.DefaultVariant)
	}
	if res.Axes.RecipientDisclosure != DisclosureToField {
		t.Fatalf("default variant should leak the To: field, got %q", res.Axes.RecipientDisclosure)
	}
	if len(res.Teaches) == 0 {
		t.Fatal("default preset lost its teaching notes")
	}
}

func TestResolveOverrides(t *testing.T) {
	sc := load(t)
	res, err := sc.Resolve(ResolveOptions{
		Variant: "leak-to-field",
		Set:     []string{"mta_fault=bounce_after_5xx", "recovery=restart_true"},
		Seed:    sc.Metadata.Seed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Axes.MTAFault != MTAFaultBounceAfter5xx || res.Axes.Recovery != RecoveryTrue {
		t.Fatalf("overrides not applied: %v", res.Axes.Pairs())
	}
	if res.Name() != "leak-to-field+custom" {
		t.Fatalf("name = %q", res.Name())
	}
	if len(res.Overrides) != 2 {
		t.Fatalf("want 2 recorded overrides, got %v", res.Overrides)
	}
}

func TestResolveRejectsUnknownValues(t *testing.T) {
	sc := load(t)
	cases := [][]string{
		{"mta_fault=nonsense"},
		{"not_an_axis=1"},
		{"mta_fault"}, // no value
	}
	for _, set := range cases {
		if _, err := sc.Resolve(ResolveOptions{Set: set, Seed: 1}); err == nil {
			t.Fatalf("expected an error for %v", set)
		}
	}
	if _, err := sc.Resolve(ResolveOptions{Variant: "nope", Seed: 1}); err == nil {
		t.Fatal("expected an error for an unknown variant")
	}
	if _, err := sc.Resolve(ResolveOptions{Variant: "leak-to-field", Randomize: true, Seed: 1}); err == nil {
		t.Fatal("expected an error when combining --variant and --randomize-variant")
	}
}

// TestRandomizeIsDeterministic: same seed, same point in the fault space.
func TestRandomizeIsDeterministic(t *testing.T) {
	sc := load(t)
	a, err := sc.Resolve(ResolveOptions{Randomize: true, Seed: 7})
	if err != nil {
		t.Fatal(err)
	}
	b, err := sc.Resolve(ResolveOptions{Randomize: true, Seed: 7})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(a.Axes.Pairs(), ",") != strings.Join(b.Axes.Pairs(), ",") {
		t.Fatalf("same seed produced different axes:\n%s\n%s", a.Axes.Pairs(), b.Axes.Pairs())
	}
	if err := a.Axes.Validate(); err != nil {
		t.Fatalf("randomized axes are invalid: %v", err)
	}

	// Every seed must land on a valid point, and the draws must actually vary.
	seen := map[string]bool{}
	for seed := uint64(1); seed <= 40; seed++ {
		res, err := sc.Resolve(ResolveOptions{Randomize: true, Seed: seed})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if err := res.Axes.Validate(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		seen[strings.Join(res.Axes.Pairs(), ",")] = true
	}
	if len(seen) < 5 {
		t.Fatalf("randomization is too concentrated: %d distinct axis sets in 40 seeds", len(seen))
	}
}

func TestInvalidScenarioFailsLoudly(t *testing.T) {
	bad := `apiVersion: sim/v1
metadata: {name: broken, seed: 1}
cast: {subscribers: 10}
volume: {baseline_rps: 1, metric_interval: 15s}
default_variant: only
variants:
  only:
    axes:
      recipient_disclosure: to_field
      mta_fault: retry_on_550
      queue_driver: newsletter_flood
      recovery: restart_true
      operator_action: none
phases:
  - {id: one, kind: active, duration: 5m}
  - {id: one, kind: active, duration: 5m}
`
	if _, err := decode(strings.NewReader(bad), "test"); err == nil ||
		!strings.Contains(err.Error(), "duplicate phase id") {
		t.Fatalf("want a duplicate phase error, got %v", err)
	}

	const typo = `apiVersion: sim/v1
metadata: {name: broken, seed: 1}
cast: {subscribers: 10}
volume: {baseline_rps: 1, metric_interval: 15s}
default_variant: only
variants: {only: {axes: {recipient_disclosure: to_field, mta_fault: retry_on_550, queue_driver: newsletter_flood, recovery: restart_true, operator_action: none}}}
phases:
  - {id: one, kind: active, durration: 5m}
`
	if _, err := decode(strings.NewReader(typo), "test"); err == nil {
		t.Fatal("a misspelled field must fail loudly, not be ignored")
	}
}
