package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/rudisstein/shop-sim/internal/clock"
	"github.com/rudisstein/shop-sim/internal/model"
	"github.com/rudisstein/shop-sim/internal/scenario"
	"github.com/rudisstein/shop-sim/internal/sim"
)

// Plan prints what a configured run would do, without sending anything. It is
// the answer to "is this too much for my VM" and "what will my students see".
func Plan(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(out)
	var o Options
	RegisterFlags(fs, &o)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rt, err := Resolve(o, "1")
	if err != nil {
		return err
	}
	return printPlan(out, rt, o)
}

func printPlan(out io.Writer, rt *Runtime, o Options) error {
	sc := rt.Scenario

	fmt.Fprintf(out, "scenario   %s  (%s)\n", sc.Metadata.Name, sc.Source())
	fmt.Fprintf(out, "variant    %s\n", rt.Resolution.Summary())
	if len(rt.Resolution.Teaches) > 0 {
		fmt.Fprintf(out, "teaches    %s\n", strings.Join(rt.Resolution.Teaches, "; "))
	}
	fmt.Fprintf(out, "seed       %d\n", rt.Seed)
	fmt.Fprintf(out, "mode       %s\n", rt.ModeDescription())

	storyPerTick := time.Duration(float64(rt.Interval) * rt.Mapping.Scale())
	fmt.Fprintf(out, "ticks      %d x %s wall  (%s of story per tick)\n", rt.Ticks, rt.Interval, storyPerTick)

	volNote := fmt.Sprintf("%.2f (profile %s)", rt.Volume, profileName(o))
	if o.Volume != 0 {
		volNote = fmt.Sprintf("%.2f (--volume)", rt.Volume)
	}
	fmt.Fprintf(out, "volume     %s\n", volNote)
	fmt.Fprintf(out, "nasty      %s\n", nastyNote(rt.Nasty))
	fmt.Fprintf(out, "story      %s active, %s total (idle collapsed)\n", rt.Timeline.Active, rt.Timeline.Story)
	fmt.Fprintf(out, "wall span  %s\n\n", rt.Mapping.Span())

	fmt.Fprintln(out, "STORY TIMELINE (wall offsets relative to the run start)")
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PHASE\tKIND\tDURATION\tSTORY TIME\tWALL START\tWALL LEN\tWHAT HAPPENS")
	for _, seg := range rt.Timeline.Segments {
		off := rt.Mapping.Offset(seg.Start)
		wallLen := rt.Mapping.Offset(seg.End) - off
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			seg.Phase.ID,
			seg.Phase.Kind,
			seg.Duration(),
			seg.Phase.StoryLabel,
			fmtWall(off),
			wallLen.Truncate(time.Second),
			seg.Phase.Label,
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	e := sim.EstimateRun(sc, rt.Timeline, rt.Volume, rt.Ticks, rt.Interval)
	fmt.Fprintf(out, "\nVOLUME\n  %s\n", e)
	fmt.Fprintf(out, "  metric families: %d, up to %d series, %d Prometheus samples per scrape\n",
		len(model.Families()), e.Series, e.SamplesPerScrape)
	fmt.Fprintf(out, "  OTLP data points are an upper bound; a status or label that does not occur in a tick is not sent\n")
	fmt.Fprintf(out, "  story facts: %d subscribers, %d blocked recipients, %.1f MiB message, %.0f GiB spool\n",
		sc.Cast.Subscribers, sc.Cast.BlockedRecipients,
		float64(sc.Cast.MessageBytes)/(1024*1024), float64(sc.Cast.SpoolMaxBytes)/(1024*1024*1024))

	campaignBytes := float64(sc.Cast.MessageBytes) * float64(sc.Cast.Subscribers) / (1024 * 1024 * 1024)
	fmt.Fprintf(out, "  campaign payload: %.1f GiB outbound in one message to %d recipients\n",
		campaignBytes, sc.Cast.Subscribers)

	for _, w := range warnings(rt) {
		fmt.Fprintf(out, "\nWARNING  %s\n", w)
	}
	return nil
}

func warnings(rt *Runtime) []string {
	var w []string
	if rt.Mode == clock.ModeInstant && rt.Window >= 2*time.Hour {
		w = append(w, fmt.Sprintf(
			"--window %s backdates samples up to %s; a default Prometheus 2.x rejects appends older than about 2h "+
				"(out of bounds). Use --window 45m or 90m, Mimir, or --anchor historical.",
			rt.Window, rt.Window))
	}
	if rt.Ticks < 60 {
		w = append(w, fmt.Sprintf(
			"only %d ticks: short phases get very few points. Use a longer --window or a slower --speed for detailed graphs.",
			rt.Ticks))
	}
	if len(rt.Nasty) > 0 {
		w = append(w, "trap signals are enabled; expect cardinality spikes and log volume far above the estimates")
	}
	return w
}

func fmtWall(d time.Duration) string {
	d = d.Truncate(time.Second)
	if d == 0 {
		return "0s"
	}
	return d.String()
}

func profileName(o Options) string {
	if o.Profile == "" {
		return "vm"
	}
	return o.Profile
}

func nastyNote(n map[string]bool) string {
	if len(n) == 0 {
		return "none (opt in with --nasty)"
	}
	keys := make([]string, 0, len(n))
	for k := range n {
		keys = append(keys, k)
	}
	return strings.Join(keys, ", ")
}

// Variants prints the preset matrix and the axis registry. With --randomize it
// also shows which point in the fault space the given seed selects, so the pick
// can be reproduced on every student machine.
func Variants(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("variants", flag.ContinueOnError)
	fs.SetOutput(out)
	var o Options
	var randomize bool
	fs.StringVar(&o.Scenario, "scenario", "newsletter-leak", "embedded scenario name or path to a YAML file")
	fs.Uint64Var(&o.Seed, "seed", 0, "seed for --randomize-variant (default: the scenario seed)")
	fs.Var(&o.Set, "set", "override one axis, repeatable")
	fs.BoolVar(&randomize, "randomize-variant", false, "show the axis set this seed selects")
	if err := fs.Parse(args); err != nil {
		return err
	}
	o.Randomize = randomize
	sc, err := scenario.Load(o.Scenario)
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "scenario %s, default variant: %s\n\n", sc.Metadata.Name, sc.DefaultVariant)
	fmt.Fprint(out, sc.VariantMatrix())
	fmt.Fprintf(out, "\n* = default\n\nAXES\n%s\n", scenario.AxisHelp())

	fmt.Fprintln(out, "PRESETS")
	for _, name := range sc.VariantNames() {
		v := sc.Variants[name]
		fmt.Fprintf(out, "  %-16s %s\n", name, v.Description)
		for _, t := range v.Teaches {
			fmt.Fprintf(out, "  %-16s   - %s\n", "", t)
		}
	}

	seed := o.Seed
	if seed == 0 {
		seed = sc.Metadata.Seed
	}
	if o.Randomize {
		res, err := sc.Resolve(scenario.ResolveOptions{Randomize: true, Set: o.Set, Seed: seed})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "\nRANDOMIZED DRAW for seed %d\n  %s\n", seed, strings.Join(res.Axes.Pairs(), "\n  "))
		fmt.Fprintf(out, "  reproducible on every machine: --randomize-variant --seed %d\n", seed)
	}
	return nil
}

// PrintVersion writes the version banner.
func PrintVersion(out io.Writer) {
	fmt.Fprintf(out, "shop-sim %s\n", Version)
}

// Usage writes the command overview.
func Usage(out io.Writer) {
	fmt.Fprint(out, `shop-sim — synthetic OpenTelemetry for the rudisautoteile.ch newsletter incident

usage:
  shop-sim plan     [flags]   print the timeline, the resolved variant and the volume; sends nothing
  shop-sim variants [flags]   list fault presets and axes; --randomize shows the seed's pick
  shop-sim version

common flags:
  --scenario NAME|PATH   embedded incident or a YAML file (default newsletter-leak)
  --variant NAME         fault preset (default: the scenario's default_variant)
  --randomize-variant    draw every fault axis from the seed
  --set axis=value       override one axis, repeatable
  --seed N               override the scenario seed
  --speed 1|N|max        1 = real time (timestamps follow the wall clock),
                         N = N times faster, max = instant and backdated
  --window 45m           instant mode: compress the story into this wall window
  --anchor now|historical  historical replays the scenario week (2024), not today
  --otlp ENDPOINT        OTLP collector: host:port, http://host:port or https://host:port
                         (TLS is implied by https:// and by port 443)
  --otlp-protocol P      auto (gRPC, then OTLP/HTTP), grpc or http
  --otlp-tls             force TLS for a bare host:port endpoint
  --otlp-ca PATH         PEM bundle with the CA that signed the collector certificate
  --otlp-skip-verify     do not verify the collector certificate (lab only)
  --capture DIR          write the OTLP records as JSONL instead of sending them
                         (no collector, no network; used by the evaluation harness)
  --simtags              keep the shop_sim.* identity attributes on every resource
                         (off by default, so an evaluation run cannot read its own
                         fault variant off the data)
  --volume F             traffic multiplier (default: profile vm = 1.0)
  --nasty LIST           opt-in traps: cardinality, spam, uncorrelated, noisy-events,
                         redherrings, all

`)
	fmt.Fprint(out, scenario.AxisHelp())
}
