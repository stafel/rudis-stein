"""Render the evaluation into the two artifacts the next round needs.

``findings.yaml`` is for the coding agent: stable ids, evidence, expectations,
repro and an acceptance check per finding.
``report.md`` is for a human: what the investigator got right, what the dataset
gets wrong, and where the budget went.
"""

from __future__ import annotations

import json
from datetime import datetime, timezone
from pathlib import Path

import yaml

from . import timeutil
from .findings import Finding, SEVERITY_ORDER


def write_findings(path: Path, findings: list[Finding], *, meta: dict) -> None:
    payload = {
        "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "run": meta,
        "counts": {
            "open": sum(1 for f in findings if f.status == "open"),
            "known": sum(1 for f in findings if f.status == "known"),
            "rejected": sum(1 for f in findings if f.status in ("rejected", "false_positive", "agent_error")),
            "intentional": sum(1 for f in findings if f.status == "intentional"),
            "unreviewed": sum(1 for f in findings if f.status == "unreviewed"),
        },
        "findings": [f.to_yaml() for f in findings],
    }
    path.write_text(yaml.safe_dump(payload, sort_keys=False, allow_unicode=True,
                                   width=100), encoding="utf-8")


def load_findings(path: Path) -> dict:
    """Re-read a previous findings.yaml, for re-judging a finished run."""
    raw = yaml.safe_load(Path(path).read_text(encoding="utf-8")) or {}
    return {"run": raw.get("run") or {}, "findings": raw.get("findings") or []}


def write_report(path: Path, *, run_id: str, meta: dict, findings: list[Finding],
                 diagnosis: dict, judge_payload: dict, checks: list,
                 usage: dict, transcript_path: Path | None, repro: str) -> None:
    out: list[str] = []
    add = out.append

    add(f"# Telemetry evaluation — {run_id}\n")
    add("Black-box review of the simulated incident telemetry. The investigator "
        "saw only the signals; the oracle saw the raw capture; the judge saw both.\n")
    add("| | |\n|---|---|")
    add(f"| Variant | `{meta.get('variant')}` |")
    for key, value in (meta.get("axes") or {}).items():
        add(f"| axis `{key}` | `{value}` |")
    add(f"| Window | `{meta.get('window')}` (compressed replay) |")
    add(f"| Seed | `{meta.get('seed')}` |")
    add(f"| Capture | `{meta.get('data_start')}` … `{meta.get('data_end')}` |")
    add(f"| Signals | {meta.get('counts', {}).get('metric_points', 0)} metric points, "
        f"{meta.get('counts', {}).get('log_records', 0)} logs, "
        f"{meta.get('counts', {}).get('spans', 0)} spans |")
    if usage:
        tokens = usage.get("usage") or {}
        add(f"| Investigator | {tokens.get('calls', usage.get('calls', 0))} calls, "
            f"{tokens.get('total_tokens', usage.get('total_tokens', 0))} tokens, "
            f"{usage.get('elapsed_s', 0):.0f}s, {usage.get('tool_calls', 0)} tool calls |")
        add(f"| Stop reason | `{usage.get('stop_reason', 'unknown')}` |")
    add("")

    if meta.get("judge_errors") and not judge_payload.get("scores"):
        add("> **The judge did not return a verdict.** Every finding below is "
            "`unreviewed`: nothing was classified, so nothing here is confirmed "
            "work.\n>\n> " + "; ".join(meta["judge_errors"])[:600] + "\n")

    if judge_payload.get("scores"):
        add("## Scores (judge)\n")
        add("| Axis | Score |\n|---|---|")
        for axis, score in judge_payload["scores"].items():
            add(f"| {axis.replace('_', ' ')} | {score}/5 |")
        add("")
        if judge_payload.get("summary"):
            add(judge_payload["summary"].strip() + "\n")

    if diagnosis:
        add("## What the investigator concluded\n")
        add(diagnosis.get("summary", "").strip() + "\n")
        if diagnosis.get("root_causes"):
            add("**Root causes**\n")
            for rc in diagnosis["root_causes"]:
                add(f"- {rc.get('cause', '')} _(confidence: {rc.get('confidence', '?')})_")
            add("")
        if diagnosis.get("detection_gap"):
            add(f"**Detection gap:** {diagnosis['detection_gap'].strip()}\n")
        if judge_payload.get("diagnosis_verdict"):
            verdict = judge_payload["diagnosis_verdict"]
            for key, title in (("missing", "Missed"), ("wrong", "Wrong")):
                if verdict.get(key):
                    add(f"**{title}:** " + "; ".join(verdict[key]) + "\n")

    open_findings = [f for f in findings if f.status == "open"]
    unreviewed = [f for f in findings if f.status == "unreviewed"]
    known = [f for f in findings if f.status == "known"]
    rejected = [f for f in findings if f.status in ("rejected", "false_positive", "agent_error")]

    add(f"## Open findings ({len(open_findings)})\n")
    add("These are new, unclassified defects: the work for the next round.\n")
    if not open_findings:
        add("_None._\n")
    for f in open_findings:
        add(f"### {f.id} — {f.title}\n")
        add(f"- **Severity:** {f.severity} · **Category:** {f.category} · "
            f"**Sources:** {', '.join(f.sources)} · **Confidence:** {f.confidence}")
        if f.known_issue:
            add(f"- **Known issue:** {f.known_issue}")
        if f.why_it_matters:
            add(f"- **Why it matters:** {f.why_it_matters}")
        if f.expected:
            add(f"- **Expected:** {f.expected}")
        if f.actual:
            add(f"- **Actual:** {f.actual}")
        for ev in f.evidence[:4]:
            query = ev.get("query", "")
            obs = ev.get("observation", "")
            add(f"- **Evidence:** `{query}`" + (f" — {obs}" if obs else ""))
        add("")

    if unreviewed:
        add(f"## Unreviewed ({len(unreviewed)})\n")
        add("The judge returned no verdict for these. They are neither confirmed work "
            "nor cleared: read them before counting the round.\n")
        for f in unreviewed:
            add(f"- {f.title} _(by {', '.join(f.sources)})_")
        add("")

    add(f"## Known issues reproduced ({len(known)})\n")
    add("Already documented in `docs/telemetry-eval-findings.md` and "
        "`eval/oracle/known_issues.yaml`: still open in the simulator, but not new "
        "discoveries, so they are not counted as work twice.\n")
    for f in known:
        add(f"- {f.known_issue or '?'} · {f.title} _(by {', '.join(f.sources)})_")
    add("")

    if rejected:
        add(f"## Rejected or misattributed ({len(rejected)})\n")
        for f in rejected:
            add(f"- {f.title} — **{f.verdict or f.status}**")
        add("")

    failed = [c for c in checks if c.failed]
    add(f"## Oracle ({len(checks) - len(failed)} passed, {len(failed)} failed)\n")
    add("| Check | Status | Detail |\n|---|---|---|")
    for c in checks:
        detail = (c.detail or "").replace("|", "\\|")
        add(f"| `{c.id}` | {c.status} | {detail[:180]} |")
    add("")

    if judge_payload.get("missed_diagnosis"):
        add("## What a competent SRE would also have found\n")
        add(str(judge_payload["missed_diagnosis"]).strip() + "\n")

    add("## Reproduce\n")
    add("```bash")
    add(repro)
    add("```\n")
    if transcript_path:
        add(f"Full transcript: `{transcript_path}`\n")
    path.write_text("\n".join(out), encoding="utf-8")


def write_oracle_json(path: Path, checks: list, story_clock) -> None:
    payload = {
        "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "summary": {
            status: sum(1 for c in checks if c.status == status)
            for status in ("pass", "fail", "warn", "skip")
        },
        "compression": {
            "story_minutes_per_wall_minute": round(story_clock.scale / 60.0, 2),
            "phases": [{"id": p.id, "kind": p.kind,
                        "story_start_minutes": round(p.story_start_ns / 60e9, 1),
                        "duration_minutes": round(p.duration_ns / 60e9, 1)}
                       for p in story_clock.phases],
        },
        "checks": [c.to_json() for c in checks],
    }
    path.write_text(json.dumps(payload, indent=2), encoding="utf-8")


def severity_counts(findings: list[Finding]) -> dict:
    open_findings = [f for f in findings if f.status == "open"]
    return {sev: sum(1 for f in open_findings if f.severity == sev)
            for sev in sorted(SEVERITY_ORDER)}
