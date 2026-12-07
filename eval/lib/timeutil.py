"""Nanosecond-precise RFC 3339 helpers.

The capture files store timestamps as RFC 3339 strings so they stay readable.
Parsing through ``datetime`` would truncate to microseconds, which can collapse
two distinct samples into one and break the "no duplicate sample" checks, so the
nanoseconds are parsed directly.
"""

from __future__ import annotations

import re
from datetime import datetime, timezone

_TS = re.compile(
    r"^(\d{4})-(\d{2})-(\d{2})[Tt ](\d{2}):(\d{2}):(\d{2})"
    r"(?:\.(\d{1,9}))?(Z|z|[+-]\d{2}:?\d{2})?$"
)

NS = 1_000_000_000


class TimeParseError(ValueError):
    pass


def parse_ns(value: str) -> int:
    """Parse an RFC 3339 timestamp into Unix nanoseconds."""
    if not value:
        raise TimeParseError("empty timestamp")
    m = _TS.match(value.strip())
    if not m:
        raise TimeParseError(f"not an RFC 3339 timestamp: {value!r}")
    year, month, day, hour, minute, second = (int(g) for g in m.groups()[:6])
    frac = m.group(7) or ""
    nano = int(frac.ljust(9, "0")[:9]) if frac else 0
    zone = m.group(8) or "Z"
    dt = datetime(year, month, day, hour, minute, second, tzinfo=timezone.utc)
    base = int(dt.timestamp()) * NS
    if zone in ("Z", "z"):
        offset = 0
    else:
        sign = 1 if zone[0] == "+" else -1
        digits = zone[1:].replace(":", "")
        offset = sign * (int(digits[:2]) * 3600 + int(digits[2:]) * 60)
    return base + nano - offset * NS


def format_ns(ns: int, precision: int = 3) -> str:
    """Render Unix nanoseconds as UTC RFC 3339 with millisecond precision."""
    dt = datetime.fromtimestamp(ns / NS, tz=timezone.utc)
    if precision <= 0:
        return dt.strftime("%Y-%m-%dT%H:%M:%SZ")
    frac = f"{ns % NS:09d}"[:precision]
    return dt.strftime("%Y-%m-%dT%H:%M:%S") + "." + frac + "Z"


def parse_duration(value: str | int | float) -> int:
    """Parse ``15m`` / ``90s`` / ``1h30m`` / a number of seconds into nanoseconds."""
    if isinstance(value, (int, float)):
        return int(float(value) * NS)
    text = str(value).strip()
    if not text:
        raise ValueError("empty duration")
    if re.fullmatch(r"\d+(\.\d+)?", text):
        return int(float(text) * NS)
    units = {"ns": 1, "us": 1_000, "µs": 1_000, "ms": 1_000_000,
             "s": NS, "m": 60 * NS, "h": 3600 * NS, "d": 86400 * NS}
    total = 0
    pos = 0
    for m in re.finditer(r"(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h|d)", text):
        if m.start() != pos:
            raise ValueError(f"cannot parse duration {value!r}")
        total += int(float(m.group(1)) * units[m.group(2)])
        pos = m.end()
    if pos != len(text):
        raise ValueError(f"cannot parse duration {value!r}")
    return total


def format_duration(ns: int) -> str:
    """Render a duration compactly, e.g. ``45m`` or ``1h30m``."""
    seconds = ns / NS
    if seconds < 1:
        return f"{ns}ns"
    if seconds < 60:
        return f"{seconds:.0f}s" if seconds.is_integer() else f"{seconds:.1f}s"
    minutes = seconds / 60
    if minutes < 60:
        return f"{minutes:.0f}m" if minutes.is_integer() else f"{minutes:.1f}m"
    hours = int(minutes // 60)
    rest = minutes - hours * 60
    if rest < 1:
        return f"{hours}h"
    return f"{hours}h{rest:.0f}m"


def parse_time_expr(value: str | int | None, *, start_ns: int, end_ns: int) -> int:
    """Resolve a tool argument into an absolute timestamp.

    Accepts ``now``/``end`` (end of the capture, not wall clock), ``start``,
    an RFC 3339 timestamp, or a relative offset such as ``-10m``. Relative
    offsets are anchored at the end of the capture, because a capture is
    backdated and "now" must mean "end of the data" for the agent.
    """
    if value is None or value == "":
        return end_ns
    if isinstance(value, (int, float)):
        return int(value)
    text = str(value).strip()
    if text in ("now", "end", "latest"):
        return end_ns
    if text in ("start", "begin", "earliest"):
        return start_ns
    if text.startswith("-"):
        return max(start_ns, end_ns - parse_duration(text[1:]))
    if text.startswith("+"):
        return min(end_ns, end_ns + parse_duration(text[1:]))
    return parse_ns(text)
