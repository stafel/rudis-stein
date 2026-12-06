package sim

import (
	"fmt"
	"time"

	"github.com/rudisstein/shop-sim/internal/model"
	"github.com/rudisstein/shop-sim/internal/scenario"
	"github.com/rudisstein/shop-sim/internal/timeline"
)

// Estimate is a dry-run forecast of what a configured run will send.
//
// Two different unit systems are reported on purpose:
//
//   - OTLP data points, which is what the exporter actually sends, and
//   - Prometheus samples, which is what the backend stores once an OTLP
//     histogram has been expanded into classic per-bucket series (the default
//     behaviour of the collector's Prometheus exporter).
//
// The second number is roughly ten times the first and is the one that decides
// whether a small VM survives.
type Estimate struct {
	// Ticks is the number of wall-spaced emission ticks.
	Ticks int
	// Interval is the wall spacing of ticks.
	Interval time.Duration
	// Requests is the number of simulated HTTP requests across the active story.
	Requests int64
	// Spans is the number of spans, after sampling.
	Spans int64
	// LogLines is the number of log records.
	LogLines int64
	// ActiveStory is the emit-worthy story duration the estimate covers.
	ActiveStory time.Duration
	// Volume is the applied volume factor.
	Volume float64
	// Series is the number of distinct metric series.
	Series int
	// SamplesPerScrape is the Prometheus sample count of one scrape.
	SamplesPerScrape int
}

// DataPointsUpperBound is the OTLP data point count if every series is present
// in every tick. Real runs are lower: a status code or a label combination that
// does not occur in a tick produces no point.
func (e Estimate) DataPointsUpperBound() int64 { return int64(e.Ticks) * int64(e.Series) }

// Samples is the Prometheus sample count over the whole run.
func (e Estimate) Samples() int64 { return int64(e.Ticks) * int64(e.SamplesPerScrape) }

// Bytes renders a rough uncompressed payload size, for "is this too big for the
// VM" decisions. These are raw OTLP payload estimates, not backend storage.
func (e Estimate) Bytes() int64 {
	const (
		spanBytes   = 420
		logBytes    = 190
		metricBytes = 34
	)
	return e.Spans*spanBytes + e.LogLines*logBytes + (e.DataPointsUpperBound())*metricBytes
}

// String renders a human readable summary.
func (e Estimate) String() string {
	return fmt.Sprintf(
		"%d ticks x %s: up to %d OTLP data points, ~%d Prometheus samples, %d spans, %d log lines, %d requests, ~%s raw",
		e.Ticks, e.Interval, e.DataPointsUpperBound(), e.Samples(), e.Spans, e.LogLines,
		e.Requests, humanBytes(e.Bytes()),
	)
}

// EstimateRun forecasts the volume of a run.
//
// The model follows what the emitters actually do:
//   - background traffic is Poisson at cast.volume.baseline_rps over the active
//     story, scaled by the volume factor;
//   - each traced request produces four spans;
//   - each request produces one access log line and 0.35 application log lines;
//   - the campaign produces one queue line per recipient and at most 300 retry
//     lines per active story minute (the MTA log storm, capped and scaled by
//     --volume);
//   - the relay submits ~1.3 ordinary messages per active story minute (order
//     confirmations follow the order rate, tickets and password resets are
//     background), each producing one MTA log line, a second line when the MTA
//     refuses it, and two spans at the sampling rate;
//   - metrics are emitted once per wall tick, so an instant run (short wall
//     span, backdated) produces far fewer samples than a live 1x run.
func EstimateRun(sc *scenario.Scenario, tl *timeline.Timeline, volume float64, ticks int, interval time.Duration) Estimate {
	e := Estimate{
		Ticks:            ticks,
		Interval:         interval,
		Series:           model.SeriesPerScrape(),
		SamplesPerScrape: model.SamplesPerScrape(),
		ActiveStory:      tl.Active,
		Volume:           volume,
	}

	seconds := tl.Active.Seconds()
	minutes := tl.Active.Minutes()

	requests := int64(sc.Volume.BaselineRPS * volume * seconds)
	sampled := sc.Volume.SpanSampling
	recipients := int64(sc.Cast.Subscribers)

	// Retries only produce lines while a phase is active, and they stop once the
	// longest ladder step (16h) after the last campaign send has passed.
	winFrom, winTo := campaignWindow(tl)
	retryMinutes := activeMinutesBetween(tl, winFrom, winTo)
	retryLines := int64(180 * clamp(volume, 0.05, 1) * retryMinutes)

	// Ordinary mail through the relay: ~1.3 messages per active minute, each
	// with one MTA line and a second one when the spool refuses it.
	ordinary := int64(minutes * 1.3)

	e.Requests = requests
	e.Spans = int64(float64(requests)*sampled*3) + recipients/3 + int64(float64(ordinary)*sampled*2)
	e.LogLines = requests +
		int64(float64(requests)*0.35) +
		recipients + // one queue line per recipient
		retryLines +
		ordinary*3/2 + // MTA line per message, plus the relay warning on rejects
		int64(400) + // helpdesk, CAB, deploy, CI output
		int64(minutes*0.5)
	return e
}

// campaignWindow returns the story range during which retry lines can occur.
func campaignWindow(tl *timeline.Timeline) (time.Duration, time.Duration) {
	var start, end time.Duration
	for _, seg := range tl.Segments {
		if seg.Phase.ID == "campaign" {
			start, end = seg.Start, seg.End
		}
	}
	if end == 0 {
		return 0, tl.Story
	}
	return start, end + 16*time.Hour
}

func activeMinutesBetween(tl *timeline.Timeline, from, to time.Duration) float64 {
	total := 0.0
	for _, seg := range tl.Segments {
		if !seg.Active() {
			continue
		}
		lo, hi := max(seg.Start, from), min(seg.End, to)
		if hi > lo {
			total += (hi - lo).Minutes()
		}
	}
	return total
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func humanBytes(b int64) string {
	const unit = 1000
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "kMGTPE"[exp])
}
