"""Orchestration: capture, load, oracle, investigate, judge, report.

The whole run is one function so that the CLI stays a thin wrapper and a test can
drive the same path with a fake model.
"""

from __future__ import annotations

import json
import shutil
import subprocess
import sys
import time
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path

from . import agent, findings as F, judge, oracle, report
from .capture import build as build_warehouse
from .config import Settings, ROOT
from .llm import ChatClient, LLMError
from .storyclock import StoryClock
from .tools import Limits, Toolbox
from .warehouse import WarehouseView


@dataclass
class RunResult:
    run_id: str
    out_dir: Path
    findings: list[F.Finding]
    checks: list
    summary: dict

    @property
    def report_path(self) -> Path:
        return self.out_dir / "report.md"

    @property
    def findings_path(self) -> Path:
        return self.out_dir / "findings.yaml"


def _log(message: str) -> None:
    print(message, flush=True)


def _newest_source() -> float:
    newest = 0.0
    for pattern in ("cmd/**/*.go", "internal/**/*.go", "go.mod", "go.sum"):
        for path in ROOT.glob(pattern):
            newest = max(newest, path.stat().st_mtime)
    return newest


def ensure_binary(settings: Settings, rebuild: bool = False) -> Path:
    binary = settings.resolve_path(settings.capture.binary)
    if binary.exists() and not rebuild and binary.stat().st_mtime >= _newest_source():
        return binary
    go = shutil.which("go")
    if not go:
        raise RuntimeError(f"{binary} does not exist and go is not installed")
    binary.parent.mkdir(parents=True, exist_ok=True)
    _log(f"building {binary} …")
    subprocess.run([go, "build", "-o", str(binary), "./cmd/shop-sim"],
                   cwd=str(ROOT), check=True)
    return binary


def capture(settings: Settings, out_dir: Path, rebuild: bool = False) -> dict:
    binary = ensure_binary(settings, rebuild=rebuild)
    capture_dir = out_dir / "capture"
    args = [
        str(binary), "load",
        "--capture", str(capture_dir),
        "--window", settings.capture.window,
        "--variant", settings.capture.variant,
        "--seed", str(settings.capture.seed),
        "--profile", settings.capture.profile,
    ]
    if settings.capture.sim_tags:
        args.append("--simtags")
    args += list(settings.capture.extra_args)
    _log(f"capturing: {' '.join(args)}")
    started = time.time()
    proc = subprocess.run(args, cwd=str(ROOT), capture_output=True, text=True)
    (out_dir / "capture.log").write_text(proc.stdout + proc.stderr)
    if proc.returncode != 0:
        raise RuntimeError(f"capture failed ({proc.returncode}); see {out_dir / 'capture.log'}")
    _log(proc.stdout.strip().splitlines()[-1] if proc.stdout.strip() else "captured")
    return {"command": args[1:], "capture_dir": str(capture_dir),
            "seconds": round(time.time() - started, 2)}


def _repro(settings: Settings) -> str:
    return (f"make eval-capture EVAL_VARIANT={settings.capture.variant} "
            f"EVAL_WINDOW={settings.capture.window}\n"
            f"make eval         EVAL_VARIANT={settings.capture.variant} "
            f"EVAL_WINDOW={settings.capture.window}")


def run(settings: Settings, *, run_id: str | None = None, rebuild: bool = False,
        skip_agent: bool = False, skip_judge: bool = False) -> RunResult:
    run_id = run_id or datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ") + \
        f"-{settings.capture.variant}"
    out_dir = settings.resolve_path(settings.out_dir) / run_id
    out_dir.mkdir(parents=True, exist_ok=True)
    _log(f"run {run_id} -> {out_dir}")

    cap = capture(settings, out_dir, rebuild=rebuild)

    _log("loading warehouse …")
    db_path = out_dir / "warehouse.db"
    wh = build_warehouse(Path(cap["capture_dir"]), db_path, progress=_log)
    _log(f"warehouse: {wh.conn.execute('SELECT COUNT(*) FROM logs').fetchone()[0]} logs, "
         f"{wh.conn.execute('SELECT COUNT(*) FROM spans').fetchone()[0]} spans")

    view = WarehouseView(wh, Limits(
        max_series=settings.tools.max_series,
        max_points_per_series=settings.tools.max_points_per_series,
        max_log_lines=settings.tools.max_log_lines,
        max_spans=settings.tools.max_spans,
        max_trace_spans=settings.tools.max_trace_spans,
    ))
    clock = StoryClock.from_meta(wh.meta, wh.start_ns, wh.end_ns)
    info = view.info()

    _log("running oracle …")
    checks = oracle.run(view)
    failed = sum(1 for c in checks if c.failed)
    _log(f"oracle: {len(checks)} checks, {failed} failures/warnings")
    report.write_oracle_json(out_dir / "oracle.json", checks, clock)

    known = F.KnownIssues.load(ROOT / "eval" / "oracle" / "known_issues.yaml")
    repro = _repro(settings)
    found = F.from_oracle(checks, known, repro)

    brief_path = settings.resolve_path(settings.brief)
    brief = brief_path.read_text(encoding="utf-8")
    usage: dict = {}
    diagnosis: dict = {}
    judge_payload: dict = {}
    agent_status = "skipped"
    transcript_path = None

    judge_errors: list[str] = []
    if not skip_agent and settings.llm.configured:
        _log(f"investigator: {settings.llm.model} at {settings.llm.base_url}")
        client = ChatClient(
            base_url=settings.llm.base_url, model=settings.llm.model,
            api_key=settings.llm.api_key, temperature=settings.llm.temperature,
            max_output_tokens=settings.budgets.max_output_tokens,
            timeout_s=settings.llm.timeout_s, supports_tools=settings.llm.supports_tools,
            label="investigator",
        )
        toolbox = Toolbox(view, view.limits,
                          max_result_chars=settings.budgets.max_tool_result_chars)
        investigation = agent.Investigator(
            client=client, toolbox=toolbox, brief=brief,
            budgets=agent.Budgets(
                max_wall_seconds=settings.budgets.max_wall_seconds,
                max_total_tokens=settings.budgets.max_total_tokens,
                max_tool_calls=settings.budgets.max_tool_calls,
                max_steps=settings.budgets.max_steps,
                answer_reserve=settings.budgets.answer_reserve,
                max_answer_attempts=settings.budgets.max_answer_attempts,
                answer_max_output_tokens=settings.budgets.answer_max_output_tokens,
                answer_tool_result_chars=settings.budgets.answer_tool_result_chars,
            ),
        ).run()
        agent_status = investigation.stop_reason
        transcript_path = out_dir / "transcript.json"
        transcript_path.write_text(json.dumps(investigation.to_json(), indent=2),
                                   encoding="utf-8")
        usage = investigation.to_json()
        diagnosis = investigation.final.get("diagnosis") or {}
        found += F.from_agent(investigation.final, known)
        _log(f"investigator finished: {investigation.stop_reason}, "
             f"{investigation.tool_calls} tool calls, "
             f"{investigation.usage.total} tokens")

        if not skip_judge and settings.judge.enabled:
            resolved = settings.judge.resolved(settings.llm)
            if resolved.configured:
                _log(f"judge: {resolved.model}")
                jclient = ChatClient(
                    base_url=resolved.base_url, model=resolved.model,
                    api_key=resolved.api_key, temperature=resolved.temperature,
                    max_output_tokens=resolved.max_output_tokens,
                    timeout_s=resolved.timeout_s, supports_tools=False,
                    label="judge",
                )
                verdict = judge.run(client=jclient, brief=brief,
                                    investigator=investigation.final, checks=checks,
                                    known=known, capture_meta=wh.meta)
                judge_payload = verdict.payload
                (out_dir / "judge.json").write_text(
                    json.dumps(verdict.to_json(), indent=2), encoding="utf-8")
                if verdict.errors:
                    judge_errors = list(verdict.errors)
                    _log("judge errors: " + "; ".join(verdict.errors))
    elif skip_agent:
        agent_status = "disabled"
    else:
        _log("investigator skipped: no LLM configured "
             "(set llm.base_url/llm.model in eval/config.yaml or LLM_BASE_URL/LLM_MODEL)")

    # Verdicts first, then merge: the judge scores the investigator's raw
    # findings, so two copies of one defect can arrive with opposite verdicts.
    # Merging afterwards is the only order in which both verdicts are still
    # visible to the step that has to pick one.
    if judge_payload:
        found = F.apply_verdicts(found, judge_payload, known)
    else:
        found = F.mark_unreviewed(found)
    merged = F.merge(found)

    meta = {
        "variant": (wh.meta.get("run.json") or {}).get("variant"),
        "axes": (wh.meta.get("run.json") or {}).get("axes"),
        "window": (wh.meta.get("run.json") or {}).get("window"),
        "seed": (wh.meta.get("run.json") or {}).get("seed"),
        "data_start": info.get("data_start"),
        "data_end": info.get("data_end"),
        "counts": info.get("counts"),
        "settings": {
            "window": settings.capture.window,
            "profile": settings.capture.profile,
            "sim_tags": settings.capture.sim_tags,
            "brief": str(brief_path.relative_to(ROOT)) if brief_path.is_relative_to(ROOT) else str(brief_path),
            "llm": {
                "base_url": settings.llm.base_url,
                "model": settings.llm.model,
                "temperature": settings.llm.temperature,
                "configured": settings.llm.configured,
                "supports_tools": settings.llm.supports_tools,
            },
            "judge": {
                "enabled": settings.judge.enabled,
                "model": settings.judge.model or settings.llm.model,
            },
            "budgets": {
                "max_wall_seconds": settings.budgets.max_wall_seconds,
                "max_total_tokens": settings.budgets.max_total_tokens,
                "max_tool_calls": settings.budgets.max_tool_calls,
                "max_steps": settings.budgets.max_steps,
                "answer_reserve": settings.budgets.answer_reserve,
                "max_answer_attempts": settings.budgets.max_answer_attempts,
                "max_tool_result_chars": settings.budgets.max_tool_result_chars,
            },
        },
        "capture": cap,
        "agent_status": agent_status,
        "judge_errors": judge_errors,
        "oracle": {"checks": len(checks), "failed": failed},
    }
    (out_dir / "run.json").write_text(json.dumps(meta, indent=2, default=str), encoding="utf-8")

    report.write_findings(out_dir / "findings.yaml", merged, meta=meta)
    report.write_report(out_dir / "report.md", run_id=run_id, meta=meta, findings=merged,
                        diagnosis=diagnosis, judge_payload=judge_payload, checks=checks,
                        usage=usage, transcript_path=transcript_path, repro=repro)

    if not settings.keep_warehouse:
        db_path.unlink(missing_ok=True)

    summary = {
        "run_id": run_id,
        "out_dir": str(out_dir),
        "agent_status": agent_status,
        "open_findings": sum(1 for f in merged if f.status == "open"),
        "known_findings": sum(1 for f in merged if f.status == "known"),
        "severity": report.severity_counts(merged),
        "oracle": meta["oracle"],
    }
    return RunResult(run_id=run_id, out_dir=out_dir, findings=merged, checks=checks,
                     summary=summary)


def main(settings: Settings, **kwargs) -> int:
    try:
        result = run(settings, **kwargs)
    except (RuntimeError, LLMError) as exc:
        print(f"eval: {exc}", file=sys.stderr)
        return 1
    print(json.dumps(result.summary, indent=2))
    return 0
