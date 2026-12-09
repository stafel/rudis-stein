"""A deliberately small query language over the capture.

The students use PromQL and LogQL. The evaluator gets the same *shape* of
question with a much smaller grammar, so that a query failure is a lesson about
the data rather than about a parser:

    metric:    <name>{<label>="v", <label>=~"regex"} | rate(<sel>[5m])
               | sum [by (a,b)] ( <expr> )
    logs:      {service_name="mail01"} |= "550" != "status=sent" |~ "5[0-9]{2}"

Anything outside that grammar is rejected with a message that names the
construct, so the agent can correct itself instead of guessing.
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field

from . import timeutil

_NAME = re.compile(r"[A-Za-z_:.][A-Za-z0-9_:.]*")
_AGGS = {
    "sum": "sum", "avg": "avg", "min": "min", "max": "max",
    "count": "count", "stddev": "stddev",
}
_RANGE_FUNCS = {"rate": "rate", "irate": "irate", "increase": "increase", "delta": "delta"}


class QueryError(ValueError):
    pass


@dataclass(frozen=True)
class Matcher:
    key: str
    op: str
    value: str


@dataclass(frozen=True)
class Selector:
    name: str
    matchers: tuple[Matcher, ...] = ()


@dataclass(frozen=True)
class RangeFunc:
    func: str
    selector: Selector
    window_ns: int


@dataclass(frozen=True)
class Aggregate:
    func: str
    by: tuple[str, ...]
    inner: object


@dataclass(frozen=True)
class LogSelector:
    matchers: tuple[Matcher, ...]
    filters: tuple[tuple[str, str], ...] = ()


class _Tokens:
    def __init__(self, text: str):
        self.text = text
        self.pos = 0
        self.tokens: list[tuple[str, str]] = []
        self._lex()

    def _lex(self) -> None:
        text, i = self.text, 0
        while i < len(text):
            c = text[i]
            if c.isspace():
                i += 1
                continue
            two = text[i:i + 2]
            if two in ("=~", "!~", "!="):
                self.tokens.append((two, two))
                i += 2
                continue
            if c == "=":
                self.tokens.append(("=", "="))
                i += 1
                continue
            if c in "(){},[]":
                self.tokens.append((c, c))
                i += 1
                continue
            if c == '"':
                j = i + 1
                buf = []
                while j < len(text) and text[j] != '"':
                    if text[j] == "\\" and j + 1 < len(text):
                        buf.append(text[j + 1])
                        j += 2
                        continue
                    buf.append(text[j])
                    j += 1
                if j >= len(text):
                    raise QueryError("unterminated string literal")
                self.tokens.append(("str", "".join(buf)))
                i = j + 1
                continue
            m = _NAME.match(text, i)
            if m:
                self.tokens.append(("name", m.group(0)))
                i = m.end()
                continue
            if c.isdigit():
                j = i
                while j < len(text) and (text[j].isdigit() or text[j] in "msh"):
                    j += 1
                self.tokens.append(("num", text[i:j]))
                i = j
                continue
            raise QueryError(f"unexpected character {c!r} at position {i}")
        self.tokens.append(("eof", ""))

    def peek(self) -> tuple[str, str]:
        return self.tokens[self.pos]

    def next(self) -> tuple[str, str]:
        tok = self.tokens[self.pos]
        self.pos += 1
        return tok

    def expect(self, kind: str) -> str:
        k, v = self.next()
        if k != kind:
            raise QueryError(f"expected {kind}, got {k} {v!r}")
        return v

    def accept(self, kind: str) -> bool:
        if self.peek()[0] == kind:
            self.pos += 1
            return True
        return False


def _parse_matchers(tokens: _Tokens) -> tuple[Matcher, ...]:
    out: list[Matcher] = []
    if not tokens.accept("{"):
        return ()
    while True:
        if tokens.accept("}"):
            break
        key = tokens.expect("name")
        kind, _ = tokens.next()
        if kind not in ("=", "!=", "=~", "!~"):
            raise QueryError(f"expected a label operator after {key!r}, got {kind!r}")
        value = tokens.expect("str")
        out.append(Matcher(key, kind, value))
        if tokens.accept(","):
            continue
        tokens.expect("}")
        break
    return tuple(out)


def _parse_selector(tokens: _Tokens) -> Selector:
    name = tokens.expect("name")
    return Selector(name, _parse_matchers(tokens))


def parse_metric(expr: str):
    tokens = _Tokens(expr)
    node = _parse_metric_expr(tokens)
    kind, value = tokens.next()
    if kind != "eof":
        raise QueryError(f"unexpected trailing {kind} {value!r}")
    return node


def _parse_metric_expr(tokens: _Tokens):
    kind, value = tokens.peek()
    if kind == "name" and value in _AGGS:
        func = _AGGS[value]
        tokens.next()
        by: tuple[str, ...] = ()
        if tokens.peek() == ("name", "by"):
            tokens.next()
            tokens.expect("(")
            labels = []
            while not tokens.accept(")"):
                labels.append(tokens.expect("name"))
                if not tokens.accept(","):
                    tokens.expect(")")
                    break
            if not labels:
                raise QueryError("an empty by () is not a grouping; drop the clause or name labels")
            by = tuple(labels)
        tokens.expect("(")
        inner = _parse_metric_expr(tokens)
        tokens.expect(")")
        return Aggregate(func, by, inner)

    if kind == "name" and value in _RANGE_FUNCS:
        func = _RANGE_FUNCS[value]
        tokens.next()
        tokens.expect("(")
        selector = _parse_selector(tokens)
        tokens.expect("[")
        window = tokens.next()
        if window[0] not in ("num", "name"):
            raise QueryError("expected a range such as [5m]")
        tokens.expect("]")
        tokens.expect(")")
        try:
            window_ns = timeutil.parse_duration(window[1])
        except ValueError as exc:
            raise QueryError(str(exc)) from exc
        if window_ns <= 0:
            raise QueryError("range window must be positive")
        return RangeFunc(func, selector, window_ns)

    return _parse_selector(tokens)


_LOG_FILTER = re.compile(r'\s*(\|=|!=|\|~|!~)\s*"([^"]*)"')


def parse_log_selector(expr: str) -> LogSelector:
    text = expr.strip()
    if not text.startswith("{"):
        raise QueryError("a log query starts with a selector, e.g. {service_name=\"mail01\"}")
    depth = 0
    end = -1
    for i, c in enumerate(text):
        if c == "{":
            depth += 1
        elif c == "}":
            depth -= 1
            if depth == 0:
                end = i + 1
                break
    if end < 0:
        raise QueryError("unbalanced { in selector")
    tokens = _Tokens(text[:end])
    matchers = _parse_matchers(tokens)
    if tokens.peek()[0] != "eof":
        raise QueryError("unexpected trailing characters in selector")
    rest = text[end:]
    filters: list[tuple[str, str]] = []
    pos = 0
    while pos < len(rest):
        m = _LOG_FILTER.match(rest, pos)
        if not m:
            if rest[pos:].strip() == "":
                break
            raise QueryError(
                f"unsupported log filter at {rest[pos:][:24]!r}; "
                'use |= "text", != "text", |~ "regex", !~ "regex"'
            )
        filters.append((m.group(1), m.group(2)))
        pos = m.end()
    return LogSelector(matchers, tuple(filters))


def render(node) -> str:
    """Render an AST back to the subset syntax, for labels and debugging."""
    if isinstance(node, Selector):
        if not node.matchers:
            return node.name
        inner = ",".join(f'{m.key}{m.op}"{m.value}"' for m in node.matchers)
        return f"{node.name}{{{inner}}}"
    if isinstance(node, RangeFunc):
        window = timeutil.format_duration(node.window_ns)
        return f"{node.func}({render(node.selector)}[{window}])"
    if isinstance(node, Aggregate):
        by = ""
        if node.by:
            by = " by (" + ",".join(node.by) + ")"
        return f"{node.func}{by} ({render(node.inner)})"
    return str(node)


@dataclass
class ResultSeries:
    metric: str
    labels: dict[str, str] = field(default_factory=dict)
    points: list[tuple[int, float]] = field(default_factory=list)

    def to_json(self, limit: int | None = None) -> dict:
        pts = self.points
        downsampled = False
        if limit and len(pts) > limit:
            pts = downsample(pts, limit)
            downsampled = True
        return {
            "metric": self.metric,
            "labels": self.labels,
            "points": [[timeutil.format_ns(t), _number(v)] for t, v in pts],
            "point_count": len(self.points),
            "downsampled": downsampled,
        }

    def overview(self) -> dict:
        """The series at a glance, without its points.

        Every multi-series answer carries this list first. A result too large for
        the tool budget loses resolution before it loses series, but if it loses
        series at all, the overview is what still says they were there: a cut-off
        point list must not be readable as "that series does not exist".
        """
        values = [v for _, v in self.points]
        return {
            "labels": self.labels,
            "point_count": len(self.points),
            "first": _number(self.points[0][1]) if self.points else None,
            "min": _number(min(values)) if values else None,
            "max": _number(max(values)) if values else None,
            "last": _number(self.points[-1][1]) if self.points else None,
        }


def _number(value: float) -> float | int:
    """Keep the JSON small: integers stay integers, floats lose noise digits."""
    if abs(value) >= 1e15:
        return value
    if float(value).is_integer():
        return int(value)
    return round(value, 4)


def downsample(points: list, limit: int) -> list:
    """Keep the first and last point and take an even stride in between.

    Truncating the tail would hide the end of the incident, which is exactly where
    the interesting part usually is; a stride keeps the shape and the endpoints.
    """
    if limit < 3 or len(points) <= limit:
        return points[:limit]
    step = (len(points) - 1) / (limit - 1)
    picked = [points[round(i * step)] for i in range(limit)]
    picked[0], picked[-1] = points[0], points[-1]
    return picked
