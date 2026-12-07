"""End-to-end wiring, with the network replaced by scripted clients.

This is the test that would have caught a renamed stage or a missing field in the
report: it drives `runner.run` exactly as the CLI does, but captures nothing and
talks to no model.
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from lib import runner
from lib.config import Settings
from lib.llm import Reply, Usage


class ScriptedClient:
    """Returns a scripted sequence per label (investigator vs judge)."""

    scripts: dict[str, list[Reply]] = {}
    instances: list["ScriptedClient"] = []

    def __init__(self, *, label="llm", **kwargs):
        self.label = label
        self.use_tools = True
        self.usage = Usage()
        ScriptedClient.instances.append(self)

    def chat(self, messages, tools=None, response_format=None):
        script = ScriptedClient.scripts.get(self.label) or []
        if not script:
            raise AssertionError(f"no scripted reply left for {self.label}")
        reply = script.pop(0)
        self.usage.add(reply.usage)
        return reply


def tool_reply(name: str, args: dict) -> Reply:
    return Reply(content="", tool_calls=[{"id": "c1", "name": name,
                                         "arguments": json.dumps(args)}],
                 usage=Usage(prompt_tokens=10, completion_tokens=5, calls=1))


def final_reply(payload: dict) -> Reply:
    return Reply(content=json.dumps(payload),
                 usage=Usage(prompt_tokens=10, completion_tokens=5, calls=1))


@pytest.fixture()
def settings(tmp_path: Path, sample_capture: Path, monkeypatch):
    def fake_capture(settings, out_dir, rebuild=False):
        target = out_dir / "capture"
        target.parent.mkdir(parents=True, exist_ok=True)
        if not target.exists():
            target.symlink_to(sample_capture)
        return {"command": ["load"], "capture_dir": str(target), "seconds": 0.0}

    monkeypatch.setattr(runner, "capture", fake_capture)
    monkeypatch.setattr(runner, "ChatClient", ScriptedClient)

    ScriptedClient.instances = []
    ScriptedClient.scripts = {
        "investigator": [
            tool_reply("describe_dataset", {}),
            final_reply({
                "diagnosis": {
                    "summary": "The spool fills and mail stops.",
                    "root_causes": [{"cause": "retry on 550", "confidence": "high",
                                     "evidence": ["{service_name=\"mail01\"}"]}],
                    "timeline": [],
                    "impact": "mail", "detection_gap": "an hour",
                    "what_would_have_helped": [], "unanswered_questions": [],
                },
                "telemetry_review": {
                    "findings": [{
                        "title": "A previously unknown defect in the deferred gauge",
                        "category": "contradiction", "severity": "high",
                        "evidence": [{"query": "postfix.qmgr.messages_deferred",
                                      "observation": "it disagrees"}],
                        "expected": "one population", "actual": "two",
                        "why_it_matters": "the ratio is meaningless",
                        "confidence": "high",
                    }],
                },
            }),
        ],
        "judge": [
            final_reply({
                "scores": {"timeline": 3, "root_cause": 4},
                "diagnosis_verdict": {"correct": ["spool"], "missing": [], "wrong": []},
                "finding_verdicts": [{
                    "title": "A previously unknown defect in the deferred gauge",
                    "verdict": "valid_bug", "approved_severity": "medium",
                    "reason": "confirmed", "known_issue": None,
                }],
                "new_findings": [],
                "summary": "Solid investigation, one new defect.",
            }),
        ],
    }

    out = tmp_path / "reports"
    settings = Settings()
    settings.out_dir = str(out)
    settings.llm.base_url = "http://fake.invalid/v1"
    settings.llm.model = "fake-model"
    settings.brief = str(Path(__file__).resolve().parent.parent / "briefs" / "leak-to-field.md")
    settings.capture.profile = "small"
    return settings


def test_full_run_writes_reports_and_merges_verdicts(settings):
    result = runner.run(settings, run_id="integration")

    assert result.out_dir.exists()
    for name in ("report.md", "findings.yaml", "oracle.json", "transcript.json",
                 "judge.json", "run.json"):
        assert (result.out_dir / name).exists(), name

    # Oracle findings are all known, the investigator's new one stays open.
    statuses = {f.title: f.status for f in result.findings}
    assert "A previously unknown defect in the deferred gauge" in statuses
    assert statuses["A previously unknown defect in the deferred gauge"] == "open"

    yaml_text = (result.out_dir / "findings.yaml").read_text()
    assert "A previously unknown defect in the deferred gauge" in yaml_text
    assert "known_issue" in yaml_text

    report = (result.out_dir / "report.md").read_text()
    assert "Scores (judge)" in report
    assert "The spool fills" in report
    assert "| timeline | 3/5 |" in report
    # The usage row reads the nested usage object, not the flat envelope.
    assert "2 calls, 30 tokens" in report
    assert "| Stop reason | `final` |" in report

    meta = json.loads((result.out_dir / "run.json").read_text())
    assert meta["agent_status"] == "final"
    assert meta["settings"]["llm"]["model"] == "fake-model"
    # No secret is ever written to the output.
    assert "api_key" not in json.dumps(meta)


def test_run_skips_the_agent_without_a_configured_endpoint(settings, monkeypatch):
    settings.llm.base_url = ""
    settings.llm.model = ""
    result = runner.run(settings, run_id="oracle-only")
    assert result.summary["agent_status"] == "skipped"
    assert (result.out_dir / "report.md").exists()
    assert not (result.out_dir / "transcript.json").exists()
