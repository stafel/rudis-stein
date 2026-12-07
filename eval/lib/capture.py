"""Load a ``shop-sim`` JSONL capture into a queryable SQLite warehouse.

The capture is what the simulator would have sent OTLP: metric data points with
labels, log records and spans. No Prometheus, Loki, Tempo or container runtime
is involved, which is what lets the evaluation run on a plain machine.

The warehouse keeps the OTLP metric names (dots) and also stores the
Prometheus-style underscored form, so a query may use either. It deliberately
does *not* apply Prometheus' unit suffixes or ``_total`` rewriting: inventing
those names would hide naming problems instead of exposing them to the
evaluator.
"""

from __future__ import annotations

import json
import os
import sqlite3
import sys
from pathlib import Path

from . import timeutil

SCHEMA = """
PRAGMA journal_mode = WAL;
PRAGMA synchronous = OFF;

CREATE TABLE IF NOT EXISTS metric_points (
    id          INTEGER PRIMARY KEY,
    service     TEXT NOT NULL,
    name        TEXT NOT NULL,
    norm_name   TEXT NOT NULL,
    unit        TEXT,
    mtype       TEXT NOT NULL,
    temporality TEXT,
    labels      TEXT,
    start_ns    INTEGER,
    t_ns        INTEGER NOT NULL,
    value       REAL,
    bounds      TEXT,
    counts      TEXT,
    h_count     INTEGER,
    h_sum       REAL,
    scope       TEXT,
    resource    TEXT
);
CREATE TABLE IF NOT EXISTS metric_labels (
    point_id INTEGER NOT NULL,
    key      TEXT NOT NULL,
    value    TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS logs (
    id       INTEGER PRIMARY KEY,
    service  TEXT NOT NULL,
    severity TEXT,
    body     TEXT NOT NULL,
    labels   TEXT,
    trace_id TEXT,
    span_id  TEXT,
    scope    TEXT,
    resource TEXT,
    t_ns     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS spans (
    id            INTEGER PRIMARY KEY,
    service       TEXT NOT NULL,
    name          TEXT NOT NULL,
    scope         TEXT,
    resource      TEXT,
    trace_id      TEXT NOT NULL,
    span_id       TEXT NOT NULL,
    parent_id     TEXT,
    kind          TEXT,
    status        TEXT,
    status_message TEXT,
    start_ns      INTEGER NOT NULL,
    end_ns        INTEGER NOT NULL,
    labels        TEXT
);
"""

INDEXES = """
CREATE INDEX IF NOT EXISTS idx_mp_name_t ON metric_points(norm_name, t_ns);
CREATE INDEX IF NOT EXISTS idx_mp_service ON metric_points(service);
CREATE INDEX IF NOT EXISTS idx_ml_key_val ON metric_labels(key, value);
CREATE INDEX IF NOT EXISTS idx_ml_point ON metric_labels(point_id);
CREATE INDEX IF NOT EXISTS idx_logs_t ON logs(t_ns);
CREATE INDEX IF NOT EXISTS idx_logs_service_t ON logs(service, t_ns);
CREATE INDEX IF NOT EXISTS idx_logs_trace ON logs(trace_id);
CREATE INDEX IF NOT EXISTS idx_spans_trace ON spans(trace_id);
CREATE INDEX IF NOT EXISTS idx_spans_service_t ON spans(service, start_ns);
CREATE INDEX IF NOT EXISTS idx_spans_name ON spans(name);
CREATE INDEX IF NOT EXISTS idx_spans_status ON spans(status);
"""


class CaptureError(RuntimeError):
    pass


def _regexp(pattern: str, value: str | None) -> int:
    import re

    if value is None:
        return 0
    try:
        return 1 if re.search(pattern, value) else 0
    except re.error:
        return 0


def _norm(name: str) -> str:
    return name.replace(".", "_")


def read_meta(capture_dir: Path) -> dict:
    meta = {}
    for name in ("run.json", "capture.json"):
        path = capture_dir / name
        if path.exists():
            meta[name] = json.loads(path.read_text())
    if not meta:
        raise CaptureError(f"{capture_dir}: no run.json or capture.json; is this a --capture directory?")
    return meta


def _iter_jsonl(path: Path, kind: str):
    if not path.exists():
        raise CaptureError(f"{path}: missing {kind} file in capture")
    with path.open("r", encoding="utf-8") as handle:
        for lineno, line in enumerate(handle, 1):
            line = line.strip()
            if not line:
                continue
            try:
                yield json.loads(line)
            except json.JSONDecodeError as exc:  # pragma: no cover - corrupt capture
                raise CaptureError(f"{path}:{lineno}: {exc}") from exc


def _labels(row: dict) -> str:
    labels = row.get("attributes") or {}
    return json.dumps(labels, sort_keys=True, separators=(",", ":")) if labels else "{}"


class Warehouse:
    """A SQLite-backed view of one capture."""

    def __init__(self, db_path: Path):
        self.db_path = Path(db_path)
        self.db_path.parent.mkdir(parents=True, exist_ok=True)
        if self.db_path.exists():
            self.db_path.unlink()
        self.conn = sqlite3.connect(str(self.db_path))
        self.conn.create_function("regexp", 2, _regexp)
        self.conn.executescript(SCHEMA)

    def close(self) -> None:
        self.conn.commit()
        self.conn.close()

    def load(self, capture_dir: Path, progress=None) -> dict:
        capture_dir = Path(capture_dir)
        meta = read_meta(capture_dir)
        counts = {"metric_points": 0, "logs": 0, "spans": 0}
        cur = self.conn.cursor()

        cur.execute("BEGIN")
        for row in _iter_jsonl(capture_dir / "metrics.jsonl", "metrics"):
            labels = row.get("attributes") or {}
            hist = row.get("histogram") or {}
            cur.execute(
                "INSERT INTO metric_points (service,name,norm_name,unit,mtype,temporality,"
                "labels,start_ns,t_ns,value,bounds,counts,h_count,h_sum,scope,resource) "
                "VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
                (
                    row.get("service", ""), row.get("name", ""), _norm(row.get("name", "")),
                    row.get("unit", ""), row.get("type", "gauge"), row.get("temporality", ""),
                    _labels(row),
                    timeutil.parse_ns(row["start"]) if row.get("start") else None,
                    timeutil.parse_ns(row["time"]),
                    row.get("value"),
                    json.dumps(hist["bounds"]) if hist else None,
                    json.dumps(hist["counts"]) if hist else None,
                    hist.get("count"),
                    hist.get("sum"),
                    row.get("scope", ""),
                    json.dumps(row.get("resource") or {}, sort_keys=True),
                ),
            )
            pid = cur.lastrowid
            if labels:
                cur.executemany(
                    "INSERT INTO metric_labels (point_id,key,value) VALUES (?,?,?)",
                    [(pid, k, str(v)) for k, v in labels.items()],
                )
            counts["metric_points"] += 1
            if progress and counts["metric_points"] % 5000 == 0:
                progress(f"  metric points: {counts['metric_points']}")

        cur.execute("COMMIT")
        cur.execute("BEGIN")
        for row in _iter_jsonl(capture_dir / "logs.jsonl", "logs"):
            cur.execute(
                "INSERT INTO logs (service,severity,body,labels,trace_id,span_id,scope,resource,t_ns) "
                "VALUES (?,?,?,?,?,?,?,?,?)",
                (
                    row.get("service", ""), row.get("severity", ""), row.get("body", ""),
                    _labels(row), row.get("trace_id", ""), row.get("span_id", ""),
                    row.get("scope", ""),
                    json.dumps(row.get("resource") or {}, sort_keys=True),
                    timeutil.parse_ns(row["time"]),
                ),
            )
            counts["logs"] += 1
            if progress and counts["logs"] % 50000 == 0:
                progress(f"  logs: {counts['logs']}")
        cur.execute("COMMIT")

        cur.execute("BEGIN")
        for row in _iter_jsonl(capture_dir / "spans.jsonl", "spans"):
            cur.execute(
                "INSERT INTO spans (service,name,scope,resource,trace_id,span_id,parent_id,kind,status,"
                "status_message,start_ns,end_ns,labels) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
                (
                    row.get("service", ""), row.get("name", ""), row.get("scope", ""),
                    json.dumps(row.get("resource") or {}, sort_keys=True),
                    row.get("trace_id", ""),
                    row.get("span_id", ""), row.get("parent_span_id", ""),
                    row.get("span_kind", ""), row.get("status", ""),
                    row.get("status_message", ""),
                    timeutil.parse_ns(row["start"]), timeutil.parse_ns(row["end"]),
                    _labels(row),
                ),
            )
            counts["spans"] += 1
            if progress and counts["spans"] % 50000 == 0:
                progress(f"  spans: {counts['spans']}")
        cur.execute("COMMIT")
        cur.executescript(INDEXES)
        self.conn.commit()

        self.meta = meta
        bounds = self.conn.execute(
            "SELECT MIN(t), MAX(t) FROM ("
            " SELECT MIN(t_ns) AS t FROM metric_points UNION ALL"
            " SELECT MIN(t_ns) FROM logs UNION ALL"
            " SELECT MIN(start_ns) FROM spans UNION ALL"
            " SELECT MAX(t_ns) FROM metric_points UNION ALL"
            " SELECT MAX(t_ns) FROM logs UNION ALL"
            " SELECT MAX(end_ns) FROM spans)"
        ).fetchone()
        self.start_ns = int(bounds[0] or 0)
        self.end_ns = int(bounds[1] or 0)
        counts["start"] = timeutil.format_ns(self.start_ns)
        counts["end"] = timeutil.format_ns(self.end_ns)
        return counts


def build(capture_dir: Path, db_path: Path, progress=None) -> Warehouse:
    wh = Warehouse(db_path)
    wh.load(capture_dir, progress=progress)
    return wh


def main(argv: list[str]) -> int:  # pragma: no cover - CLI convenience
    if len(argv) != 3:
        print("usage: python -m lib.capture <capture-dir> <warehouse.db>", file=sys.stderr)
        return 2
    wh = build(Path(argv[1]), Path(argv[2]), progress=print)
    print(f"loaded {os.path.getsize(wh.db_path) // (1024 * 1024)} MiB into {wh.db_path}")
    print(f"window: {timeutil.format_ns(wh.start_ns)} .. {timeutil.format_ns(wh.end_ns)}")
    return 0


if __name__ == "__main__":  # pragma: no cover
    raise SystemExit(main(sys.argv))
