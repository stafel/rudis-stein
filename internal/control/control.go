// Package control lets the facilitator drive a live run.
//
// The only state it holds is "paused" and the progress counters the engine
// publishes each tick. Pausing is safe at any tick boundary: the engine only
// consults it between ticks, so a paused run is byte-identical to an
// uninterrupted one once resumed.
package control

import (
	"context"
	"sync"
	"time"
)

// Control coordinates a running simulation with the HTTP control API.
type Control struct {
	mu       sync.Mutex
	paused   bool
	resumeCh chan struct{}

	ticks   int
	story   time.Duration
	phase   string
	started time.Time
}

// New returns a running (not paused) Control.
func New() *Control {
	return &Control{resumeCh: make(chan struct{}), started: time.Now()}
}

// Pause stops the engine at the next tick boundary.
func (c *Control) Pause() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.paused {
		c.paused = true
		c.resumeCh = make(chan struct{})
	}
}

// Resume continues a paused run.
func (c *Control) Resume() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused {
		c.paused = false
		close(c.resumeCh)
	}
}

// Paused reports the current state.
func (c *Control) Paused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused
}

// Wait blocks while the run is paused. It returns the context error if the run
// is cancelled while paused.
func (c *Control) Wait(ctx context.Context) error {
	for {
		c.mu.Lock()
		paused, ch := c.paused, c.resumeCh
		c.mu.Unlock()
		if !paused {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// Progress is published by the engine.
type Progress struct {
	Ticks int
	Story time.Duration
	Phase string
}

// SetProgress records the engine's position.
func (c *Control) SetProgress(p Progress) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ticks = p.Ticks
	c.story = p.Story
	c.phase = p.Phase
}

// Snapshot is a read-only view for /status.
type Snapshot struct {
	Paused  bool
	Ticks   int
	Story   time.Duration
	Phase   string
	Elapsed time.Duration
}

// Snapshot returns the current state.
func (c *Control) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Snapshot{
		Paused:  c.paused,
		Ticks:   c.ticks,
		Story:   c.story,
		Phase:   c.phase,
		Elapsed: time.Since(c.started),
	}
}
