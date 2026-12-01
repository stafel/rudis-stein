// Package timeline turns a scenario's phase list into a story timeline and maps
// story time onto wall-clock time.
//
// Story time is the incident's own clock: offset 0 is the start of the story and
// durations are the ones declared in the scenario. Idle phases (nights,
// weekends) keep advancing story time but, by default, take no wall time. That
// collapse is what makes a five-day incident watchable in twenty minutes, while
// still leaving a genuine hole in the emitted series.
package timeline

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/rudisstein/shop-sim/internal/scenario"
)

// Segment is one phase placed on the story timeline.
type Segment struct {
	Phase *scenario.Phase
	Start time.Duration // story offset of the phase start
	End   time.Duration // story offset of the phase end
}

// Active reports whether the segment emits signals.
func (s Segment) Active() bool { return s.Phase.Kind == scenario.KindActive }

// Duration is the segment's story length.
func (s Segment) Duration() time.Duration { return s.End - s.Start }

// Timeline is the ordered phase list with computed story offsets.
type Timeline struct {
	// Name is the scenario name, kept for messages.
	Name string
	// Segments are in story order and cover the story without gaps.
	Segments []Segment
	// Story is the total story length including idle.
	Story time.Duration
	// Active is the emit-worthy story length.
	Active time.Duration
}

// Build places the scenario phases on the story timeline.
func Build(sc *scenario.Scenario) (*Timeline, error) {
	tl := &Timeline{Name: sc.Metadata.Name}
	var off time.Duration
	for _, p := range sc.Phases {
		d := p.Duration.Duration
		tl.Segments = append(tl.Segments, Segment{Phase: p, Start: off, End: off + d})
		off += d
		if p.Kind == scenario.KindActive {
			tl.Active += d
		}
	}
	tl.Story = off
	if tl.Active <= 0 {
		return nil, fmt.Errorf("timeline has no active time")
	}
	return tl, nil
}

// SegmentAt returns the segment containing the story offset.
func (tl *Timeline) SegmentAt(story time.Duration) (Segment, int) {
	i := sort.Search(len(tl.Segments), func(i int) bool {
		return tl.Segments[i].End > story
	})
	if i == len(tl.Segments) {
		i = len(tl.Segments) - 1
	}
	return tl.Segments[i], i
}

// PhaseAt returns the phase containing the story offset.
func (tl *Timeline) PhaseAt(story time.Duration) *scenario.Phase {
	seg, _ := tl.SegmentAt(story)
	return seg.Phase
}

// Clip restricts the timeline to the story range [from,to). A zero from or to
// means "from the start" or "to the end". Phase durations are adjusted so that
// displays show the visible span.
func (tl *Timeline) Clip(from, to time.Duration) (*Timeline, error) {
	if to <= 0 || to > tl.Story {
		to = tl.Story
	}
	if from < 0 {
		from = 0
	}
	if from >= to {
		return nil, fmt.Errorf("empty story range: from %s to %s", from, to)
	}

	out := &Timeline{Name: tl.Name}
	var off time.Duration
	for _, seg := range tl.Segments {
		start := max(seg.Start, from)
		end := min(seg.End, to)
		if end <= start {
			continue
		}
		p := *seg.Phase
		p.Duration = scenario.Duration{Duration: end - start}
		out.Segments = append(out.Segments, Segment{Phase: &p, Start: off, End: off + p.Duration.Duration})
		off += p.Duration.Duration
		if p.Kind == scenario.KindActive {
			out.Active += p.Duration.Duration
		}
	}
	if len(out.Segments) == 0 || out.Active <= 0 {
		return nil, fmt.Errorf("story range %s..%s contains no active phase", from, to)
	}
	out.Story = off
	return out, nil
}

// Mapping maps story time onto wall-clock offsets at a fixed scale.
//
// Scale is story-seconds per wall-second: 1 at real time, 50 for --speed 50,
// and Active/window for compressed loading. Collapsed idle phases have zero
// wall length, so several story instants map to the same wall instant; that is
// intentional (it is how a five-day story fits into 45 minutes).
type Mapping struct {
	tl       *Timeline
	scale    float64
	keepIdle bool

	// offs holds the wall offset of each segment start, in nanoseconds as a
	// float. Working in float keeps repeated division from accumulating a
	// rounding error across segments, which would otherwise make the window
	// short by a few microseconds and shift every tick.
	offs []float64
	span float64
}

// NewMapping builds the mapping. scale must be positive. With keepIdle the idle
// phases keep their wall length instead of collapsing.
func NewMapping(tl *Timeline, scale float64, keepIdle bool) (*Mapping, error) {
	if scale <= 0 {
		return nil, fmt.Errorf("scale must be positive, got %v", scale)
	}
	m := &Mapping{tl: tl, scale: scale, keepIdle: keepIdle, offs: make([]float64, len(tl.Segments))}
	var off float64
	for i, seg := range tl.Segments {
		m.offs[i] = off
		if seg.Active() || keepIdle {
			off += float64(seg.Duration().Nanoseconds()) / scale
		}
	}
	m.span = off
	return m, nil
}

// WindowScale returns the scale that maps the active story time onto a wall
// window, for compressed loading.
func WindowScale(tl *Timeline, window time.Duration) (float64, error) {
	if window <= 0 {
		return 0, fmt.Errorf("window must be positive, got %s", window)
	}
	return tl.Active.Seconds() / window.Seconds(), nil
}

// Scale returns story-seconds per wall-second.
func (m *Mapping) Scale() float64 { return m.scale }

// Span is the total wall duration the mapped timeline occupies.
func (m *Mapping) Span() time.Duration { return time.Duration(m.span) }

// Timeline returns the mapped timeline.
func (m *Mapping) Timeline() *Timeline { return m.tl }

// KeepIdle reports whether idle phases keep their wall length.
func (m *Mapping) KeepIdle() bool { return m.keepIdle }

// Offset converts a story offset into a wall offset from story start.
func (m *Mapping) Offset(story time.Duration) time.Duration {
	if story <= 0 {
		return 0
	}
	if story >= m.tl.Story {
		return time.Duration(m.span)
	}
	i := sort.Search(len(m.tl.Segments), func(i int) bool {
		return m.tl.Segments[i].End > story
	})
	if i == len(m.tl.Segments) {
		return time.Duration(m.span)
	}
	seg := m.tl.Segments[i]
	if !seg.Active() && !m.keepIdle {
		return time.Duration(m.offs[i])
	}
	return time.Duration(m.offs[i] + float64((story-seg.Start).Nanoseconds())/m.scale)
}

// StoryAt converts a wall offset back into story time. Because collapsed idle
// phases have zero wall length, the result is the first story instant that maps
// to the offset.
func (m *Mapping) StoryAt(off time.Duration) time.Duration {
	if off <= 0 {
		return 0
	}
	if float64(off) >= m.span {
		return m.tl.Story
	}
	i := sort.Search(len(m.offs), func(i int) bool { return m.offs[i] > float64(off) }) - 1
	if i < 0 {
		i = 0
	}
	seg := m.tl.Segments[i]
	delta := float64(off) - m.offs[i]
	if !seg.Active() && !m.keepIdle {
		return seg.End
	}
	return seg.Start + time.Duration(delta*m.scale)
}

// Ticks returns the number of wall-spaced ticks of the given interval that fit
// in the mapping, at least one.
func (m *Mapping) Ticks(interval time.Duration) int {
	if interval <= 0 || m.span <= 0 {
		return 1
	}
	n := int(math.Ceil(m.span / float64(interval)))
	if n < 1 {
		return 1
	}
	return n
}
