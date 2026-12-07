// Package cli implements the shop-sim command line.
package cli

import (
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/rudisstein/shop-sim/internal/clock"
	"github.com/rudisstein/shop-sim/internal/otlp"
	"github.com/rudisstein/shop-sim/internal/scenario"
	"github.com/rudisstein/shop-sim/internal/timeline"
)

// Version is the build version, overridable at link time.
var Version = "0.1.0-dev"

// DefaultWindow is the compressed window used by instant and `load` runs. It
// maps the whole active story onto the last 45 minutes so that a default
// Prometheus accepts every backdated sample.
const DefaultWindow = 45 * time.Minute

// DefaultOTLP is the collector endpoint.
const DefaultOTLP = "localhost:4317"

// stringList is a repeatable string flag (--set a=b --set c=d).
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			*s = append(*s, part)
		}
	}
	return nil
}

// Options is the fully parsed command line of run/load/plan.
type Options struct {
	Scenario  string
	Variant   string
	Randomize bool
	Set       stringList
	Seed      uint64

	Speed  string
	Window time.Duration
	Anchor string

	OTLP      string
	OTLPProto string
	OTLPTLS   bool
	OTLPCA    string
	OTLPSkip  bool
	// Capture, when set, writes the OTLP records to that directory as JSONL
	// instead of sending them. No collector and no network are needed, which is
	// what lets the evaluation harness run on a machine without a container
	// runtime.
	Capture string
	// SimTags keeps the shop_sim.* identity attributes. They are off by default
	// so that an evaluation agent cannot read the fault variant off the resource
	// instead of investigating the data.
	SimTags  bool
	From     string
	To       string
	Phase    string
	KeepIdle bool

	Volume  float64
	Profile string
	Nasty   stringList
	DryRun  bool

	Control string
}

// RegisterFlags binds the shared options to a flag set.
func RegisterFlags(fs *flag.FlagSet, o *Options) {
	fs.StringVar(&o.Scenario, "scenario", "newsletter-leak", "embedded scenario name or path to a YAML file")
	fs.StringVar(&o.Variant, "variant", "", "fault preset (default: the scenario's default_variant)")
	fs.BoolVar(&o.Randomize, "randomize-variant", false, "draw every fault axis from the seed")
	fs.Var(&o.Set, "set", "override one axis, repeatable: --set mta_fault=bounce_after_5xx")
	fs.Uint64Var(&o.Seed, "seed", 0, "override the scenario seed (same seed, same data)")

	fs.StringVar(&o.Speed, "speed", "", "1 = real time, N = N times faster, max = as fast as the collector accepts")
	fs.DurationVar(&o.Window, "window", 0, fmt.Sprintf("compress the story into a wall window and backdate it (default %s in instant mode)", DefaultWindow))
	fs.StringVar(&o.Anchor, "anchor", "now", "now (end the story at the current time) or historical (use the scenario's story_origin)")

	fs.StringVar(&o.OTLP, "otlp", DefaultOTLP, "OTLP endpoint: host:port, http://host:port or https://host:port (TLS is implied by https:// and by port 443)")
	fs.StringVar(&o.OTLPProto, "otlp-protocol", "auto", "transport: auto (gRPC, then OTLP/HTTP), grpc or http")
	fs.BoolVar(&o.OTLPTLS, "otlp-tls", false, "force TLS for a bare host:port endpoint")
	fs.StringVar(&o.OTLPCA, "otlp-ca", "", "PEM bundle with the CA that signed the collector certificate (default: system roots)")
	fs.BoolVar(&o.OTLPSkip, "otlp-skip-verify", false, "do not verify the collector certificate (lab only)")
	fs.StringVar(&o.Capture, "capture", "", "write OTLP records as JSONL into this directory instead of sending them (no collector needed)")
	fs.BoolVar(&o.SimTags, "simtags", false, "keep the shop_sim.* identity attributes (off by default: an evaluation run must not name its own variant)")
	fs.StringVar(&o.From, "from", "", "start at this story offset, e.g. 2h")
	fs.StringVar(&o.To, "to", "", "stop at this story offset")
	fs.StringVar(&o.Phase, "phase", "", "start at the given phase id and run to the end")
	fs.BoolVar(&o.KeepIdle, "keep-idle", false, "do not collapse idle phases (nights and weekends)")

	fs.Float64Var(&o.Volume, "volume", 0, "traffic multiplier, 0 = use the profile (default 1.0)")
	fs.StringVar(&o.Profile, "profile", "vm", "volume profile: vm (full) or small (laptop)")
	fs.Var(&o.Nasty, "nasty", "opt-in traps: cardinality, spam, uncorrelated, noisy-events, or all")
	fs.BoolVar(&o.DryRun, "dry-run", false, "build everything, send nothing")

	fs.StringVar(&o.Control, "control", "", "serve the control API on this address, e.g. :8081")
}

// Runtime is everything resolved from the options, ready for the simulator.
type Runtime struct {
	Scenario   *scenario.Scenario
	Resolution scenario.Resolution
	Timeline   *timeline.Timeline
	Mapping    *timeline.Mapping
	Mode       clock.Mode
	// Origin is the wall time of story offset 0. Zero means "derive it".
	Origin time.Time
	// Speed is the scale for paced runs, zero for instant runs.
	Speed float64
	// Window is the compressed window for instant runs.
	Window time.Duration
	// Interval is the wall spacing between metric ticks.
	Interval time.Duration
	// Ticks is the number of ticks the run will emit.
	Ticks int
	// Seed is the effective seed.
	Seed uint64
	// Volume is the effective traffic multiplier.
	Volume float64
	// Nasty is the enabled trap set.
	Nasty map[string]bool
	// StoryFrom is the story offset the (possibly clipped) run starts at.
	StoryFrom time.Duration
	// SimTags is the effective identity-attribute switch (--simtags).
	SimTags bool
}

// NastyAll lists every trap, for `--nasty all`.
var NastyAll = []string{"cardinality", "spam", "uncorrelated", "noisy-events", "redherrings"}

const (
	NastyCardinality  = "cardinality"
	NastySpam         = "spam"
	NastyUncorrelated = "uncorrelated"
	NastyNoisyEvents  = "noisy-events"
	// NastyRedHerrings adds metrics that correlate with the incident but do not
	// explain it. They are off by default and absent entirely when unset: a
	// capture that always carried them would teach the wrong shape of dataset,
	// and a student would learn to read noise as signal.
	NastyRedHerrings = "redherrings"
)

// Resolve validates the options and builds the runtime.
//
// defaultSpeed applies when neither --speed nor --window was given: "1" for
// `run` and `plan`, "max" for `load`.
func Resolve(o Options, defaultSpeed string) (*Runtime, error) {
	sc, err := scenario.Load(o.Scenario)
	if err != nil {
		return nil, err
	}

	seed := o.Seed
	if seed == 0 {
		seed = sc.Metadata.Seed
	}

	res, err := sc.Resolve(scenario.ResolveOptions{
		Variant:   o.Variant,
		Randomize: o.Randomize,
		Set:       o.Set,
		Seed:      seed,
	})
	if err != nil {
		return nil, err
	}

	tl, err := timeline.Build(sc)
	if err != nil {
		return nil, err
	}

	from, to, err := storyRange(sc, o)
	if err != nil {
		return nil, err
	}
	rt := &Runtime{Scenario: sc, Resolution: res, Seed: seed, StoryFrom: from, SimTags: o.SimTags}

	if from > 0 || (to > 0 && to < tl.Story) {
		if o.Anchor == "historical" {
			return nil, fmt.Errorf("--anchor historical cannot be combined with --from/--to/--phase: pick one view of the story")
		}
		clipped, err := tl.Clip(from, to)
		if err != nil {
			return nil, err
		}
		tl = clipped
	}

	speedSet := strings.TrimSpace(o.Speed) != ""
	speed := strings.TrimSpace(o.Speed)
	if !speedSet {
		speed = defaultSpeed
	}
	if o.Window != 0 && speedSet && speed != "max" {
		return nil, fmt.Errorf("use either --window (instant, backdated) or --speed (paced), not both")
	}
	if o.Window != 0 {
		speed = "max"
	}

	keepIdle := o.KeepIdle
	switch {
	case speed == "max":
		if keepIdle {
			return nil, fmt.Errorf("--keep-idle only makes sense when running paced; instant runs always collapse idle phases")
		}
		window := o.Window
		if window == 0 {
			window = DefaultWindow
		}
		scale, err := timeline.WindowScale(tl, window)
		if err != nil {
			return nil, err
		}
		rt.Mode = clock.ModeInstant
		rt.Window = window
		rt.Mapping, err = timeline.NewMapping(tl, scale, false)
		if err != nil {
			return nil, err
		}
	default:
		s, err := parseSpeed(speed)
		if err != nil {
			return nil, err
		}
		rt.Mode = clock.ModePaced
		rt.Speed = s
		rt.Mapping, err = timeline.NewMapping(tl, s, keepIdle)
		if err != nil {
			return nil, err
		}
	}

	switch o.Anchor {
	case "now", "":
	case "historical":
		origin, err := sc.Metadata.OriginTime()
		if err != nil {
			return nil, err
		}
		rt.Origin = origin
	default:
		return nil, fmt.Errorf("--anchor must be now or historical, got %q", o.Anchor)
	}

	vol, err := resolveVolume(sc, o)
	if err != nil {
		return nil, err
	}
	rt.Volume = vol
	rt.Timeline = tl
	rt.Interval = sc.Volume.MetricInterval.Duration
	rt.Ticks = rt.Mapping.Ticks(rt.Interval)
	rt.Nasty, err = resolveNasty(o.Nasty)
	if err != nil {
		return nil, err
	}

	if o.OTLP == "" && o.Capture == "" {
		return nil, fmt.Errorf("--otlp endpoint or --capture directory is required")
	}
	// Validate the endpoint here so that plan and --dry-run fail on a typo
	// instead of only the run that actually dials.
	protocol, err := o.Protocol()
	if err != nil {
		return nil, err
	}
	if _, err := otlp.ParseEndpointFor(o.OTLP, o.TLSMode(), protocol); err != nil {
		return nil, err
	}
	return rt, nil
}

// TLSMode maps --otlp-tls onto the endpoint parser.
func (o Options) TLSMode() otlp.TLSMode {
	if o.OTLPTLS {
		return otlp.TLSOn
	}
	return otlp.TLSAuto
}

// Protocol maps --otlp-protocol onto the transport.
func (o Options) Protocol() (otlp.Protocol, error) {
	return otlp.ParseProtocol(o.OTLPProto)
}

func parseSpeed(s string) (float64, error) {
	var f float64
	if _, err := fmt.Sscanf(s, "%f", &f); err != nil {
		return 0, fmt.Errorf("--speed must be a number or max, got %q", s)
	}
	if f <= 0 {
		return 0, fmt.Errorf("--speed must be positive, got %q", s)
	}
	return f, nil
}

func storyRange(sc *scenario.Scenario, o Options) (time.Duration, time.Duration, error) {
	var from, to time.Duration
	if o.Phase != "" && (o.From != "" || o.To != "") {
		return 0, 0, fmt.Errorf("--phase cannot be combined with --from/--to")
	}
	if o.Phase != "" {
		p, err := sc.Phase(o.Phase)
		if err != nil {
			return 0, 0, err
		}
		off, err := sc.StoryOffset(o.Phase)
		if err != nil {
			return 0, 0, err
		}
		return off, off + p.Duration.Duration, nil
	}
	if o.From != "" {
		d, err := time.ParseDuration(o.From)
		if err != nil {
			return 0, 0, fmt.Errorf("--from: %w", err)
		}
		from = d
	}
	if o.To != "" {
		d, err := time.ParseDuration(o.To)
		if err != nil {
			return 0, 0, fmt.Errorf("--to: %w", err)
		}
		to = d
	}
	return from, to, nil
}

func resolveVolume(sc *scenario.Scenario, o Options) (float64, error) {
	if o.Volume != 0 {
		if o.Volume < 0 {
			return 0, fmt.Errorf("--volume must be positive")
		}
		return o.Volume, nil
	}
	switch o.Profile {
	case "vm", "":
		return defaultFloat(sc.Volume.ProfileVM, 1), nil
	case "small":
		return defaultFloat(sc.Volume.ProfileSmall, 0.2), nil
	default:
		return 0, fmt.Errorf("--profile must be vm or small, got %q", o.Profile)
	}
}

func defaultFloat(v, fallback float64) float64 {
	if v <= 0 {
		return fallback
	}
	return v
}

func resolveNasty(list stringList) (map[string]bool, error) {
	out := map[string]bool{}
	for _, item := range list {
		if item == "all" {
			for _, n := range NastyAll {
				out[n] = true
			}
			continue
		}
		known := false
		for _, n := range NastyAll {
			if n == item {
				known = true
				break
			}
		}
		if !known {
			return nil, fmt.Errorf("unknown --nasty value %q (known: %s, all)", item, strings.Join(NastyAll, ", "))
		}
		out[item] = true
	}
	return out, nil
}

// ModeDescription renders the pacing mode for humans.
func (r *Runtime) ModeDescription() string {
	if r.Mode == clock.ModeInstant {
		// The scale is story-seconds per wall-second, which is also
		// story-minutes per wall-minute.
		return fmt.Sprintf("instant, story compressed into %s (1 wall-minute = %.1f story-minutes)",
			r.Window, r.Mapping.Scale())
	}
	if r.Speed == 1 {
		return "paced, real time (1x)"
	}
	return fmt.Sprintf("paced, %.0fx (1 story-hour = %s)", r.Speed, time.Duration(float64(time.Hour)/r.Speed))
}
