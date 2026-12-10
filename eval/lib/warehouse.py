"""Query surface over a loaded capture.

Everything here is read-only and bounded: a query has a row cap, a series cap and
a point cap. When a cap is hit the result says so, because a silently truncated
answer is worse than a refused one - the agent would draw a conclusion from a
partial series.
"""

from __future__ import annotations

import json
import math
import sqlite3
from dataclasses import dataclass, field
from typing import Iterable

from . import timeutil
from .capture import Warehouse
from .querylang import (Aggregate, Matcher, QueryError, RangeFunc, ResultSeries,
                        Selector, parse_log_selector, parse_metric, render)

DEFAULT_STEP_NS = 60 * timeutil.NS


@dataclass
class Limits:
    # Sized for a model, not for a dashboard: a tool result that costs 12k tokens
    # per call cannot be used for a multi-step investigation.
    max_series: int = 8
    max_points_per_series: int = 45
    max_log_lines: int = 120
    max_spans: int = 50
    max_trace_spans: int = 400
    max_rows_scanned: int = 200_000


@dataclass
class MetricRow:
    service: str
    name: str
    labels: dict
    t_ns: int
    value: float | None
    bounds: list[float] | None
    counts: list[int] | None
    count: int | None
    total: float | None


def _decode_labels(raw: str | None) -> dict:
    if not raw or raw == "{}":
        return {}
    return json.loads(raw)


class MetricStore:
    def __init__(self, wh: Warehouse, limits: Limits):
        self.wh = wh
        self.limits = limits
        self.conn = wh.conn

    # -- discovery ---------------------------------------------------------
    def instances(self) -> list[dict]:
        """service -> service.instance.id, as Prometheus' job/instance pair."""
        expr = '$."service.instance.id"'
        rows = self.conn.execute(
            "SELECT DISTINCT service, json_extract(resource, ?) FROM metric_points"
            " ORDER BY service", (expr,)).fetchall()
        return [{"service": r[0], "instance": r[1] or ""} for r in rows]

    def metrics(self, service: str | None = None, contains: str | None = None) -> list[dict]:
        sql = (
            "SELECT name, service, mtype, unit, COUNT(DISTINCT labels) AS series,"
            " COUNT(*) AS points, MIN(t_ns), MAX(t_ns)"
            " FROM metric_points WHERE 1=1"
        )
        args: list = []
        if service:
            sql += " AND service = ?"
            args.append(service)
        if contains:
            sql += " AND (name LIKE ? OR norm_name LIKE ?)"
            args += [f"%{contains}%", f"%{contains}%"]
        sql += " GROUP BY name, service, mtype, unit ORDER BY name, service"
        return [
            {
                "name": r[0], "service": r[1], "type": r[2], "unit": r[3],
                "series": r[4], "points": r[5],
                "first_seen": timeutil.format_ns(int(r[6])),
                "last_seen": timeutil.format_ns(int(r[7])),
            }
            for r in self.conn.execute(sql, args)
        ]

    def labels(self, metric: str) -> list[dict]:
        norm = metric.replace(".", "_")
        rows = self.conn.execute(
            "SELECT l.key, COUNT(DISTINCT l.value), COUNT(*) FROM metric_labels l"
            " JOIN metric_points p ON p.id = l.point_id WHERE p.norm_name = ?"
            " GROUP BY l.key ORDER BY l.key",
            (norm,),
        ).fetchall()
        return [{"label": r[0], "distinct_values": r[1], "points": r[2]} for r in rows]

    def label_values(self, metric: str, label: str) -> list[dict]:
        norm = metric.replace(".", "_")
        rows = self.conn.execute(
            "SELECT l.value, COUNT(*) FROM metric_labels l"
            " JOIN metric_points p ON p.id = l.point_id"
            " WHERE p.norm_name = ? AND l.key = ? GROUP BY l.value ORDER BY l.value",
            (norm, label),
        ).fetchall()
        return [{"value": r[0], "points": r[1]} for r in rows]

    # -- selection ---------------------------------------------------------
    def _select(self, sel: Selector, start_ns: int, end_ns: int) -> list[MetricRow]:
        norm = sel.name.replace(".", "_")
        sql = (
            "SELECT p.service,p.name,p.labels,p.t_ns,p.value,p.bounds,p.counts,"
            "p.h_count,p.h_sum FROM metric_points p WHERE p.norm_name = ?"
            " AND p.t_ns >= ? AND p.t_ns <= ?"
        )
        args: list = [norm, start_ns, end_ns]
        for m in sel.matchers:
            if m.op == "=":
                sql += (" AND EXISTS (SELECT 1 FROM metric_labels l WHERE l.point_id=p.id"
                        " AND l.key=? AND l.value=?)")
                args += [m.key, m.value]
            elif m.op == "!=":
                sql += (" AND NOT EXISTS (SELECT 1 FROM metric_labels l WHERE l.point_id=p.id"
                        " AND l.key=? AND l.value=?)")
                args += [m.key, m.value]
            elif m.op == "=~":
                sql += (" AND EXISTS (SELECT 1 FROM metric_labels l WHERE l.point_id=p.id"
                        " AND l.key=? AND l.value REGEXP ?)")
                args += [m.key, m.value]
            elif m.op == "!~":
                sql += (" AND NOT EXISTS (SELECT 1 FROM metric_labels l WHERE l.point_id=p.id"
                        " AND l.key=? AND l.value REGEXP ?)")
                args += [m.key, m.value]
            else:  # pragma: no cover - parser restricts operators
                raise QueryError(f"unsupported operator {m.op}")
        sql += " ORDER BY p.labels, p.t_ns LIMIT ?"
        args.append(self.limits.max_rows_scanned)
        rows = self.conn.execute(sql, args).fetchall()
        out = []
        for r in rows:
            out.append(MetricRow(
                service=r[0], name=r[1], labels=_decode_labels(r[2]), t_ns=int(r[3]),
                value=r[4],
                bounds=json.loads(r[5]) if r[5] else None,
                counts=json.loads(r[6]) if r[6] else None,
                count=r[7], total=r[8],
            ))
        return out

    # -- evaluation --------------------------------------------------------
    def evaluate(self, expr: str, start_ns: int, end_ns: int, step_ns: int) -> tuple[list[ResultSeries], dict]:
        node = parse_metric(expr)
        if isinstance(node, Selector):
            rows = self._select(node, start_ns, end_ns)
            series = self._group_raw(rows)
            return series, {"mode": "raw", "series": len(series), "rows": len(rows)}
        if isinstance(node, RangeFunc):
            rows = self._select(node.selector, start_ns, end_ns)
            series = self._range_eval(rows, node, start_ns, end_ns, step_ns)
            return series, {"mode": node.func, "series": len(series), "rows": len(rows)}
        if isinstance(node, Aggregate):
            inner, stats = self.evaluate(render(node.inner), start_ns, end_ns, step_ns)
            grid = _grid(start_ns, end_ns, step_ns)
            aligned = [(s, _align(s.points, grid)) for s in inner]
            grouped: dict[tuple, list] = {}
            for s, values in aligned:
                key = tuple(s.labels.get(k, "") for k in node.by)
                grouped.setdefault(key, []).append(values)
            out = []
            for key, members in grouped.items():
                values = []
                for i, ts in enumerate(grid):
                    column = [m[i] for m in members if m[i] is not None]
                    if not column:
                        continue
                    values.append((ts, _combine(node.func, column)))
                labels = {k: v for k, v in zip(node.by, key) if v != ""}
                out.append(ResultSeries(metric=f"{node.func}({render(node.inner)})",
                                        labels=labels, points=values))
            stats["mode"] = node.func
            stats["series"] = len(out)
            return out, stats
        raise QueryError("unsupported expression")

    def _group_raw(self, rows: Iterable[MetricRow]) -> list[ResultSeries]:
        series: dict[str, ResultSeries] = {}
        for r in rows:
            key = r.name + "\x00" + json.dumps(r.labels, sort_keys=True)
            s = series.get(key)
            if s is None:
                s = ResultSeries(metric=r.name, labels=r.labels)
                series[key] = s
            s.points.append((r.t_ns, float(r.value or 0.0)))
        for s in series.values():
            s.points.sort(key=lambda p: p[0])
        return list(series.values())

    def _range_eval(self, rows, node: RangeFunc, start_ns: int, end_ns: int, step_ns: int):
        grid = _grid(start_ns, end_ns, step_ns)
        by_series: dict[str, ResultSeries] = {}
        for r in rows:
            key = json.dumps(r.labels, sort_keys=True)
            s = by_series.get(key)
            if s is None:
                s = ResultSeries(metric=r.name, labels=r.labels)
                by_series[key] = s
            s.points.append((r.t_ns, float(r.value or 0.0)))
        out = []
        window = node.window_ns
        for s in by_series.values():
            s.points.sort(key=lambda p: p[0])
            pts = []
            for ts in grid:
                lo = ts - window
                inside = [(t, v) for t, v in s.points if lo <= t <= ts]
                if len(inside) < 2:
                    continue
                value = _increase(inside)
                if node.func in ("rate", "irate"):
                    elapsed = (inside[-1][0] - inside[0][0]) / timeutil.NS
                    value = value / elapsed if elapsed > 0 else 0.0
                if node.func == "delta":
                    value = inside[-1][1] - inside[0][1]
                pts.append((ts, value))
            if pts:
                # `render` already includes the range function, so prefixing it
                # again produced a series literally named
                # `rate(rate(x[5m]))` - values were right, the name lied, and a
                # model reading it cannot tell whether it applied rate twice.
                out.append(ResultSeries(metric=render(node), labels=s.labels, points=pts))
        return out

    # -- histograms --------------------------------------------------------
    def histogram_quantiles(self, metric: str, start_ns: int, end_ns: int, step_ns: int,
                            quantiles: list[float], group_by: tuple[str, ...] = (),
                            matchers: tuple[Matcher, ...] = (),
                            window_ns: int | None = None) -> tuple[list[dict], dict]:
        # A cumulative histogram needs two samples to form a delta, so the
        # evaluation window must always be wider than one scrape interval.
        window = window_ns or max(2 * step_ns, 60 * timeutil.NS)
        sel = Selector(metric, matchers)
        rows = self._select(sel, start_ns, end_ns)
        if not rows:
            return [], {"rows": 0, "series": 0}
        if rows[0].bounds is None:
            raise QueryError(f"{metric} is not a histogram; use query_metric instead")
        grid = _grid(start_ns, end_ns, step_ns)
        # Cumulative histograms: the delta over the window is what a rate() of
        # the bucket series would produce, so merge deltas, not raw totals.
        per_series: dict[str, list[MetricRow]] = {}
        for r in rows:
            key = json.dumps(r.labels, sort_keys=True)
            per_series.setdefault(key, []).append(r)
        groups: dict[tuple, list[dict]] = {}
        layout = None
        for key, points in per_series.items():
            points.sort(key=lambda r: r.t_ns)
            labels = points[0].labels
            gkey = tuple(labels.get(k, "") for k in group_by)
            for ts in grid:
                inside = [p for p in points if ts - window <= p.t_ns <= ts]
                if len(inside) < 2:
                    continue
                first, last = inside[0], inside[-1]
                if last.counts is None or first.counts is None:
                    continue
                counts = [max(0, b - a) for a, b in zip(first.counts, last.counts)]
                count = max(0, int(last.count or 0) - int(first.count or 0))
                total = float(last.total or 0) - float(first.total or 0)
                if count <= 0:
                    continue
                layout = last.bounds
                groups.setdefault(gkey, []).append(
                    {"counts": counts, "count": count, "sum": total, "ts": ts}
                )
        if layout is None:
            return [], {"rows": len(rows), "series": len(per_series)}
        out = []
        for gkey, samples in groups.items():
            per_q: dict[float, list[tuple[int, float]]] = {q: [] for q in quantiles}
            for ts in sorted({s["ts"] for s in samples}):
                bucket = [s for s in samples if s["ts"] == ts]
                merged = [0] * (len(layout) + 1)
                count = 0
                sum_ = 0.0
                for s in bucket:
                    for i, v in enumerate(s["counts"]):
                        merged[i] += v
                    count += s["count"]
                    sum_ += s["sum"]
                if count <= 0:
                    continue
                for q in quantiles:
                    per_q[q].append((ts, _quantile(q, layout, merged, count)))
            for q, points in per_q.items():
                labels = {k: v for k, v in zip(group_by, gkey) if v != ""}
                labels["quantile"] = f"{q:g}"
                series = ResultSeries(metric=metric, labels=labels, points=points)
                out.append(series.to_json(limit=self.limits.max_points_per_series))
        return out, {"rows": len(rows), "series": len(per_series)}

    # -- series inventory --------------------------------------------------
    def series_for(self, metric: str, limit: int | None = None) -> list[dict]:
        norm = metric.replace(".", "_")
        limit = limit or self.limits.max_series
        rows = self.conn.execute(
            "SELECT labels, COUNT(*), MIN(t_ns), MAX(t_ns) FROM metric_points"
            " WHERE norm_name = ? GROUP BY labels ORDER BY labels LIMIT ?",
            (norm, limit + 1),
        ).fetchall()
        out = [
            {"labels": _decode_labels(r[0]), "points": r[1],
             "first_seen": timeutil.format_ns(int(r[2])),
             "last_seen": timeutil.format_ns(int(r[3]))}
            for r in rows[:limit]
        ]
        return out


class LogStore:
    def __init__(self, wh: Warehouse, limits: Limits):
        self.wh = wh
        self.limits = limits
        self.conn = wh.conn

    def services(self) -> list[dict]:
        rows = self.conn.execute(
            "SELECT service, COUNT(*), MIN(t_ns), MAX(t_ns) FROM logs"
            " GROUP BY service ORDER BY service"
        ).fetchall()
        return [
            {"service": r[0], "lines": r[1],
             "first": timeutil.format_ns(int(r[2])), "last": timeutil.format_ns(int(r[3]))}
            for r in rows
        ]

    # Labels a log line can be selected on: the columns, plus whatever the
    # emitters put in the attribute map. Anything else matches nothing, forever.
    LOG_LABELS = ("service_name", "service", "severity", "trace_id", "span_id")

    def _check_labels(self, sel) -> None:
        """Reject a selector on a label that does not exist.

        `{service_name="mail01", body=~"restart"}` returns zero lines, and zero
        lines reads as "the event never happened": an investigator concluded the
        maintenance restart left no trace while the restart line was sitting in
        the capture. A query error costs one tool call and teaches the real label
        set; a silent empty result costs the finding.
        """
        unknown = [m.key for m in sel.matchers if m.key not in self.LOG_LABELS]
        if not unknown:
            return
        known = self.label_names()
        bad = [k for k in unknown if k not in known]
        if bad:
            raise QueryError(
                "no log label named " + ", ".join(repr(k) for k in bad)
                + "; selectable labels are "
                + ", ".join(sorted(set(self.LOG_LABELS) | set(known)))[:400]
                + '. The line body is filtered with |= "text" or |~ "regex", not with a label matcher.'
            )

    def label_names(self) -> list[str]:
        """Every attribute key any log line carries, plus the columns."""
        if getattr(self, "_label_names", None) is None:
            rows = self.conn.execute(
                "SELECT DISTINCT j.key FROM logs, json_each(logs.labels) AS j")
            self._label_names = sorted(r[0] for r in rows)
        return self._label_names

    def search(self, query: str, start_ns: int, end_ns: int, limit: int | None = None,
               order: str = "asc") -> dict:
        sel = parse_log_selector(query)
        self._check_labels(sel)
        limit = min(limit or self.limits.max_log_lines, self.limits.max_log_lines)
        sql = "SELECT service,severity,body,labels,trace_id,span_id,t_ns FROM logs WHERE t_ns BETWEEN ? AND ?"
        args: list = [start_ns, end_ns]
        for m in sel.matchers:
            if m.key in ("service_name", "service"):
                sql += " AND service " + _op(m.op) + " ?"
                args.append(m.value)
            elif m.key == "severity":
                sql += " AND severity " + _op(m.op) + " ?"
                args.append(m.value)
            elif m.key == "trace_id":
                sql += " AND trace_id " + _op(m.op) + " ?"
                args.append(m.value)
            elif m.key == "span_id":
                sql += " AND span_id " + _op(m.op) + " ?"
                args.append(m.value)
            else:
                sql += " AND json_extract(labels, ?) " + _op(m.op) + " ?"
                args.append(f'$."{m.key}"')
                args.append(m.value)
        for op, text in sel.filters:
            if op == "|=":
                sql += " AND instr(body, ?) > 0"
                args.append(text)
            elif op == "!=":
                sql += " AND instr(body, ?) = 0"
                args.append(text)
            elif op == "|~":
                sql += " AND body REGEXP ?"
                args.append(text)
            elif op == "!~":
                sql += " AND body NOT REGEXP ?"
                args.append(text)
        direction = "ASC" if order != "desc" else "DESC"
        count_sql = sql.replace(
            "SELECT service,severity,body,labels,trace_id,span_id,t_ns FROM logs",
            "SELECT COUNT(*) FROM logs",
        )
        total = self.conn.execute(count_sql, args).fetchone()[0]
        sql += f" ORDER BY t_ns {direction} LIMIT ?"
        args.append(limit)
        rows = self.conn.execute(sql, args).fetchall()
        return {
            "query": query,
            "matched": total,
            "returned": len(rows),
            "truncated": total > len(rows),
            "lines": [
                {
                    "time": timeutil.format_ns(int(r[6])),
                    "service": r[0],
                    "severity": r[1],
                    "body": _clip(r[2], 200),
                    "attributes": _decode_labels(r[3]),
                    "trace_id": r[4] or None,
                }
                for r in rows
            ],
        }

    def count(self, query: str, start_ns: int, end_ns: int, interval_ns: int) -> dict:
        sel = parse_log_selector(query)
        self._check_labels(sel)
        sql = "SELECT (t_ns / ?) * ? AS bucket, service, severity, COUNT(*) FROM logs"
        args: list = [interval_ns, interval_ns]
        sql += " WHERE t_ns BETWEEN ? AND ?"
        args += [start_ns, end_ns]
        for m in sel.matchers:
            if m.key in ("service_name", "service"):
                sql += " AND service " + _op(m.op) + " ?"
                args.append(m.value)
            elif m.key == "severity":
                sql += " AND severity " + _op(m.op) + " ?"
                args.append(m.value)
            else:
                sql += " AND json_extract(labels, ?) " + _op(m.op) + " ?"
                args.append(f'$."{m.key}"')
                args.append(m.value)
        for op, text in sel.filters:
            if op == "|=":
                sql += " AND instr(body, ?) > 0"
            else:
                sql += " AND instr(body, ?) = 0"
            args.append(text)
        sql += " GROUP BY bucket, service, severity ORDER BY bucket"
        rows = self.conn.execute(sql, args).fetchall()
        buckets: dict[int, list] = {}
        for bucket, service, severity, n in rows:
            buckets.setdefault(int(bucket), []).append(
                {"service": service, "severity": severity, "count": n}
            )
        return {
            "query": query,
            "interval": timeutil.format_duration(interval_ns),
            "buckets": [
                {"start": timeutil.format_ns(b), "groups": groups}
                for b, groups in sorted(buckets.items())
            ],
        }


class SpanStore:
    def __init__(self, wh: Warehouse, limits: Limits):
        self.wh = wh
        self.limits = limits
        self.conn = wh.conn

    def services(self) -> list[dict]:
        rows = self.conn.execute(
            "SELECT service, COUNT(*), COUNT(DISTINCT name) FROM spans GROUP BY service ORDER BY service"
        ).fetchall()
        return [{"service": r[0], "spans": r[1], "span_names": r[2]} for r in rows]

    def names(self, service: str | None = None) -> list[dict]:
        sql = "SELECT name, service, COUNT(*), SUM(CASE WHEN status='error' THEN 1 ELSE 0 END) FROM spans"
        args: list = []
        if service:
            sql += " WHERE service = ?"
            args.append(service)
        sql += " GROUP BY name, service ORDER BY name"
        return [{"name": r[0], "service": r[1], "spans": r[2], "errors": r[3] or 0}
                for r in self.conn.execute(sql, args)]

    def search(self, service=None, name=None, status=None, min_duration_ms=None,
               max_duration_ms=None, start_ns=None, end_ns=None,
               attribute_filters=None, limit=None, include_attributes=False) -> dict:
        limit = min(limit or self.limits.max_spans, self.limits.max_spans)
        sql = ("SELECT trace_id,span_id,service,name,start_ns,end_ns,status,labels"
               " FROM spans WHERE 1=1")
        args: list = []
        if service:
            sql += " AND service = ?"
            args.append(service)
        if name:
            sql += " AND name = ?"
            args.append(name)
        if status:
            sql += " AND status = ?"
            args.append(status)
        if start_ns is not None:
            sql += " AND end_ns >= ?"
            args.append(start_ns)
        if end_ns is not None:
            sql += " AND start_ns <= ?"
            args.append(end_ns)
        if min_duration_ms is not None:
            sql += " AND (end_ns - start_ns) >= ?"
            args.append(int(float(min_duration_ms) * 1_000_000))
        if max_duration_ms is not None:
            sql += " AND (end_ns - start_ns) <= ?"
            args.append(int(float(max_duration_ms) * 1_000_000))
        for key, value in (attribute_filters or {}).items():
            sql += " AND json_extract(labels, ?) = ?"
            args += [f'$."{key}"', str(value)]
        total = self.conn.execute(
            sql.replace("SELECT trace_id,span_id,service,name,start_ns,end_ns,status,labels",
                        "SELECT COUNT(*)"), args).fetchone()[0]
        sql += " ORDER BY start_ns ASC LIMIT ?"
        args.append(limit)
        rows = self.conn.execute(sql, args).fetchall()
        # Attributes are omitted from the agent-facing search by default: a page
        # of them costs more context than the search is worth. The oracle asks
        # for them, and `get_trace` always has the full set.
        spans = []
        for r in rows:
            row = {
                "trace_id": r[0], "span_id": r[1], "service": r[2], "name": r[3],
                "start": timeutil.format_ns(int(r[4])),
                "duration_ms": round((int(r[5]) - int(r[4])) / 1e6, 3),
                "status": r[6],
            }
            if include_attributes:
                row["attributes"] = _decode_labels(r[7])
            spans.append(row)
        return {
            "matched": total,
            "returned": len(rows),
            "truncated": total > len(rows),
            "spans": spans,
        }

    def get_trace(self, trace_id: str) -> dict:
        rows = self.conn.execute(
            "SELECT span_id,parent_id,service,name,start_ns,end_ns,status,status_message,labels"
            " FROM spans WHERE trace_id = ? ORDER BY start_ns, end_ns LIMIT ?",
            (trace_id, self.limits.max_trace_spans),
        ).fetchall()
        if not rows:
            return {"trace_id": trace_id, "found": False, "spans": []}
        t0 = min(int(r[4]) for r in rows)
        spans = []
        for r in rows:
            spans.append({
                "span_id": r[0], "parent_span_id": r[1] or None, "service": r[2], "name": r[3],
                "start": timeutil.format_ns(int(r[4])),
                "offset_ms": round((int(r[4]) - t0) / 1e6, 3),
                "duration_ms": round((int(r[5]) - int(r[4])) / 1e6, 3),
                "status": r[6], "status_message": r[7] or None,
                "attributes": _decode_labels(r[8]),
            })
        return {
            "trace_id": trace_id,
            "found": True,
            "start": timeutil.format_ns(t0),
            "duration_ms": round((max(int(r[5]) for r in rows) - t0) / 1e6, 3),
            "span_count": len(spans),
            "roots": [s["span_id"] for s in spans if not s["parent_span_id"]],
            "truncated": len(rows) >= self.limits.max_trace_spans,
            "spans": spans,
        }


def _grid(start_ns: int, end_ns: int, step_ns: int) -> list[int]:
    if step_ns <= 0:
        step_ns = DEFAULT_STEP_NS
    out = []
    ts = start_ns
    while ts <= end_ns and len(out) < 2000:
        out.append(ts)
        ts += step_ns
    return out


def _align(points: list[tuple[int, float]], grid: list[int]) -> list[float | None]:
    """Prometheus instant-vector semantics: the last sample at or before t."""
    out: list[float | None] = []
    i = 0
    last = None
    for ts in grid:
        while i < len(points) and points[i][0] <= ts:
            last = points[i][1]
            i += 1
        out.append(last)
    return out


def _increase(points: list[tuple[int, float]]) -> float:
    """Sum of positive deltas, which is what ``increase`` does across a reset."""
    total = 0.0
    for (_, a), (_, b) in zip(points, points[1:]):
        if b >= a:
            total += b - a
    return total


def _combine(func: str, values: list[float]) -> float:
    if func == "sum":
        return math.fsum(values)
    if func == "avg":
        return math.fsum(values) / len(values)
    if func == "min":
        return min(values)
    if func == "max":
        return max(values)
    if func == "count":
        return float(len(values))
    if func == "stddev":
        mean = math.fsum(values) / len(values)
        return math.sqrt(math.fsum((v - mean) ** 2 for v in values) / len(values))
    raise QueryError(f"unsupported aggregation {func}")


def _quantile(q: float, bounds: list[float], counts: list[int], count: int) -> float:
    rank = q * count
    cumulative = 0
    for i, c in enumerate(counts):
        cumulative += c
        if cumulative >= rank:
            upper = bounds[i] if i < len(bounds) else bounds[-1]
            lower = bounds[i - 1] if i > 0 else 0.0
            if i == len(counts) - 1:
                return float(upper)
            prev = cumulative - c
            fraction = (rank - prev) / c if c else 0.0
            return float(lower + (upper - lower) * fraction)
    return float(bounds[-1]) if bounds else 0.0


def _op(op: str) -> str:
    return {"=": "=", "!=": "!=", "=~": "REGEXP", "!~": "NOT REGEXP"}[op]


def _clip(text: str, n: int) -> str:
    return text if len(text) <= n else text[: n - 1] + "…"


class WarehouseView:
    """The read-only query surface handed to the agent's tools."""

    def __init__(self, wh: Warehouse, limits: Limits | None = None):
        self.wh = wh
        self.limits = limits or Limits()
        self.metrics = MetricStore(wh, self.limits)
        self.logs = LogStore(wh, self.limits)
        self.spans = SpanStore(wh, self.limits)

    # -- dataset -----------------------------------------------------------
    def info(self) -> dict:
        meta = self.wh.meta.get("run.json", {})
        capture = self.wh.meta.get("capture.json", {})
        span = self.wh.end_ns - self.wh.start_ns
        active = _duration_seconds(meta.get("story_active"))
        out = {
            "data_start": timeutil.format_ns(self.wh.start_ns),
            "data_end": timeutil.format_ns(self.wh.end_ns),
            "wall_span": timeutil.format_duration(span),
            "counts": capture.get("counts", {}),
        }
        if active and span:
            out["simulation"] = {
                "note": ("compressed replay: the simulated incident's active story time is "
                         "mapped onto the capture's wall span; relative order and shape are "
                         "meaningful, absolute durations are scaled."),
                "active_story": timeutil.format_duration(int(active * timeutil.NS)),
                "wall_span": timeutil.format_duration(span),
                "story_seconds_per_wall_second": round(active / (span / timeutil.NS), 2),
            }
        services = {r["service"] for r in self.logs.services()}
        services |= {r["service"] for r in self.spans.services()}
        services |= {r["service"] for r in self.metrics.metrics()}
        out["services"] = sorted(services)
        # Name the signal *layers*, not just the services. A model that reads the
        # service list and stops there never asks whether the host it is told about
        # has OS metrics, or whether the deployments it is told about have pods -
        # and both are present. One line per layer costs a few tokens and removes a
        # whole class of "the dataset does not carry that" conclusions.
        fams = {r["name"]: r["service"] for r in self.metrics.metrics()}
        layers = {
            "host (node_exporter shape, on mail01)": [
                "node_cpu_seconds_total", "node_cpu_utilization_ratio",
                "node_filesystem_size_bytes", "node_filesystem_avail_bytes",
                "node_filesystem_free_bytes", "node_filesystem_files_free",
                "process_open_fds"],
            "mail process (per daemon, postfix exporter)": [
                "postfix.process.open_fds", "postfix.process.max_fds",
                "postfix.process.uptime_seconds"],
            "cluster (per pod / kube-state)": [
                "container.cpu.usage", "container.memory.working_set",
                "kube.pod.start_time", "kube.deployment.status.replicas_ready"],
        }
        out["signal_layers"] = {
            layer: sorted(n for n in names if n in fams) for layer, names in layers.items()
        }
        out["signal_layers"] = {k: v for k, v in out["signal_layers"].items() if v}
        return out


def _duration_seconds(value: str | None) -> float | None:
    if not value:
        return None
    try:
        return timeutil.parse_duration(value) / timeutil.NS
    except ValueError:
        return None
