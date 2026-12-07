package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/rudisstein/shop-sim/internal/clock"
	"github.com/rudisstein/shop-sim/internal/control"
	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/otlp"
	"github.com/rudisstein/shop-sim/internal/scenario"
	"github.com/rudisstein/shop-sim/internal/sim"
)

// RunCommand implements `shop-sim run` and `shop-sim load`. `load` is the same
// engine with instant defaults, for pre-staging a student VM.
func RunCommand(name string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(out)
	var o Options
	RegisterFlags(fs, &o)
	if err := fs.Parse(args); err != nil {
		return err
	}

	defaultSpeed := "1"
	switch name {
	case "load":
		defaultSpeed = "max"
	case "serve":
		// A live run with the control API is the classroom default.
		defaultSpeed = "1"
		if o.Control == "" {
			o.Control = ":8081"
		}
	}
	rt, err := Resolve(o, defaultSpeed)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	clk, err := clock.New(clock.Options{Mapping: rt.Mapping, Mode: rt.Mode, Origin: rt.Origin})
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "shop-sim %s: %s / %s\n", name, rt.Scenario.Metadata.Name, rt.Resolution.Summary())
	fmt.Fprintf(out, "  seed %d, %s\n", rt.Seed, rt.ModeDescription())
	fmt.Fprintf(out, "  %d ticks x %s, story %s active, wall span %s\n",
		rt.Ticks, rt.Interval, rt.Timeline.Active, rt.Mapping.Span())

	first, last := clk.Timestamp(0), clk.Timestamp(rt.Timeline.Story)
	fmt.Fprintf(out, "  data from %s to %s\n", first.Format(time.RFC3339), last.Format(time.RFC3339))
	switch {
	case rt.Mode == clock.ModeInstant:
		fmt.Fprintf(out, "  backdated: the story ends now, so every sample lands in the last %s\n", rt.Window)
	case !rt.Origin.IsZero():
		fmt.Fprintf(out, "  historical: timestamps start at the scenario's story_origin, not at the wall clock\n")
	default:
		fmt.Fprintf(out, "  live: each tick is timestamped with the wall clock of that moment, nothing is backdated\n")
	}
	// An hour of apparent "lag" is almost always the timezone: this process
	// prints its own zone, while Prometheus, Loki and Grafana show UTC.
	if _, offset := first.Zone(); offset != 0 {
		fmt.Fprintf(out, "  first sample is %s UTC; this host is %s, backends usually show UTC\n",
			first.UTC().Format("15:04:05Z"), first.Format("MST"))
	}

	var sink emit.Sink = emit.NopSink{}
	var client *otlp.Client
	if o.DryRun {
		fmt.Fprintln(out, "  dry run: nothing is sent")
	} else {
		protocol, perr := o.Protocol()
		if perr != nil {
			return perr
		}
		client, err = otlp.New(ctx, otlp.Config{
			Endpoint:           o.OTLP,
			CaptureDir:         o.Capture,
			SimTags:            o.SimTags,
			Protocol:           protocol,
			TLSMode:            o.TLSMode(),
			CAFile:             o.OTLPCA,
			InsecureSkipVerify: o.OTLPSkip,
			DialTimeout:        5 * time.Second,
			Scenario:           rt.Scenario.Metadata.Name,
			Variant:            rt.Resolution.Name(),
			Seed:               rt.Seed,
			Notify:             func(msg string) { fmt.Fprintf(out, "  %s\n", msg) },
			VersionAt:          releaseVersions(clk, rt.Timeline, rt.Scenario),
		})
		if err != nil {
			return err
		}
		sink = client
		if o.Capture != "" {
			fmt.Fprintf(out, "  capturing to %s (no collector involved)\n", o.Capture)
		} else {
			fmt.Fprintf(out, "  exporting to %s\n", client.Describe())
		}
		if !client.Secure() && o.Capture == "" && (o.OTLPSkip || o.OTLPCA != "") {
			fmt.Fprintf(out, "  warning: %s is plaintext, so --otlp-ca/--otlp-skip-verify do nothing\n", o.OTLP)
		}
		if o.Capture == "" && client.Secure() && o.OTLPSkip {
			fmt.Fprintln(out, "  warning: collector certificate is not verified (--otlp-skip-verify)")
		}
	}
	if len(rt.Nasty) > 0 {
		fmt.Fprintf(out, "  traps enabled: %s\n", nastyNote(rt.Nasty))
	}

	// Optional control API, for driving a live run from a phone or browser.
	var ctl *control.Control
	if o.Control != "" && name == "serve" {
		ctl = control.New()
		srv := control.NewServer(ctl, func() map[string]any {
			out := map[string]any{
				"scenario": rt.Scenario.Metadata.Name,
				"variant":  rt.Resolution.Name(),
				"seed":     rt.Seed,
				"mode":     string(rt.Mode),
				"endpoint": o.OTLP,
			}
			if client != nil {
				out["endpoint"] = client.Describe()
				out["sent_metric_points"] = client.SentMetrics.Load()
				out["sent_logs"] = client.SentLogs.Load()
				out["sent_spans"] = client.SentSpans.Load()
				out["failed_batches"] = client.Failed.Load()
			}
			return out
		})
		go func() {
			if serr := srv.Serve(o.Control, out); serr != nil {
				fmt.Fprintf(out, "  control API stopped: %v\n", serr)
			}
		}()
	}

	if o.Capture != "" {
		if err := writeCaptureMeta(o.Capture, rt, name); err != nil {
			return err
		}
	}

	in := sim.Input{
		Scenario:   rt.Scenario,
		Resolution: rt.Resolution,
		Timeline:   rt.Timeline,
		Mapping:    rt.Mapping,
		Clock:      clk,
		Interval:   rt.Interval,
		Volume:     rt.Volume,
		Nasty:      rt.Nasty,
		Seed:       rt.Seed,
		Control:    ctl,
	}

	start := time.Now()
	stats, err := sim.Run(ctx, in, sink)
	if cerr := sink.Close(context.Background()); cerr != nil && err == nil {
		err = cerr
	}
	if client != nil {
		fmt.Fprintf(out, "  sent %d metric points, %d logs, %d spans\n",
			client.SentMetrics.Load(), client.SentLogs.Load(), client.SentSpans.Load())
		if client.Failed.Load() > 0 {
			fmt.Fprintf(out, "  %d export batches failed\n", client.Failed.Load())
		}
	}
	fmt.Fprintf(out, "done: %s (wall %.1fs)\n", stats, time.Since(start).Seconds())
	return err
}

// captureMeta is the sidecar a capture leaves next to the JSONL files. It is the
// answer key of the run - variant, seed, window and timeline - and is never
// shown to an evaluation agent, only to the oracle that scores its findings.
type captureMeta struct {
	Format      string            `json:"format"`
	SimVersion  string            `json:"sim_version"`
	Command     string            `json:"command"`
	Scenario    string            `json:"scenario"`
	Variant     string            `json:"variant"`
	Axes        map[string]string `json:"axes,omitempty"`
	Seed        uint64            `json:"seed"`
	Mode        string            `json:"mode"`
	Window      string            `json:"window,omitempty"`
	Interval    string            `json:"metric_interval"`
	Volume      float64           `json:"volume"`
	Nasty       []string          `json:"nasty,omitempty"`
	SimTags     bool              `json:"sim_tags"`
	Started     string            `json:"started"`
	Phases      []capturePhase    `json:"phases"`
	Story       string            `json:"story"`
	StoryActive string            `json:"story_active"`
}

type capturePhase struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Duration  string `json:"duration"`
	StoryFrom string `json:"story_from"`
}

func writeCaptureMeta(dir string, rt *Runtime, command string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("capture: create %s: %w", dir, err)
	}
	meta := captureMeta{
		Format:      "shop-sim-capture-meta-v1",
		SimVersion:  Version,
		Command:     command,
		Scenario:    rt.Scenario.Metadata.Name,
		Variant:     rt.Resolution.Name(),
		Axes:        axesMap(rt.Resolution.Axes),
		Seed:        rt.Seed,
		Mode:        string(rt.Mode),
		Interval:    rt.Interval.String(),
		Volume:      rt.Volume,
		SimTags:     rt.SimTags,
		Started:     time.Now().UTC().Format(time.RFC3339),
		Story:       rt.Timeline.Story.String(),
		StoryActive: rt.Timeline.Active.String(),
	}
	if rt.Window > 0 {
		meta.Window = rt.Window.String()
	}
	for _, seg := range rt.Timeline.Segments {
		meta.Phases = append(meta.Phases, capturePhase{
			ID:        seg.Phase.ID,
			Kind:      string(seg.Phase.Kind),
			Duration:  seg.Duration().String(),
			StoryFrom: seg.Start.String(),
		})
	}
	for name := range rt.Nasty {
		meta.Nasty = append(meta.Nasty, name)
	}
	body, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "run.json"), append(body, '\n'), 0o644)
}

// axesMap renders the effective axes for the capture sidecar.
func axesMap(a scenario.Axes) map[string]string {
	out := map[string]string{}
	for _, pair := range a.Pairs() {
		if k, v, ok := strings.Cut(pair, "="); ok {
			out[k] = v
		}
	}
	return out
}
