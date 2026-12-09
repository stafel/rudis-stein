"""Read-only tools handed to the evaluating agent.

The tool set is the whole world the agent gets: no shell, no files, no source,
no documentation. If a fact is not reachable through one of these calls, the
agent is supposed to say so - which is exactly the gap we want it to report.
"""

from __future__ import annotations

import json

from . import timeutil
from .querylang import QueryError
from .warehouse import Limits, WarehouseView


class ToolError(RuntimeError):
    """A tool failed in a way the agent can correct."""


def schema() -> list[dict]:
    """OpenAI-compatible function definitions."""
    time_args = {
        "start": {"type": "string",
                  "description": 'start of the query window: RFC 3339, "start", "now", or a relative offset like "-10m"'},
        "end": {"type": "string", "description": 'end of the query window, default "now" (end of the capture)'},
        "step": {"type": "string", "description": "resolution of the result grid, e.g. 30s, 1m, 5m"},
    }

    def fn(name: str, description: str, props: dict, required: list[str] | None = None) -> dict:
        return {
            "type": "function",
            "function": {
                "name": name,
                "description": description,
                "parameters": {"type": "object", "properties": props,
                               "required": required or []},
            },
        }

    return [
        fn("describe_dataset",
           "Overview of the dataset: time range, signal counts, services, and the "
           "simulation's compression factor. Call this first.", {}),
        fn("list_services",
           "Every service that emits metrics, logs or spans, with per-signal counts.", {}),
        fn("list_metrics",
           "Metric families with type, unit, series count and first/last appearance. "
           "Metric names use OTel dots; the Prometheus underscore form is accepted everywhere.",
           {"service": {"type": "string", "description": "only this service"},
            "name_contains": {"type": "string", "description": "substring filter"}}),
        fn("list_labels",
           "Label keys of one metric family and how many distinct values each takes. "
           "Use it to see whether a family is dimensioned the way a real exporter would.",
           {"metric": {"type": "string"}}, ["metric"]),
        fn("list_label_values",
           "Values of one label of one metric family, with point counts.",
           {"metric": {"type": "string"}, "label": {"type": "string"}}, ["metric", "label"]),
        fn("list_series",
           "Distinct label sets of a metric family, with point counts and time bounds.",
           {"metric": {"type": "string"},
            "limit": {"type": "integer", "description": "max series, default 25"}},
           ["metric"]),
        fn("query_metric",
           "Evaluate a metric expression on a time grid. Grammar: "
           '"name{label="v", label=~"re"}" | rate(name[5m]) | increase(name[1h]) | '
           'delta(gauge[1h]) | sum|avg|min|max|count [by (a,b)] (expr). '
           "Cumulative counters are returned as stored; use rate/increase for the slope.",
           {"expr": {"type": "string"}, **time_args}, ["expr"]),
        fn("query_histogram",
           "Quantiles of a histogram family over time. Deltas of the cumulative buckets "
           "are merged per group, which is what histogram_quantile(rate(...)) does.",
           {"metric": {"type": "string"},
            "quantiles": {"type": "array", "items": {"type": "number"},
                          "description": "default [0.5,0.95,0.99]"},
            "group_by": {"type": "array", "items": {"type": "string"},
                         "description": "label names to aggregate over"},
            "matchers": {"type": "object",
                         "description": 'label equality filters, e.g. {"http.route": "/"}'},
            **time_args}, ["metric"]),
        fn("query_logs",
           "Search log records. Grammar: {service_name=\"mail01\", severity=~\"WARN|ERROR\"} "
           'followed by filters: |= "text", != "text", |~ "regex", !~ "regex". '
           "Beyond service_name/severity/trace_id, any attribute key may be used as a label.",
           {"query": {"type": "string"}, **time_args,
            "limit": {"type": "integer", "description": "max lines, default 30"},
            "order": {"type": "string", "enum": ["asc", "desc"]}}, ["query"]),
        fn("count_logs",
           "Count log records per time bucket and service. The cheap way to see a rate "
           "change without downloading the lines.",
           {"query": {"type": "string"},
            "interval": {"type": "string", "description": "bucket width, e.g. 1m"},
            **time_args}, ["query"]),
        fn("list_span_names",
           "Span names and per-name counts (and error counts), optionally for one service.",
           {"service": {"type": "string"}}),
        fn("search_traces",
           "Find spans by service, name, status, duration and attributes. Returns one row "
           "per matching span; follow up with get_trace.",
           {"service": {"type": "string"}, "name": {"type": "string"},
            "status": {"type": "string", "enum": ["ok", "error", "unset"]},
            "min_duration_ms": {"type": "number"}, "max_duration_ms": {"type": "number"},
            "attribute_filters": {"type": "object",
                                  "description": 'exact attribute matches, e.g. {"newsletter.mode": "to_field"}'},
            "limit": {"type": "integer", "description": "max spans, default 25"},
            **{k: v for k, v in time_args.items() if k != "step"}},
           []),
        fn("get_trace",
           "All spans of one trace, ordered by start, with parent ids, durations, status "
           "and attributes.",
           {"trace_id": {"type": "string"}}, ["trace_id"]),
    ]


class Toolbox:
    """Executes tool calls against one warehouse and enforces the budgets."""

    def __init__(self, view: WarehouseView, limits: Limits, max_result_chars: int = 16000):
        self.view = view
        self.limits = limits
        self.max_result_chars = max_result_chars
        self.calls = 0
        self.by_name: dict[str, int] = {}

    def call(self, name: str, arguments: dict | str) -> str:
        self.calls += 1
        self.by_name[name] = self.by_name.get(name, 0) + 1
        if isinstance(arguments, str):
            try:
                arguments = json.loads(arguments or "{}")
            except json.JSONDecodeError as exc:
                raise ToolError(f"arguments are not valid JSON: {exc}") from exc
        handler = getattr(self, f"_tool_{name}", None)
        if handler is None:
            raise ToolError(f"unknown tool {name!r}; available: {', '.join(sorted(self._names()))}")
        try:
            result = handler(**arguments)
        except QueryError as exc:
            raise ToolError(f"{name}: {exc}") from exc
        except TypeError as exc:
            raise ToolError(f"{name}: bad arguments: {exc}") from exc
        return self._encode(result)

    def _names(self) -> set[str]:
        return {n[len("_tool_"):] for n in dir(self) if n.startswith("_tool_")}

    def _fit_series(self, result: dict, floor_points: int = 4) -> dict:
        """Keep the answer inside the result budget by losing resolution first.

        A hard character cut used to end the JSON mid-array, and a later series
        simply was not in the text any more: one investigator concluded the
        /var/spool filesystem series did not exist while it was sitting behind
        45 points of `/`. So the points give way before the series do, the
        overview always names every series, and `trimmed` says what was lost.
        """
        if len(json.dumps(result, default=str, separators=(",", ":"))) <= self.max_result_chars:
            return result
        cap = self.limits.max_points_per_series
        while cap > floor_points:
            cap //= 2
            result = dict(result)
            result["points_capped_per_series"] = cap
            result["series"] = [dict(s, points=(s.get("points") or [])[:cap]) if "points" in s else s
                                for s in result.get("series", [])]
            result["trimmed"] = f"points cut to {cap} per series to fit the result budget"
            if len(json.dumps(result, default=str, separators=(",", ":"))) <= self.max_result_chars:
                return result
        # Still too large: drop whole series from the tail, never from the middle,
        # and keep the overview so the reader knows they exist.
        kept = result.get("series", [])
        while len(kept) > 1:
            kept = kept[:-1]
            result = dict(result, series=kept, series_truncated=True,
                          trimmed=f"only {len(kept)} of {result.get('series_count', len(kept))} "
                                  "series shown; the overview lists the rest")
            if len(json.dumps(result, default=str, separators=(",", ":"))) <= self.max_result_chars:
                return result
        return result

    def _encode(self, result) -> str:
        body = json.dumps(result, default=str, separators=(",", ":"))
        if len(body) > self.max_result_chars:
            body = body[: self.max_result_chars]
            return body + f'…"}}  [TRUNCATED: result exceeded {self.max_result_chars} chars]'
        return body

    def _window(self, start, end, step=None) -> tuple[int, int, int]:
        # A missing bound means "the whole capture", not "now": the agent is
        # exploring a backdated dataset and would otherwise query an empty window.
        start_ns = (self.view.wh.start_ns if start in (None, "")
                    else timeutil.parse_time_expr(start, start_ns=self.view.wh.start_ns,
                                                  end_ns=self.view.wh.end_ns))
        end_ns = (self.view.wh.end_ns if end in (None, "")
                  else timeutil.parse_time_expr(end, start_ns=self.view.wh.start_ns,
                                                end_ns=self.view.wh.end_ns))
        if end_ns <= start_ns:
            raise ToolError("end must be after start")
        if step:
            step_ns = timeutil.parse_duration(step)
        else:
            step_ns = max(15 * timeutil.NS, (end_ns - start_ns) // 180)
        return start_ns, end_ns, step_ns

    # -- tools -------------------------------------------------------------
    def _tool_describe_dataset(self) -> dict:
        return self.view.info()

    def _tool_list_services(self) -> dict:
        logs = {r["service"]: r for r in self.view.logs.services()}
        spans = {r["service"]: r for r in self.view.spans.services()}
        metrics: dict[str, int] = {}
        for row in self.view.metrics.metrics():
            metrics[row["service"]] = metrics.get(row["service"], 0) + row["points"]
        services = sorted(set(logs) | set(spans) | set(metrics))
        instances = {row["service"]: row["instance"] for row in self.view.metrics.instances()}
        return {"services": [
            {
                "service": s,
                "metric_points": metrics.get(s, 0),
                "log_lines": logs.get(s, {}).get("lines", 0),
                "spans": spans.get(s, {}).get("spans", 0),
                "traced": s in spans,
                "instance": instances.get(s, ""),
            }
            for s in services
        ]}

    def _tool_list_metrics(self, service: str | None = None,
                           name_contains: str | None = None) -> dict:
        return {"metrics": self.view.metrics.metrics(service=service, contains=name_contains)}

    def _tool_list_labels(self, metric: str) -> dict:
        labels = self.view.metrics.labels(metric)
        if not labels:
            raise ToolError(f"no metric named {metric!r}; try list_metrics")
        return {"metric": metric, "labels": labels}

    def _tool_list_label_values(self, metric: str, label: str) -> dict:
        values = self.view.metrics.label_values(metric, label)
        if not values:
            raise ToolError(f"{metric!r} has no label {label!r}")
        return {"metric": metric, "label": label, "values": values}

    def _tool_list_series(self, metric: str, limit: int = 0) -> dict:
        series = self.view.metrics.series_for(metric, limit=limit or None)
        if not series:
            raise ToolError(f"no metric named {metric!r}; try list_metrics")
        return {"metric": metric,
                "truncated": len(series) >= (limit or self.limits.max_series),
                "series": series}

    def _tool_query_metric(self, expr: str, start: str | None = None,
                           end: str | None = None, step: str | None = None) -> dict:
        start_ns, end_ns, step_ns = self._window(start, end, step)
        series, stats = self.view.metrics.evaluate(expr, start_ns, end_ns, step_ns)
        cap = self.limits.max_points_per_series
        payload = [s.to_json(limit=cap) for s in series[: self.limits.max_series]]
        return self._fit_series({
            "expr": expr,
            "window": {"start": timeutil.format_ns(start_ns), "end": timeutil.format_ns(end_ns),
                       "step": timeutil.format_duration(step_ns)},
            "series_count": len(series),
            "series_truncated": len(series) > len(payload),
            # First key on purpose: a result that is trimmed for size must still
            # name every series it contains.
            "series_overview": [s.overview() for s in series[: self.limits.max_series]],
            "points_capped_per_series": cap,
            "stats": stats,
            "series": payload,
        })

    def _tool_query_histogram(self, metric: str, quantiles: list | None = None,
                              group_by: list | None = None, matchers: dict | None = None,
                              start: str | None = None, end: str | None = None,
                              step: str | None = None) -> dict:
        from .querylang import Matcher

        start_ns, end_ns, step_ns = self._window(start, end, step)
        qs = [float(q) for q in (quantiles or [0.5, 0.95, 0.99])]
        if not all(0 <= q <= 1 for q in qs):
            raise ToolError("quantiles must be between 0 and 1")
        ms = tuple(Matcher(k, "=", str(v)) for k, v in (matchers or {}).items())
        out, stats = self.view.metrics.histogram_quantiles(
            metric, start_ns, end_ns, step_ns, qs, tuple(group_by or ()), ms)
        return self._fit_series({
            "metric": metric, "quantiles": qs, "stats": stats,
            "series_truncated": len(out) > self.limits.max_series,
            "series_overview": [{"labels": s.get("labels", {})} for s in out[: self.limits.max_series]],
            "series": out[: self.limits.max_series],
        })

    def _tool_query_logs(self, query: str, start: str | None = None,
                         end: str | None = None, limit: int = 30,
                         order: str = "asc") -> dict:
        start_ns, end_ns, _ = self._window(start, end)
        return self.view.logs.search(query, start_ns, end_ns, limit=min(limit, 200), order=order)

    def _tool_count_logs(self, query: str, interval: str = "1m",
                         start: str | None = None, end: str | None = None) -> dict:
        start_ns, end_ns, _ = self._window(start, end)
        return self.view.logs.count(query, start_ns, end_ns, timeutil.parse_duration(interval))

    def _tool_list_span_names(self, service: str | None = None) -> dict:
        return {"spans": self.view.spans.names(service)}

    def _tool_search_traces(self, service: str | None = None, name: str | None = None,
                            status: str | None = None, min_duration_ms: float | None = None,
                            max_duration_ms: float | None = None,
                            attribute_filters: dict | None = None,
                            start: str | None = None, end: str | None = None,
                            limit: int = 25) -> dict:
        start_ns = timeutil.parse_time_expr(start, start_ns=self.view.wh.start_ns,
                                            end_ns=self.view.wh.end_ns) if start else None
        end_ns = timeutil.parse_time_expr(end, start_ns=self.view.wh.start_ns,
                                          end_ns=self.view.wh.end_ns) if end else None
        return self.view.spans.search(
            service=service, name=name, status=status,
            min_duration_ms=min_duration_ms, max_duration_ms=max_duration_ms,
            start_ns=start_ns, end_ns=end_ns,
            attribute_filters=attribute_filters, limit=min(limit, 200))

    def _tool_get_trace(self, trace_id: str) -> dict:
        return self.view.spans.get_trace(trace_id)
