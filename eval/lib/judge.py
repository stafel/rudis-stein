"""The judge: a second opinion on the investigation and on the dataset.

The judge never sees the raw telemetry. It sees the brief, the investigator's
answer, the oracle's deterministic findings and the list of already-known
defects. That division is deliberate:

* the oracle is unbiased but literal,
* the investigator is biased by what it happened to query,
* the judge reconciles the two and decides which findings are real.
"""

from __future__ import annotations

import json
from dataclasses import dataclass, field
from pathlib import Path

from . import prompts
from .agent import extract_json
from .findings import KnownIssues
from .llm import ChatClient, LLMError, Usage

ANSWER_KEY = Path(__file__).resolve().parent.parent / "oracle" / "answer_key.md"


@dataclass
class JudgeResult:
    payload: dict = field(default_factory=dict)
    usage: Usage = field(default_factory=Usage)
    errors: list[str] = field(default_factory=list)
    raw: str = ""

    def to_json(self) -> dict:
        return {"payload": self.payload, "usage": self.usage.to_json(),
                "errors": self.errors}


def oracle_digest(checks: list) -> str:
    lines = ["Deterministic oracle results (verified against the raw capture):", ""]
    failed = [c for c in checks if c.failed]
    lines.append(f"{len(checks)} checks, {len(failed)} failures/warnings.")
    lines.append("")
    for check in failed:
        lines.append(f"- [{check.id}] {check.status.upper()} {check.title}")
        if check.expected:
            lines.append(f"  expected: {check.expected}")
        if check.actual or check.detail:
            lines.append(f"  actual: {check.actual or check.detail}")
        for ev in check.evidence[:3]:
            if ev.get("query"):
                lines.append(f"  query: {ev['query']}")
    passed = [c for c in checks if not c.failed]
    if passed:
        lines.append("")
        lines.append("Checks that passed (do not report these as defects): "
                     + ", ".join(c.id for c in passed))
    return "\n".join(lines)


def known_digest(known: KnownIssues) -> str:
    if not known.entries:
        return "No known issues recorded."
    lines = ["Known issues (already documented; not news, not to be re-filed):"]
    for entry in known.entries:
        lines.append(f"- {entry['id']}: {entry['title']} ({entry.get('category')}, "
                     f"{entry.get('severity')})")
    return "\n".join(lines)


def build_messages(*, brief: str, investigator: dict, checks: list,
                   known: KnownIssues, capture_meta: dict) -> list[dict]:
    system = prompts.load("judge_system.md")
    answer_key = ANSWER_KEY.read_text(encoding="utf-8") if ANSWER_KEY.exists() else ""
    run = capture_meta.get("run.json", {})
    context = {
        "capture": {
            "variant": run.get("variant"),
            "axes": run.get("axes"),
            "window": run.get("window"),
            "mode": run.get("mode"),
            "story_active": run.get("story_active"),
        },
        "answer_key": answer_key,
        "oracle": oracle_digest(checks),
        "known_issues": known_digest(known),
    }
    body = [
        "## Incident brief\n", brief.strip(),
        "\n## Investigator's final answer\n", json.dumps(investigator, indent=2)[:40000],
        "\n## Ground truth for this dataset\n", json.dumps(context["capture"], indent=2),
        "\n## Deterministic oracle report\n", context["oracle"],
        "\n## Known issues\n", context["known_issues"],
        "\n## Facilitator answer key\n", context["answer_key"].strip() or "(none)",
        "\nReturn the JSON verdict object now.",
    ]
    return [
        {"role": "system", "content": system},
        {"role": "user", "content": "\n".join(body)},
    ]


def _excerpt(investigator: dict, limit: int = 12000) -> dict:
    """A shorter version of the answer, for the retry after a timeout."""
    text = json.dumps(investigator, indent=2)
    if len(text) <= limit:
        return investigator
    out = {}
    for key in ("summary", "root_causes", "detection_gap", "telemetry_findings"):
        if key in investigator:
            out[key] = investigator[key]
    if not out:
        return {"excerpt": text[:limit]}
    out["note"] = "excerpted after the first verdict attempt timed out"
    return out


def run(*, client: ChatClient, brief: str, investigator: dict, checks: list,
        known: KnownIssues, capture_meta: dict, expect_json: bool = True) -> JudgeResult:
    result = JudgeResult()
    messages = build_messages(brief=brief, investigator=investigator, checks=checks,
                              known=known, capture_meta=capture_meta)
    try:
        reply = client.chat(messages, tools=None,
                            response_format={"type": "json_object"} if expect_json else None)
    except LLMError as exc:
        # A slow verdict must not cost a whole investigation. The first attempt
        # carries the investigator's full answer; if it times out, the retry
        # sends an excerpt and asks for a shorter object. A judge that returns
        # nothing leaves every finding unclassified, which is the expensive
        # failure - the run still had to pay for the investigation.
        result.errors.append(str(exc))
        trimmed = build_messages(brief=brief, investigator=_excerpt(investigator),
                                 checks=checks, known=known, capture_meta=capture_meta)
        trimmed.append({"role": "user",
                        "content": "Answer with a compact version of the verdict: at most eight "
                                   "findings, one sentence each."})
        try:
            reply = client.chat(trimmed, tools=None,
                                response_format={"type": "json_object"} if expect_json else None)
        except LLMError as again:
            result.errors.append(f"retry: {again}")
            return result
    result.raw = reply.content
    payload = extract_json(reply.content)
    if payload is None:
        # One retry with an explicit instruction; some endpoints drop JSON mode.
        try:
            reply = client.chat(messages + [
                {"role": "user", "content": "Reply with the JSON verdict object only."}],
                response_format={"type": "json_object"})
        except LLMError as exc:
            result.errors.append(str(exc))
            return result
        result.raw = reply.content
        payload = extract_json(reply.content)
    if payload is None:
        result.errors.append("judge did not return a JSON object")
        payload = {}
    result.payload = payload
    result.usage = client.usage
    return result
