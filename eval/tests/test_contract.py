"""Guard rails between the documentation, the oracle and the Go model.

The oracle's expectations are a hand-written transcription of the documentation.
That is only useful if the transcription does not drift silently, so these tests
cross-check it against the Go source and against the answer key. They run without
a capture and without a model, which makes them cheap enough for every commit.
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

import pytest
import yaml

ROOT = Path(__file__).resolve().parent.parent.parent
sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from lib import expectations as exp


def _go_metrics() -> set[str]:
    text = (ROOT / "internal" / "model" / "metrics.go").read_text()
    return set(re.findall(r'Name:\s*"([a-z0-9_.]+)"', text))


def _go_services() -> set[str]:
    """Every service constant the model declares.

    They now live in two files: the shop and mail vocabulary in ``metrics.go`` and
    the cluster identity in ``kubernetes.go`` (kube-state-metrics is a scrape
    target of its own, exactly like the postfix exporter on mail01).
    """
    text = "".join((ROOT / "internal" / "model" / name).read_text()
                   for name in ("metrics.go", "kubernetes.go"))
    return set(re.findall(r'Service\w+\s*=\s*"([a-z0-9-]+)"', text))


def test_every_documented_metric_is_declared_in_the_go_model():
    documented = set(exp.DOCUMENTED_METRICS)
    declared = _go_metrics()
    assert documented <= declared, f"documented but not declared: {documented - declared}"


def test_every_declared_metric_is_documented():
    """Every family is either part of the contract or an opt-in red herring."""
    documented = set(exp.DOCUMENTED_METRICS)
    opt_in = set(exp.OPT_IN_METRICS)
    declared = _go_metrics()
    assert declared <= documented | opt_in, f"declared but undocumented: {declared - documented - opt_in}"


def test_variant_absent_entries_are_real_contract_entries():
    """A typo in the absent lists would silently stop a check from demanding anything.

    The variant tables exist to relax the contract for a capture that does not
    contain a fault. If a name does not match the documented list exactly, the
    entry is dead and the check quietly keeps failing on the control variant.
    """
    pairs = (
        (exp.VARIANT_ABSENT_LOG_MARKERS, exp.DOCUMENTED_LOG_MARKERS),
        (exp.VARIANT_ABSENT_METRICS, exp.DOCUMENTED_METRICS),
        (exp.VARIANT_ABSENT_SPANS, exp.DOCUMENTED_SPANS),
    )
    for absent, documented in pairs:
        for axis, items in absent.items():
            assert "=" in axis, f"{axis!r} is not an axis=value condition"
            for item in items:
                assert item in documented, f"{item!r} is not in the documented contract"


def test_opt_in_metrics_are_declared_and_not_demanded():
    """A red herring must exist in the model but must never be required by the oracle.

    The oracle checks that every documented family is present, so promoting one of
    these into the documented contract would turn 'off by default' into a
    permanent failure.
    """
    declared = _go_metrics()
    opt_in = set(exp.OPT_IN_METRICS)
    assert opt_in <= declared, f"opt-in but not declared: {opt_in - declared}"
    assert not (opt_in & set(exp.DOCUMENTED_METRICS)), "a red herring is in the documented contract"


def test_service_list_matches_the_go_model():
    assert set(exp.SERVICES) == _go_services()


def test_untraced_services_are_a_subset_of_the_cast():
    assert set(exp.UNTRACED_SERVICES) <= set(exp.SERVICES)


def test_known_issues_are_well_formed():
    raw = yaml.safe_load((ROOT / "eval" / "oracle" / "known_issues.yaml").read_text())
    issues = raw["issues"]
    ids = [i["id"] for i in issues]
    assert len(ids) == len(set(ids)), "duplicate known-issue ids"
    for issue in issues:
        assert issue["title"].strip()
        assert issue["category"] in {"wrong_data", "missing_data", "contradiction",
                                     "misleading", "unrealistic", "naming", "semconv",
                                     "other"}
        assert issue["severity"] in {"critical", "high", "medium", "low"}
        assert isinstance(issue.get("aliases", []), list)
        assert issue.get("status", "open") in {"open", "fixed"}


def test_fixed_issues_no_longer_suppress_findings():
    """A closed defect is a record; a new report of it is a regression."""
    from lib.findings import KnownIssues

    known = KnownIssues.load(ROOT / "eval" / "oracle" / "known_issues.yaml")
    raw = yaml.safe_load((ROOT / "eval" / "oracle" / "known_issues.yaml").read_text())
    fixed = {i["id"] for i in raw["issues"] if i.get("status") == "fixed"}
    loaded = {i["id"] for i in known.entries}
    assert fixed & loaded == set(), f"fixed issues still suppress findings: {fixed & loaded}"
    # An empty open list is the goal, not a mistake: it means every known defect
    # has been closed. What must never happen is a *fixed* entry still matching.
    for entry in known.entries:
        assert entry.get("status", "open") == "open"
    assert fixed, "no issue is marked fixed, so this test proves nothing"


def test_answer_key_mentions_the_numbers_the_oracle_checks():
    key = (ROOT / "eval" / "oracle" / "answer_key.md").read_text().lower()
    for value in ("12 400", "6 700", "20 gib", "60 story-minutes", "restart relief"):
        assert value in key, f"the answer key no longer states {value!r}"


def test_brief_does_not_leak_the_diagnosis():
    brief = (ROOT / "eval" / "briefs" / "leak-to-field.md").read_text().lower()
    for forbidden in ("spool", "retry_on_550", "to_field", "delete from", "3.1 mb",
                      "12 400", "12400", "550 5.7.1", "enospc"):
        assert forbidden not in brief, f"the brief leaks {forbidden!r}"


def test_prompts_exist_and_are_non_trivial():
    for name in ("investigator_system.md", "investigator_json_protocol.md",
                 "final_answer_nudge.md", "judge_system.md"):
        text = (ROOT / "eval" / "prompts" / name).read_text()
        assert len(text) > 200, f"{name} looks empty"


def test_config_example_parses_and_has_the_settings_users_must_fill_in():
    cfg = yaml.safe_load((ROOT / "eval" / "config.example.yaml").read_text())
    assert "base_url" in cfg["llm"] and "model" in cfg["llm"]
    for key in ("max_wall_seconds", "max_total_tokens", "max_tool_calls"):
        assert key in cfg["budgets"]
    assert cfg["capture"]["sim_tags"] is False
    assert cfg["capture"]["window"] == "45m"
