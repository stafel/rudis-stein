"""Shared fixtures: a tiny, hand-written capture.

The fixture is deliberately small and deterministic so a test failure points at
the query engine, not at the simulator. It contains just enough of the incident's
shape for the oracle to have something to score: a counter that rises, a gauge,
a histogram, a log line with a trace id, and one parent/child span pair.
"""

from __future__ import annotations

import json
from pathlib import Path

import pytest

NS = 1_000_000_000
T0 = 1_700_000_000 * NS  # arbitrary but fixed


def ts(offset_s: float) -> str:
    from datetime import datetime, timezone

    ns = T0 + int(offset_s * NS)
    dt = datetime.fromtimestamp(ns / NS, tz=timezone.utc)
    return dt.strftime("%Y-%m-%dT%H:%M:%S.") + f"{offsets_ns(offset_s) % 10**9:09d}Z"


def offsets_ns(offset_s: float) -> int:
    return int(offset_s * NS)


def metric(name, service, *, mtype="sum", unit="", labels=None, points=(), hist=None,
           temporality="cumulative"):
    rows = []
    if hist is None:
        for offset, value in points:
            rows.append({
                "kind": "metric", "service": service, "scope": "shop-sim",
                "name": name, "unit": unit, "type": mtype, "temporality": temporality,
                "attributes": labels or {}, "resource": {"service.name": service},
                "start": ts(0), "time": ts(offset), "value": value,
            })
        return rows
    if hist is not None:
        bounds, counts, count, total = hist
        for offset, _ in points:
            rows.append({
                "kind": "metric", "service": service, "scope": "shop-sim",
                "name": name, "unit": unit, "type": "histogram",
                "temporality": temporality, "attributes": labels or {},
                "resource": {"service.name": service}, "start": ts(0), "time": ts(offset),
                "histogram": {"bounds": bounds, "counts": counts, "count": count, "sum": total},
            })
    return rows


def metric_histogram(name, service, *, unit="", labels=None, samples=()):
    rows = []
    bounds = [0.1, 1, 10]
    for offset, counts, count, total in samples:
        rows.append({
            "kind": "metric", "service": service, "scope": "shop-sim",
            "name": name, "unit": unit, "type": "histogram", "temporality": "cumulative",
            "attributes": labels or {}, "resource": {"service.name": service},
            "start": ts(0), "time": ts(offset),
            "histogram": {"bounds": bounds, "counts": counts, "count": count, "sum": total},
        })
    return rows


def log(offset, service, body, severity="INFO", labels=None, trace_id="", span_id=""):
    return {
        "kind": "log", "service": service, "scope": "shop-sim",
        "resource": {"service.name": service}, "time": ts(offset), "severity": severity,
        "body": body, "attributes": labels or {}, "trace_id": trace_id, "span_id": span_id,
    }


def span(offset, service, name, *, trace_id="t1", span_id="s1", parent="",
         duration=0.1, status="ok", attrs=None):
    return {
        "kind": "span", "service": service, "scope": "shop-sim",
        "resource": {"service.name": service}, "name": name,
        "trace_id": trace_id, "span_id": span_id, "parent_span_id": parent,
        "span_kind": "server", "start": ts(offset), "end": ts(offset + duration),
        "status": status, "status_message": "", "attributes": attrs or {},
    }


def write_capture(directory: Path, metrics: list, logs: list, spans: list,
                  *, story_active="987m", window="45m", variant="leak-to-field") -> Path:
    directory.mkdir(parents=True, exist_ok=True)
    for name, rows in (("metrics.jsonl", metrics), ("logs.jsonl", logs),
                       ("spans.jsonl", spans)):
        with (directory / name).open("w", encoding="utf-8") as handle:
            for row in rows:
                handle.write(json.dumps(row) + "\n")
    (directory / "capture.json").write_text(json.dumps({
        "format": "shop-sim-capture-v1",
        "counts": {"metric_points": len(metrics), "log_records": len(logs),
                   "spans": len(spans)},
    }))
    (directory / "run.json").write_text(json.dumps({
        "format": "shop-sim-capture-meta-v1",
        "scenario": "newsletter-leak", "variant": variant,
        "axes": {"mta_fault": "retry_on_550", "queue_driver": "newsletter_flood",
                 "recovery": "restart_false_hope",
                 "operator_action": "db_delete_where",
                 "recipient_disclosure": "to_field"},
        "seed": 20241201, "mode": "instant", "window": window,
        "metric_interval": "15s", "volume": 1, "sim_tags": False,
        "story": "7037m", "story_active": story_active,
        "phases": [
            {"id": "pre-deploy", "kind": "active", "duration": "90m", "story_from": "0s"},
            {"id": "gap", "kind": "idle", "duration": "800m", "story_from": "90m"},
            {"id": "campaign", "kind": "active", "duration": "897m", "story_from": "890m"},
        ],
    }))
    return directory


@pytest.fixture()
def sample_capture(tmp_path: Path) -> Path:
    metrics = []
    metrics += metric("http.server.request.count", "shop-web", unit="{request}",
                      labels={"http.route": "/", "http.response.status_code": "200"},
                      points=[(0, 10), (15, 20), (30, 30)])
    metrics += metric("http.server.request.count", "shop-web", unit="{request}",
                      labels={"http.route": "/", "http.response.status_code": "500"},
                      points=[(0, 0), (15, 0), (30, 0)])
    metrics += metric("postfix.qmgr.messages_deferred", "mail01", mtype="gauge",
                      unit="{message}", labels={"queue": "deferred"},
                      points=[(0, 0), (15, 500), (30, 900)])
    metrics += metric("smtp.delivery.attempts_total", "mail01", unit="{attempt}",
                      labels={"code": "550"}, points=[(0, 0), (15, 40), (30, 90)])
    metrics += metric("smtp.delivery.result_total", "mail01", unit="{message}",
                      labels={"outcome": "deferred"}, points=[(0, 0), (15, 10), (30, 20)])
    metrics += metric_histogram("dovecot.imap.command.duration", "mail01", unit="s",
                                labels={"command": "FETCH"},
                                samples=[(0, [0, 5, 10, 15], 30, 42.0),
                                         (15, [0, 10, 20, 30], 60, 84.0),
                                         (30, [0, 15, 30, 45], 90, 126.0)])
    metrics += metric("newsletter.recipients", "newsletter-worker", unit="{recipient}",
                      labels={"outcome": "sent"}, points=[(0, 0), (30, 12400)])
    metrics += metric("newsletter.recipients", "newsletter-worker", unit="{recipient}",
                      labels={"outcome": "delivered"}, points=[(0, 0), (30, 5700)])

    logs = [
        log(1, "shop-web", '10.0.0.1 - - "GET / HTTP/1.1" 200 12ms "-" "curl"',
            labels={"http.response.status_code": "200"}, trace_id="t1", span_id="s1"),
        log(5, "mail01", "smtp[4F2A1B]: to=<kunde@gmail.com>, status=deferred "
                          "(host gmx.ch said: 550 5.7.1 SPAM filter has blocked this source IP)"),
        log(6, "ticketing", "New ticket #8123 created: Postfach empfängt seit Samstag keine neuen Mails"),
        log(7, "postgres", "AUDIT statement executed by developer@bastion: DELETE FROM newsletter_recipients"),
        log(9, "ticketing", "New ticket #8124 created: Onlineshop nicht erreichbar"),
        log(10, "mail01", "local[3312]: fatal: mail01.rudisauto.ch: No space left on device",
            severity="ERROR"),
    ]
    spans = [
        span(0, "shop-web", "GET /", trace_id="t1", span_id="s1", duration=0.2),
        span(0.01, "shop-api", "handle /", trace_id="t1", span_id="s2", parent="s1",
             duration=0.1),
        span(1, "newsletter-worker", "newsletter campaign", trace_id="t2", span_id="c1",
             duration=60, attrs={"newsletter.recipients": 12400,
                                 "newsletter.mode": "to_field"}),
    ]
    return write_capture(tmp_path / "capture", metrics, logs, spans)


@pytest.fixture()
def warehouse_view(sample_capture):
    import sys
    from pathlib import Path as P

    sys.path.insert(0, str(P(__file__).resolve().parent.parent))
    from lib.capture import build
    from lib.warehouse import WarehouseView

    wh = build(sample_capture, sample_capture.parent / "warehouse.db")
    view = WarehouseView(wh)
    yield view
    wh.close()
