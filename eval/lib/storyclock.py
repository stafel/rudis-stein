"""Map wall-clock offsets back onto the simulated story clock.

A compressed run collapses idle phases to zero wall time, so the ratio between
story time and wall time is only constant *inside* one active phase. Converting a
wall-clock delta into "story minutes" with a single global factor is wrong across
a collapsed weekend: a two-minute wall gap can span two story days.

The capture sidecar records the phase table, so the mapping can be rebuilt
exactly: each active phase consumes ``duration / scale`` wall time and each idle
phase consumes none.
"""

from __future__ import annotations

from dataclasses import dataclass

from . import timeutil


@dataclass
class Phase:
    id: str
    kind: str
    story_start_ns: int
    duration_ns: int
    wall_offset_ns: int


class StoryClock:
    def __init__(self, phases: list[Phase], scale: float, wall_start_ns: int, wall_end_ns: int):
        self.phases = phases
        self.scale = scale
        self.wall_start_ns = wall_start_ns
        self.wall_end_ns = wall_end_ns

    @classmethod
    def from_meta(cls, meta: dict, wall_start_ns: int, wall_end_ns: int) -> "StoryClock":
        run = meta.get("run.json", {})
        raw = run.get("phases") or []
        phases: list[Phase] = []
        try:
            active_ns = timeutil.parse_duration(run.get("story_active", "0s"))
        except ValueError:
            active_ns = 0
        span = max(1, wall_end_ns - wall_start_ns)
        scale = active_ns / span if active_ns else 1.0
        wall = 0
        for item in raw:
            try:
                story_start = timeutil.parse_duration(item.get("story_from", "0s"))
                duration = timeutil.parse_duration(item.get("duration", "0s"))
            except ValueError:
                continue
            kind = item.get("kind", "active")
            phases.append(Phase(item.get("id", ""), kind, story_start, duration, wall))
            if kind == "active":
                wall += int(duration / scale) if scale else 0
        return cls(phases, scale, wall_start_ns, wall_end_ns)

    def story_ns(self, wall_ns: int) -> int:
        """Story offset (ns from story start) of an absolute wall timestamp."""
        if not self.phases:
            return wall_ns - self.wall_start_ns
        off = wall_ns - self.wall_start_ns
        if off <= 0:
            return 0
        for i, phase in enumerate(self.phases):
            nxt = self.phases[i + 1].wall_offset_ns if i + 1 < len(self.phases) else None
            if nxt is None or off < nxt:
                if phase.kind != "active":
                    # A collapsed idle phase: every instant maps to its end.
                    return phase.story_start_ns + phase.duration_ns
                return phase.story_start_ns + int((off - phase.wall_offset_ns) * self.scale)
        last = self.phases[-1]
        return last.story_start_ns + last.duration_ns

    def minutes_between(self, a_wall_ns: int, b_wall_ns: int) -> float:
        return abs(self.story_ns(b_wall_ns) - self.story_ns(a_wall_ns)) / 60e9

    def wall_ns_for_story(self, story_ns: int) -> int:
        for i, phase in enumerate(self.phases):
            end = phase.story_start_ns + phase.duration_ns
            if story_ns <= end or i == len(self.phases) - 1:
                if phase.kind != "active":
                    return self.wall_start_ns + phase.wall_offset_ns
                return self.wall_start_ns + phase.wall_offset_ns + int(
                    (story_ns - phase.story_start_ns) / self.scale)
        return self.wall_end_ns
