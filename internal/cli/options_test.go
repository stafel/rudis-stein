package cli

import (
	"testing"
	"time"

	"github.com/rudisstein/shop-sim/internal/clock"
	"github.com/rudisstein/shop-sim/internal/otlp"
)

func base() Options {
	return Options{Scenario: "newsletter-leak", OTLP: "localhost:4317", Profile: "vm", Anchor: "now"}
}

func TestModes(t *testing.T) {
	t.Run("default is real time", func(t *testing.T) {
		rt, err := Resolve(base(), "1")
		if err != nil {
			t.Fatal(err)
		}
		if rt.Mode != clock.ModePaced || rt.Speed != 1 {
			t.Fatalf("mode %v speed %v", rt.Mode, rt.Speed)
		}
		if rt.Mapping.Span() != rt.Timeline.Active {
			t.Fatalf("a 1x run must last the active story, got %s", rt.Mapping.Span())
		}
		// 987 active story minutes at 15s ticks.
		if got, want := rt.Ticks, 3948; got != want {
			t.Fatalf("ticks = %d, want %d", got, want)
		}
	})

	t.Run("speed up", func(t *testing.T) {
		o := base()
		o.Speed = "50"
		rt, err := Resolve(o, "1")
		if err != nil {
			t.Fatal(err)
		}
		if rt.Mode != clock.ModePaced || rt.Speed != 50 {
			t.Fatalf("mode %v speed %v", rt.Mode, rt.Speed)
		}
		// 987 story minutes at 50x = 19m44s, i.e. 79 ticks of 15s.
		if got, want := rt.Ticks, 79; got != want {
			t.Fatalf("ticks = %d, want %d", got, want)
		}
		if span := rt.Mapping.Span(); span.Round(time.Second) != 19*time.Minute+44*time.Second {
			t.Fatalf("wall span = %s", span)
		}
	})

	t.Run("window implies instant", func(t *testing.T) {
		o := base()
		o.Window = 45 * time.Minute
		rt, err := Resolve(o, "1")
		if err != nil {
			t.Fatal(err)
		}
		if rt.Mode != clock.ModeInstant {
			t.Fatalf("mode = %v, want instant", rt.Mode)
		}
		if rt.Mapping.Span() != 45*time.Minute {
			t.Fatalf("span = %s", rt.Mapping.Span())
		}
		if got, want := rt.Ticks, 180; got != want {
			t.Fatalf("ticks = %d, want %d", got, want)
		}
	})

	t.Run("load defaults to instant", func(t *testing.T) {
		rt, err := Resolve(base(), "max")
		if err != nil {
			t.Fatal(err)
		}
		if rt.Mode != clock.ModeInstant || rt.Window != DefaultWindow {
			t.Fatalf("mode %v window %s", rt.Mode, rt.Window)
		}
	})

	t.Run("conflicting pacing is rejected", func(t *testing.T) {
		o := base()
		o.Window = 45 * time.Minute
		o.Speed = "10"
		if _, err := Resolve(o, "1"); err == nil {
			t.Fatal("expected an error for --window with --speed")
		}
	})

	t.Run("keep-idle only makes sense when paced", func(t *testing.T) {
		o := base()
		o.Window = 45 * time.Minute
		o.KeepIdle = true
		if _, err := Resolve(o, "1"); err == nil {
			t.Fatal("expected an error for --keep-idle with instant mode")
		}
	})

	t.Run("keep-idle keeps the nights", func(t *testing.T) {
		o := base()
		o.Speed = "100"
		o.KeepIdle = true
		rt, err := Resolve(o, "1")
		if err != nil {
			t.Fatal(err)
		}
		if rt.Mapping.Span() != rt.Timeline.Story/100 {
			t.Fatalf("span = %s, story = %s", rt.Mapping.Span(), rt.Timeline.Story)
		}
	})
}

func TestClipToPhase(t *testing.T) {
	o := base()
	o.Phase = "db-command"
	o.Window = 45 * time.Minute
	rt, err := Resolve(o, "1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.Timeline.Segments) != 1 || rt.Timeline.Segments[0].Phase.ID != "db-command" {
		t.Fatalf("clip produced %d segments", len(rt.Timeline.Segments))
	}
	if got, want := rt.Timeline.Active, 2*time.Minute; got != want {
		t.Fatalf("clipped active = %s, want %s", got, want)
	}

	o.Anchor = "historical"
	if _, err := Resolve(o, "1"); err == nil {
		t.Fatal("--anchor historical with --phase must be rejected")
	}
}

func TestHistoricalAnchor(t *testing.T) {
	o := base()
	o.Anchor = "historical"
	rt, err := Resolve(o, "1")
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2024, 11, 29, 18, 0, 0, 0, time.FixedZone("CET", 3600))
	if !rt.Origin.Equal(want) {
		t.Fatalf("origin = %s, want %s", rt.Origin, want)
	}

	o.Anchor = "whenever"
	if _, err := Resolve(o, "1"); err == nil {
		t.Fatal("an unknown anchor must be rejected")
	}
}

func TestVariantAndVolumeResolution(t *testing.T) {
	o := base()
	o.Variant = "bounce-storm"
	rt, err := Resolve(o, "1")
	if err != nil {
		t.Fatal(err)
	}
	if rt.Resolution.Axes.MTAFault != "bounce_after_5xx" {
		t.Fatalf("wrong axes: %v", rt.Resolution.Axes.Pairs())
	}

	o = base()
	o.Volume = 0.1
	rt, err = Resolve(o, "1")
	if err != nil {
		t.Fatal(err)
	}
	if rt.Volume != 0.1 {
		t.Fatalf("volume = %v", rt.Volume)
	}

	o = base()
	o.Profile = "small"
	rt, err = Resolve(o, "1")
	if err != nil {
		t.Fatal(err)
	}
	if rt.Volume != 0.2 {
		t.Fatalf("small profile volume = %v, want 0.2", rt.Volume)
	}

	o = base()
	o.Profile = "tiny"
	if _, err := Resolve(o, "1"); err == nil {
		t.Fatal("an unknown profile must be rejected")
	}

	o = base()
	o.Nasty = stringList{"all"}
	rt, err = Resolve(o, "1")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range NastyAll {
		if !rt.Nasty[n] {
			t.Fatalf("trap %q not enabled", n)
		}
	}

	o = base()
	o.Nasty = stringList{"nonsense"}
	if _, err := Resolve(o, "1"); err == nil {
		t.Fatal("an unknown trap must be rejected")
	}
}

func TestSeedOverride(t *testing.T) {
	o := base()
	o.Seed = 99
	rt, err := Resolve(o, "1")
	if err != nil {
		t.Fatal(err)
	}
	if rt.Seed != 99 {
		t.Fatalf("seed = %d", rt.Seed)
	}
	// Without an override the scenario seed wins.
	rt, err = Resolve(base(), "1")
	if err != nil {
		t.Fatal(err)
	}
	if rt.Seed != 20241201 {
		t.Fatalf("seed = %d, want the scenario seed", rt.Seed)
	}
}

// TestOTLPEndpointValidation keeps plan and --dry-run honest: a malformed
// endpoint must be reported before anything dials, and the URL forms operators
// type must be accepted.
func TestOTLPEndpointValidation(t *testing.T) {
	accepted := []string{
		"localhost:4317",
		"otelcol.maus.local:443",
		"https://otelcol.maus.local",
		"https://otelcol.maus.local:4317",
		"http://localhost:4317",
		"https://otelcol.maus.local/v1/traces",
		"https://gateway.maus.local/otel",
	}
	for _, endpoint := range accepted {
		o := base()
		o.OTLP = endpoint
		if _, err := Resolve(o, "1"); err != nil {
			t.Fatalf("endpoint %q rejected: %v", endpoint, err)
		}
	}

	for _, endpoint := range []string{"", "postgres://localhost:5432", "localhost:notaport"} {
		o := base()
		o.OTLP = endpoint
		if _, err := Resolve(o, "1"); err == nil {
			t.Fatalf("endpoint %q was accepted", endpoint)
		}
	}

	o := base()
	o.OTLPProto = "udp"
	if _, err := Resolve(o, "1"); err == nil {
		t.Fatal("an unknown --otlp-protocol must be rejected")
	}
}

// TestTLSModeFlag checks the --otlp-tls override reaches the parser.
func TestTLSModeFlag(t *testing.T) {
	if got := base().TLSMode(); got != otlp.TLSAuto {
		t.Fatalf("default TLS mode = %v, want auto", got)
	}
	o := base()
	o.OTLPTLS = true
	if got := o.TLSMode(); got != otlp.TLSOn {
		t.Fatalf("--otlp-tls TLS mode = %v, want on", got)
	}
}
