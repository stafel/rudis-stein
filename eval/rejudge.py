#!/usr/bin/env python3
"""Re-run the judge for a finished run.

    ./eval/rejudge.py eval/reports/<run-id>          # rewrite findings + report
    ./eval/rejudge.py eval/reports/<run-id> --dry-run

The judge is the last and cheapest stage, and it is also the one most exposed to
the network: a provider that answers 503 once leaves a run with no verdict and
nine `unreviewed` findings, even though the capture, the oracle and the whole
investigation are already on disk. Re-running the investigation to get a verdict
costs a full budget; re-running only the judge costs one call.

Everything this needs is in the run directory: `oracle.json` (the checks),
`transcript.json` (the answer), `capture/run.json` (the axes the judge is told)
and the brief named in `findings.yaml`.
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from lib import config, findings as F, judge, report  # noqa: E402
from lib.llm import ChatClient  # noqa: E402
from lib.oracle import Check  # noqa: E402


def _checks(path: Path) -> list[Check]:
    raw = json.loads(path.read_text(encoding="utf-8"))
    return [Check(**{k: c.get(k, "") for k in
                     ("id", "title", "category", "severity", "status", "detail",
                      "expected", "actual", "evidence", "defect")})
            for c in raw.get("checks") or []]


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("run", help="the run directory to re-judge")
    parser.add_argument("--config", help="config file (default: eval/config.yaml)")
    parser.add_argument("--dry-run", action="store_true",
                        help="print the verdict instead of writing it")
    args = parser.parse_args(argv)

    run_dir = Path(args.run).resolve()
    for name in ("oracle.json", "transcript.json", "findings.yaml"):
        if not (run_dir / name).exists():
            print(f"rejudge: {run_dir / name} is missing", file=sys.stderr)
            return 2

    settings = config.load(args.config)
    resolved = settings.judge.resolved(settings.llm)
    if not resolved.configured:
        print("rejudge: no judge endpoint configured", file=sys.stderr)
        return 2

    previous = report.load_findings(run_dir / "findings.yaml")
    meta = previous["run"]
    brief_path = settings.resolve_path(meta.get("settings", {}).get("brief")
                                       or "eval/briefs/leak-to-field.md")
    brief = brief_path.read_text(encoding="utf-8")
    if not brief_path.exists():
        print(f"rejudge: brief {brief_path} is missing", file=sys.stderr)
        return 2

    checks = _checks(run_dir / "oracle.json")
    transcript = json.loads((run_dir / "transcript.json").read_text(encoding="utf-8"))
    final = transcript["final"]
    capture_meta = {"run.json": json.loads(
        (run_dir / "capture" / "run.json").read_text(encoding="utf-8"))}

    known = F.KnownIssues.load(Path(__file__).resolve().parent / "oracle" / "known_issues.yaml")
    client = ChatClient(base_url=resolved.base_url, model=resolved.model,
                        api_key=resolved.api_key, temperature=resolved.temperature,
                        max_output_tokens=resolved.max_output_tokens,
                        timeout_s=resolved.timeout_s, supports_tools=False, label="judge")
    verdict = judge.run(client=client, brief=brief, investigator=final, checks=checks,
                        known=known, capture_meta=capture_meta)
    if not verdict.payload.get("scores"):
        print("rejudge: no verdict; " + "; ".join(verdict.errors or ["unknown error"]),
              file=sys.stderr)
        (run_dir / "judge.json").write_text(json.dumps(verdict.to_json(), indent=2),
                                            encoding="utf-8")
        return 1

    found = F.from_oracle(checks, known, "")
    found += F.from_agent(final, known)
    merged = F.merge(F.apply_verdicts(found, verdict.payload, known))

    if args.dry_run:
        print(json.dumps(verdict.payload.get("scores"), indent=2))
        for f in merged:
            print(f"{f.status:13} {f.title[:90]}")
        return 0

    meta.pop("judge_errors", None)
    meta.setdefault("settings", {})["judge"] = {"enabled": True, "model": resolved.model}
    (run_dir / "judge.json").write_text(json.dumps(verdict.to_json(), indent=2),
                                        encoding="utf-8")
    report.write_findings(run_dir / "findings.yaml", merged, meta=meta)
    report.write_report(run_dir / "report.md", run_id=run_dir.name, meta=meta,
                        findings=merged, diagnosis=final.get("diagnosis") or {},
                        judge_payload=verdict.payload, checks=checks,
                        usage=transcript, transcript_path=run_dir / "transcript.json",
                        repro=f"make eval EVAL_VARIANT={meta.get('variant')}")
    print(f"rejudged {run_dir.name}: "
          f"{sum(1 for f in merged if f.status == 'open')} open, "
          f"{sum(1 for f in merged if f.status == 'unreviewed')} unreviewed")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
