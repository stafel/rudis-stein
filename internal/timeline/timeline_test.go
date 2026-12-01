package timeline

import (
	"testing"
	"time"

	"github.com/rudisstein/shop-sim/internal/scenario"
)

func build(t *testing.T) (*scenario.Scenario, *Timeline) {
	t.Helper()
	sc, err := scenario.Load("newsletter-leak")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	tl, err := Build(sc)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return sc, tl
}

func TestSegmentsAreContiguous(t *testing.T) {
	sc, tl := build(t)
	var want time.Duration
	for i, seg := range tl.Segments {
		if seg.Start != want {
			t.Fatalf("segment %d starts at %s, want %s", i, seg.Start, want)
		}
		if seg.End <= seg.Start {
			t.Fatalf("segment %d is empty", i)
		}
		want = seg.End
	}
	if tl.Story != want {
		t.Fatalf("story length %s does not match the last segment end %s", tl.Story, want)
	}
	if tl.Story != sc.StoryDuration() {
		t.Fatalf("timeline story %s != scenario story %s", tl.Story, sc.StoryDuration())
	}
}

// TestIdleCollapses: with collapsed idle, the wall span is exactly the active
// story time divided by the scale, so five days fit into a few minutes.
func TestIdleCollapses(t *testing.T) {
	_, tl := build(t)

	m, err := NewMapping(tl, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if m.Span() != tl.Active {
		t.Fatalf("collapsed span = %s, want the active duration %s", m.Span(), tl.Active)
	}

	kept, err := NewMapping(tl, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if kept.Span() != tl.Story {
		t.Fatalf("--keep-idle span = %s, want the story duration %s", kept.Span(), tl.Story)
	}

	// A collapsed idle phase adds no wall time: the phase before and after it
	// start at the same wall offset.
	for _, seg := range tl.Segments {
		if seg.Active() {
			continue
		}
		if got, want := m.Offset(seg.Start), m.Offset(seg.End); got != want {
			t.Fatalf("idle phase %s takes %s of wall time", seg.Phase.ID, want-got)
		}
	}
}

func TestWindowScale(t *testing.T) {
	_, tl := build(t)

	scale, err := WindowScale(tl, 45*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMapping(tl, scale, false)
	if err != nil {
		t.Fatal(err)
	}
	if m.Span() != 45*time.Minute {
		t.Fatalf("span = %s, want 45m", m.Span())
	}
	// The last active instant must map to the end of the window.
	if got := m.Offset(tl.Story); got != 45*time.Minute {
		t.Fatalf("story end maps to %s, want 45m", got)
	}
	// 15s ticks: the compressed window gives 180 samples per series.
	if got := m.Ticks(15 * time.Second); got != 180 {
		t.Fatalf("ticks = %d, want 180", got)
	}

	if _, err := WindowScale(tl, 0); err == nil {
		t.Fatal("a zero window must be rejected")
	}
	if _, err := NewMapping(tl, 0, false); err == nil {
		t.Fatal("a zero scale must be rejected")
	}
}

func TestOffsetIsMonotonicAndReversible(t *testing.T) {
	_, tl := build(t)
	m, err := NewMapping(tl, 50, false)
	if err != nil {
		t.Fatal(err)
	}

	var last time.Duration
	for story := time.Duration(0); story <= tl.Story; story += 7 * time.Minute {
		off := m.Offset(story)
		if off < last {
			t.Fatalf("offset went backwards at story %s: %s < %s", story, off, last)
		}
		last = off
		// Round-tripping an active instant must return to the same story time.
		seg, _ := tl.SegmentAt(story)
		if seg.Active() {
			if back := m.StoryAt(off); back != story {
				t.Fatalf("story %s -> wall %s -> story %s", story, off, back)
			}
		}
	}

	if got := m.Offset(-time.Second); got != 0 {
		t.Fatalf("negative story offset maps to %s, want 0", got)
	}
	if got := m.Offset(tl.Story + time.Hour); got != m.Span() {
		t.Fatalf("past the end maps to %s, want the span %s", got, m.Span())
	}
}

// TestClip selects the DB outage and checks that the clip starts at story 0 and
// keeps the same wall scale semantics.
func TestClip(t *testing.T) {
	sc, tl := build(t)
	start, err := sc.StoryOffset("db-command")
	if err != nil {
		t.Fatal(err)
	}
	p, _ := sc.Phase("db-command")

	clipped, err := tl.Clip(start, start+p.Duration.Duration)
	if err != nil {
		t.Fatal(err)
	}
	if len(clipped.Segments) != 1 {
		t.Fatalf("want 1 segment, got %d", len(clipped.Segments))
	}
	if clipped.Segments[0].Start != 0 {
		t.Fatalf("clipped timeline starts at %s, want 0", clipped.Segments[0].Start)
	}
	if clipped.Active != p.Duration.Duration {
		t.Fatalf("clipped active = %s, want %s", clipped.Active, p.Duration.Duration)
	}
	if _, err := tl.Clip(start, start); err == nil {
		t.Fatal("an empty range must be rejected")
	}
}

func TestTicksRoundUp(t *testing.T) {
	_, tl := build(t)
	scale, err := WindowScale(tl, 45*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMapping(tl, scale, false)
	if err != nil {
		t.Fatal(err)
	}
	// 45m / 40s = 67.5 -> 68 ticks, so the tail of the story is never dropped.
	if got := m.Ticks(40 * time.Second); got != 68 {
		t.Fatalf("ticks = %d, want 68", got)
	}
	if got := m.Ticks(time.Hour); got != 1 {
		t.Fatalf("a window shorter than one interval must still emit one tick, got %d", got)
	}
}
