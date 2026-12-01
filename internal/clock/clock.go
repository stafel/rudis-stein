// Package clock turns a timeline mapping into timestamps and pacing.
//
// Two things are kept apart on purpose:
//
//   - the timestamp origin, which decides where emitted samples land in wall
//     time (backdated into the last window in instant mode, "now" when running
//     live), and
//   - the pacing, which decides how long the process waits between ticks.
//
// Separating them is what allows one code path to both fill a 45 minute window
// in seconds (instant) and play the same story live at 1x or 50x.
package clock

import (
	"context"
	"fmt"
	"time"

	"github.com/rudisstein/shop-sim/internal/timeline"
)

// Mode is the pacing behaviour.
type Mode string

const (
	// ModePaced sleeps between ticks according to the mapping scale.
	ModePaced Mode = "paced"
	// ModeInstant sends as fast as the target accepts, with every sample
	// already backdated across the mapping span.
	ModeInstant Mode = "instant"
)

// Clock produces timestamps for story instants and paces emission.
type Clock struct {
	mode     Mode
	mapping  *timeline.Mapping
	origin   time.Time // wall time of story offset 0
	runStart time.Time // wall time the run actually started, for pacing
}

// Options configures a Clock.
type Options struct {
	// Mapping is the story-to-wall mapping.
	Mapping *timeline.Mapping
	// Mode selects pacing.
	Mode Mode
	// Origin is the wall time of story offset 0. The zero value means "derive
	// it": instant mode backdates so the story ends now, paced mode starts now.
	Origin time.Time
	// Now is injectable for tests. The zero value means time.Now.
	Now func() time.Time
}

// New builds a Clock.
func New(opts Options) (*Clock, error) {
	if opts.Mapping == nil {
		return nil, fmt.Errorf("clock: mapping is required")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	c := &Clock{mode: opts.Mode, mapping: opts.Mapping, runStart: now()}

	switch {
	case !opts.Origin.IsZero():
		c.origin = opts.Origin
	case opts.Mode == ModeInstant:
		// Backdate so that the last sample of the story lands "now".
		c.origin = c.runStart.Add(-opts.Mapping.Span())
	default:
		c.origin = c.runStart
	}
	return c, nil
}

// Mode returns the pacing mode.
func (c *Clock) Mode() Mode { return c.mode }

// Origin returns the wall time of story offset 0.
func (c *Clock) Origin() time.Time { return c.origin }

// Span returns the wall duration the whole story occupies.
func (c *Clock) Span() time.Duration { return c.mapping.Span() }

// Timestamp returns the wall time of a story instant. This is the value used
// for every emitted timestamp and log line: never time.Now.
func (c *Clock) Timestamp(story time.Duration) time.Time {
	return c.origin.Add(c.mapping.Offset(story))
}

// Wait blocks until the wall instant at which the given story time is due. It
// returns immediately in instant mode and is a no-op for story times already in
// the past, so a slow collector simply falls behind instead of stalling.
func (c *Clock) Wait(ctx context.Context, story time.Duration) error {
	if c.mode == ModeInstant {
		return ctx.Err()
	}
	due := c.runStart.Add(c.mapping.Offset(story))
	delay := time.Until(due)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Elapsed reports how far into the run the given story instant is, in wall time.
func (c *Clock) Elapsed(story time.Duration) time.Duration {
	return c.mapping.Offset(story)
}
