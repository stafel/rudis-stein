from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from lib import findings as F
from lib import oracle
from lib.llm import Usage
from lib.tools import ToolError, Toolbox, schema
from lib.warehouse import WarehouseView

ROOT = Path(__file__).resolve().parent.parent.parent


# ---------------------------------------------------------------- findings
def test_similarity_matches_reworded_titles():
    a = "The relay promises a retry it never attempts"
    b = "relay logs will retry but never retries the message"
    assert F.similarity(a, b) > 0.2
    assert F.similarity("disk full", "spool exhausted") < 0.2


def test_known_issue_matching_links_an_alias():
    # Built here rather than read from the file: which issues are open changes as
    # they get fixed, and a test of the matcher must not depend on that.
    known = F.KnownIssues([{
        "id": "KI-TEST", "status": "open", "title": "Resource realism is thin",
        "category": "semconv", "severity": "medium",
        "aliases": ["There is no telemetry.sdk resource attribute"],
    }])
    match = known.match("There is no telemetry.sdk resource attribute")
    assert match is not None
    assert match["id"] == "KI-TEST"


def test_fixed_issues_do_not_suppress_a_regression():
    """A closed defect stays in the file as a record; reporting it again is news."""
    known = F.KnownIssues.load(ROOT / "eval" / "oracle" / "known_issues.yaml")
    assert known.match("The relay logs will retry for a 452 but never records a "
                       "later attempt") is None


def test_merge_collapses_duplicates_and_keeps_sources():
    a = F.Finding(id="", title="Rejection lines drop the recipient address",
                  category="wrong_data", severity="high", sources=["oracle"])
    b = F.Finding(id="", title="The 550 line drops the recipient address",
                  category="wrong_data", severity="critical", sources=["investigator"])
    merged = F.merge([a, b])
    assert len(merged) == 1
    assert merged[0].sources == ["investigator", "oracle"]
    assert merged[0].severity == "critical"
    assert merged[0].id == "F-001"


def test_verdicts_mark_findings_known_and_rejected():
    known = F.KnownIssues.load(ROOT / "eval" / "oracle" / "known_issues.yaml")
    finding = F.Finding(id="", title="Campaign outcome counters overlap",
                        category="wrong_data", severity="high", sources=["oracle"])
    payload = {"finding_verdicts": [
        {"title": "Campaign outcome counters overlap", "verdict": "known",
         "known_issue": "KI-03", "approved_severity": "critical"},
    ]}
    out = F.apply_verdicts([finding], payload, known)
    assert out[0].status == "known"
    assert out[0].known_issue == "KI-03"
    assert out[0].severity == "critical"


def test_two_copies_of_one_defect_cannot_survive_with_opposite_verdicts():
    """The red-herring run reported the 550-retry item twice and got two verdicts.

    One copy was ruled `intentional`, the other stayed `open`, and both rows
    reached the report: two defects where there was one, one of them counted as
    work that the same run had already decided was not. Merging happens after the
    verdicts now, and the recorded decision wins over "nobody said anything".
    """
    long_form = F.Finding(
        id="", title=("postfix logs record remote 550 5.7.1 responses with "
                      "status=deferred, while smtp.delivery.result_total{outcome=\"bounced\"} "
                      "stays at rate 0 for the entire capture"),
        category="misleading", severity="medium", sources=["investigator"])
    short_form = F.Finding(id="", title="Remote 550 rejections logged as deferred; "
                                       "bounced counter never increments",
                           category="contradiction", severity="low", sources=["investigator"])
    payload = {"finding_verdicts": [
        {"title": long_form.title, "verdict": "valid_bug"},
        {"title": short_form.title, "verdict": "intentional"},
    ]}
    known = F.KnownIssues([])
    merged = F.merge(F.apply_verdicts([long_form, short_form], payload, known))
    assert len(merged) == 1, [f.title for f in merged]
    assert merged[0].status == "intentional"


def test_a_finding_the_judge_ignored_is_unreviewed_not_open():
    finding = F.Finding(id="", title="Something the judge did not mention",
                        category="other", severity="low", sources=["investigator"])
    out = F.apply_verdicts([finding], {"finding_verdicts": []}, F.KnownIssues([]))
    assert out[0].status == "unreviewed"


def test_known_issue_patterns_match_numeric_titles():
    known = F.KnownIssues([{
        "id": "KI-T", "status": "open", "title": "Compression artefacts",
        "category": "other", "severity": "low",
        "patterns": [r"compressed replay",
                     r"queue_age[_ ]?seconds .*(jump|leap|impossible)"],
    }])
    assert known.match("postfix.qmgr.queue_age_seconds jumps 14340→170460 between "
                       "22:30 and 22:31")["id"] == "KI-T"
    assert known.match("The dataset is a compressed replay; quiet periods are "
                       "collapsed")["id"] == "KI-T"
    assert known.match("The deferred queue never drains across the restart") is None


def test_the_550_retry_is_recorded_as_deliberate():
    """A heads-up for the evaluator: the retry loop is the incident, not a defect."""
    known = F.KnownIssues.load(ROOT / "eval" / "oracle" / "known_issues.yaml")
    match = known.match("Remote 550 rejections logged as deferred; bounced counter "
                        "never increments")
    assert match is not None
    assert match["id"] == "KI-28"
    assert "retry" in match["note"].lower()


def test_new_findings_from_the_judge_are_added():
    known = F.KnownIssues.load(ROOT / "eval" / "oracle" / "known_issues.yaml")
    payload = {"new_findings": [{
        "title": "A brand new defect nobody saw", "category": "other",
        "severity": "low", "evidence": [{"query": "x", "observation": "y"}],
    }]}
    out = F.apply_verdicts([], payload, known)
    assert len(out) == 1
    assert out[0].sources == ["judge"]
    assert out[0].status == "open"


# ------------------------------------------------------------------ oracle
def test_oracle_runs_and_is_stable(warehouse_view: WarehouseView):
    checks = oracle.run(warehouse_view)
    assert len(checks) > 20
    ids = [c.id for c in checks]
    assert len(ids) == len(set(ids))
    assert all(c.status in ("pass", "fail", "warn", "skip") for c in checks)
    again = oracle.run(warehouse_view)
    assert [c.id for c in again] == ids


def test_oracle_flags_duplicate_samples(warehouse_view: WarehouseView):
    # The fixture has no duplicates; add two samples with the same series and time.
    wh = warehouse_view.wh
    row = wh.conn.execute(
        "SELECT service,name,norm_name,unit,mtype,temporality,labels,start_ns,t_ns,value"
        " FROM metric_points LIMIT 1").fetchone()
    wh.conn.execute(
        "INSERT INTO metric_points (service,name,norm_name,unit,mtype,temporality,labels,"
        "start_ns,t_ns,value) VALUES (?,?,?,?,?,?,?,?,?,?)", row)
    wh.conn.commit()
    checks = {c.id: c for c in oracle.run(warehouse_view)}
    assert checks["O-no-duplicate-samples"].status == "fail"


def test_oracle_accepts_the_documented_campaign_trace(warehouse_view: WarehouseView):
    checks = {c.id: c for c in oracle.run(warehouse_view)}
    assert checks["O-campaign-trace"].status == "pass"


# ------------------------------------------------------------------- tools
def test_tool_schema_is_openai_shaped():
    for tool in schema():
        assert tool["type"] == "function"
        fn = tool["function"]
        assert fn["name"] and fn["description"]
        assert fn["parameters"]["type"] == "object"


def test_toolbox_rejects_unknown_tools(warehouse_view: WarehouseView):
    box = Toolbox(warehouse_view, warehouse_view.limits)
    with pytest.raises(ToolError) as exc:
        box.call("drop_database", {})
    assert "unknown tool" in str(exc.value)


def test_toolbox_rejects_bad_arguments(warehouse_view: WarehouseView):
    box = Toolbox(warehouse_view, warehouse_view.limits)
    with pytest.raises(ToolError) as exc:
        box.call("query_logs", {"query": "{service_name="})
    assert "query_logs" in str(exc.value)


def test_toolbox_truncates_long_results(warehouse_view: WarehouseView):
    box = Toolbox(warehouse_view, warehouse_view.limits, max_result_chars=120)
    out = box.call("describe_dataset", {})
    assert "TRUNCATED" in out


def test_toolbox_relative_time_anchors_on_data_end(warehouse_view: WarehouseView):
    box = Toolbox(warehouse_view, warehouse_view.limits)
    result = json.loads(box.call("query_logs", {"query": '{service_name=~".+"}',
                                                "start": "-120s", "limit": 5}))
    assert result["matched"] >= 1


# ---------------------------------------------------------------- capture
def test_capture_loader_reports_bounds(warehouse_view: WarehouseView):
    assert warehouse_view.wh.end_ns > warehouse_view.wh.start_ns
    assert warehouse_view.wh.meta["run.json"]["variant"] == "leak-to-field"


def test_judge_failure_does_not_turn_findings_into_confirmed_work():
    """A provider outage is not evidence of nine defects."""
    findings = [F.Finding(id="", title="A defect nobody classified",
                          category="other", severity="medium", sources=["investigator"])]
    out = F.mark_unreviewed(findings)
    assert out[0].status == "unreviewed"


# ------------------------------------------------------- variant awareness
def test_fault_shaped_checks_skip_on_the_control_variant(warehouse_view: WarehouseView):
    """The control capture must not be judged against an incident it does not have."""
    checks = oracle.run(warehouse_view)
    by_id = {c.id: c for c in checks}
    for check_id in ("O-550-present", "O-destructive-statement-is-visible",
                     "O-control-week-is-quiet"):
        assert check_id in by_id
    # The fixture capture is the default (incident) variant, so the control-week
    # check is the one that must stand down, and it must say why.
    assert by_id["O-control-week-is-quiet"].status == "skip"
    assert "not applicable" in by_id["O-control-week-is-quiet"].detail


def test_deferred_queue_must_show_transient_deferrals(warehouse_view):
    """A capture that deferred 148 messages cannot report an empty deferred queue.

    This is the control week's defect (KI-39): sender and delivery capacity were
    the same number, so a greylisted message appeared and disappeared inside one
    integration step and the deferred gauge read zero at every scrape. Nothing
    failed, because the old version of this check skipped as soon as one of the
    two series was empty - which is precisely the capture it existed to catch.
    The judge then overruled the investigator who reported it.
    """
    from lib import oracle

    view = warehouse_view
    checks = {c.id: c for c in oracle.run(view)}
    check = checks["O-deferred-matches-result"]
    # The fixture's gauge rises and its deferred population is large: this has to
    # be a real verdict, not a skip.
    assert check.status != "skip", check.detail


def test_deferred_gauge_flat_zero_with_transient_deferrals_fails(tmp_path):
    """The negative case, so the check above cannot pass by never running."""
    import sys
    from pathlib import Path as P

    from conftest import T0, metric, write_capture

    sys.path.insert(0, str(P(__file__).resolve().parent.parent))
    from lib import oracle
    from lib.capture import build
    from lib.warehouse import WarehouseView

    metrics = []
    # A control week: nothing is stuck, but 148 messages were greylisted.
    metrics += metric("postfix.qmgr.messages", "mail01", mtype="gauge",
                      unit="{message}", labels={"queue": "deferred"},
                      points=[(0, 0), (15, 0), (30, 0)])
    metrics += metric("smtp.delivery.result_total", "mail01", unit="{message}",
                      labels={"outcome": "deferred", "queue": "incoming"},
                      points=[(0, 0), (15, 90), (30, 148)])
    cap = write_capture(tmp_path / "capture", metrics, [], [])
    wh = build(cap, tmp_path / "warehouse.db")
    try:
        checks = {c.id: c for c in oracle.run(WarehouseView(wh))}
        check = checks["O-deferred-matches-result"]
        assert check.status == "fail", (check.status, check.detail)
        assert "never left zero" in check.detail
    finally:
        wh.close()


def test_enumerated_counter_must_be_present_from_the_first_scrape(tmp_path):
    """The DB error classes are a fixed enumeration, so they start at zero.

    This is the incident capture's defect (KI-40): `syntax` was emitted only once
    it had fired, so it appeared six story minutes into the outage already holding
    2 160 errors - a total no preceding scrape had accounted for, and a first
    point that `increase()` silently treats as a baseline.
    """
    import sys
    from pathlib import Path as P

    from conftest import metric, write_capture

    sys.path.insert(0, str(P(__file__).resolve().parent.parent))
    from lib import oracle
    from lib.capture import build
    from lib.warehouse import WarehouseView

    # Two healthy scrapes, then the class appears already holding 2 160.
    metrics = []
    metrics += metric("db.client.query.errors_total", "postgres", unit="{error}",
                      labels={"error.type": "timeout", "db.system": "postgresql"},
                      points=[(0, 0), (15, 1), (30, 2)])
    metrics += metric("db.client.query.errors_total", "postgres", unit="{error}",
                      labels={"error.type": "syntax", "db.system": "postgresql"},
                      points=[(30, 2160)])
    cap = write_capture(tmp_path / "capture", metrics, [], [])
    wh = build(cap, tmp_path / "warehouse.db")
    try:
        checks = {c.id: c for c in oracle.run(WarehouseView(wh))}
        check = checks["O-counter-appears-with-history"]
        assert check.status == "fail", (check.status, check.detail)
        assert "syntax" in check.actual
    finally:
        wh.close()


def test_frozen_filesystem_is_not_a_measurement(tmp_path):
    """A gauge pinned to one value for the whole capture is a formula.

    The incident capture's defect (KI-41): `/var/log` sat at exactly 4 GiB across
    180 samples while mail01 wrote 45 000 log lines, so nothing about that disk
    could be reasoned about - the same tell the descriptor count had in KI-26.
    """
    import sys
    from pathlib import Path as P

    from conftest import metric, write_capture

    sys.path.insert(0, str(P(__file__).resolve().parent.parent))
    from lib import oracle
    from lib.capture import build
    from lib.warehouse import WarehouseView

    metrics = []
    for name, unit in (("node_filesystem_avail_bytes", "By"),
                       ("node_filesystem_size_bytes", "By"),
                       ("node_filesystem_free_bytes", "By"),
                       ("node_filesystem_files", "{inode}"),
                       ("node_filesystem_files_free", "{inode}")):
        metrics += metric(name, "mail01", mtype="gauge", unit=unit,
                          labels={"mountpoint": "/var/log", "device": "/dev/vdc1",
                                  "fstype": "ext4"},
                          points=[(s, 4294967296) for s in range(0, 300, 15)])
    metrics += metric("node_cpu_seconds_total", "mail01", unit="s",
                      labels={"cpu": "0", "mode": "user"},
                      points=[(0, 0), (15, 10), (30, 20)])
    cap = write_capture(tmp_path / "capture", metrics, [], [])
    wh = build(cap, tmp_path / "warehouse.db")
    try:
        checks = {c.id: c for c in oracle.run(WarehouseView(wh))}
        check = checks["O-node-exporter-shape"]
        assert check.status in ("warn", "fail"), (check.status, check.actual)
        assert "never change" in check.actual
    finally:
        wh.close()


def test_flat_judge_scores_are_not_lost():
    """A judge that answers with the axes flat still scored the run.

    Observed on a truncated answer: the payload carried all six axes at the top
    level, the report looked for `scores`, found nothing, printed no score table
    and left every finding `unreviewed` - a real verdict silently discarded.
    """
    from lib.judge import _normalise

    errors: list[str] = []
    out = _normalise({"timeline": 4, "root_cause": 5, "impact": 5, "detection_gap": 3,
                      "remediation": 2, "telemetry_critique": 2,
                      "verdicts": [{"index": 0, "verdict": "valid_gap"}]}, errors)
    assert out["scores"]["root_cause"] == 5
    assert out["finding_verdicts"] == [{"index": 0, "verdict": "valid_gap"}]
    assert "timeline" not in out
    assert errors, "the coercion should be visible in the run's errors"


def test_documented_judge_shape_is_untouched():
    from lib.judge import _normalise

    errors: list[str] = []
    payload = {"scores": {"timeline": 4}, "finding_verdicts": [{"index": 0}], "summary": "ok"}
    assert _normalise(payload, errors) == payload
    assert not errors


def _checks(tmp_path, metrics, logs=(), name="capture"):
    import sys
    from pathlib import Path as P

    from conftest import write_capture

    sys.path.insert(0, str(P(__file__).resolve().parent.parent))
    from lib import oracle
    from lib.capture import build
    from lib.warehouse import WarehouseView

    cap = write_capture(tmp_path / name, metrics, list(logs), [])
    wh = build(cap, tmp_path / f"{name}.db")
    try:
        return {c.id: c for c in oracle.run(WarehouseView(wh))}
    finally:
        wh.close()


def test_merged_providers_fail_the_class_check(tmp_path):
    """One aggregate delivery rate is the mistake the split exists to prevent.

    A student who alerts on "the remote rejection rate" cannot tell a hard block
    from a greylisting hold: the first is a reputation problem on Saturday, the
    second is normal SMTP flow control. Without the class dimension the data
    cannot teach the difference, so the check has to fail.
    """
    from conftest import metric

    metrics = metric("smtp.delivery.attempts_total", "mail01", unit="{attempt}",
                     labels={"code": "550"}, points=[(0, 0), (15, 90), (30, 180)])
    checks = _checks(tmp_path, metrics)
    assert checks["O-provider-classes-are-distinguishable"].status == "fail"


def test_tempfail_without_log_evidence_fails(tmp_path):
    """A 4xx counter with no line explaining it reads as 'we are blacklisted'."""
    from conftest import metric

    metrics = metric("smtp.delivery.provider_tempfail_total", "mail01", unit="{attempt}",
                     labels={"provider.class": "greylist"}, points=[(0, 0), (15, 40), (30, 90)])
    metrics += metric("smtp.delivery.provider_attempts_total", "mail01", unit="{attempt}",
                      labels={"provider.class": "greylist"}, points=[(0, 0), (15, 90), (30, 180)])
    checks = _checks(tmp_path, metrics)
    check = checks["O-tempfail-has-log-evidence"]
    assert check.status == "fail"
    assert "blacklisted" in check.detail


def test_unsplit_queue_fails_the_partition_check(tmp_path):
    """'The queue is 6 600' without a queue name cannot say whether it moves."""
    from conftest import metric

    # One unlabelled total and nothing else: exactly the shape that cannot say
    # whether the queue is stuck or moving.
    metrics = metric("postfix.qmgr.messages", "mail01", mtype="gauge", unit="{message}",
                     points=[(0, 0), (15, 3000), (30, 6600)])
    checks = _checks(tmp_path, metrics)
    check = checks["O-queue-split-partitions"]
    assert check.status == "fail"
    assert "stuck or moving" in check.detail


def test_unsplit_acceptance_stream_fails(tmp_path):
    """Merging submission and inbound hides which stream a policy change broke."""
    from conftest import metric

    metrics = metric("postfix.smtpd.messages_received_total", "mail01", unit="{message}",
                     points=[(0, 0), (15, 6000), (30, 12400)])
    checks = _checks(tmp_path, metrics)
    check = checks["O-acceptance-streams-are-split"]
    assert check.status == "fail"
    assert "starv" in check.detail


def test_single_tier_fails_the_golden_signal_check(tmp_path):
    """A tier in the request path with no server-side signals is unmeasurable."""
    from conftest import metric

    metrics = metric("http.server.request.duration", "shop-web", mtype="histogram", unit="s",
                     labels={"http.route": "/", "http.response.status_code": "200"},
                     hist=([0.1, 1], [1, 1, 0], 2, 0.4), points=[(0, None)])
    checks = _checks(tmp_path, metrics)
    check = checks["O-golden-signals-per-tier"]
    assert check.status == "fail"
    assert "checkout" in check.detail and "customer-account" in check.detail


def test_provider_classes_must_reconcile_with_the_aggregate(tmp_path):
    """The split has to add up to the number it splits.

    Two views of one event that disagree is the defect a split *invites*: a
    student who sums the per-class permanent failures and gets a different total
    from `attempts_total{code="550"}` has found a contradiction, and reconciling
    the two is one of the exercises.
    """
    from conftest import metric

    metrics = metric("smtp.delivery.provider_attempts_total", "mail01", unit="{attempt}",
                     labels={"provider.class": "blocklist"}, points=[(0, 0), (30, 180)])
    metrics += metric("smtp.delivery.provider_permfail_total", "mail01", unit="{attempt}",
                      labels={"provider.class": "blocklist"}, points=[(0, 0), (30, 90)])
    metrics += metric("smtp.delivery.provider_tempfail_total", "mail01", unit="{attempt}",
                      labels={"provider.class": "greylist"}, points=[(0, 0), (30, 40)])
    metrics += metric("smtp.delivery.attempts_total", "mail01", unit="{attempt}",
                      labels={"code": "550"}, points=[(0, 0), (30, 400)])
    checks = _checks(tmp_path, metrics)
    check = checks["O-provider-classes-are-distinguishable"]
    assert check.status == "fail"
    # Two classes exist and a 4xx is counted, so the only thing left to fail on is
    # the reconciliation itself.
    assert "sum to" in check.detail, check.detail


def test_non_ascii_log_marker_is_searchable(tmp_path):
    """German log statements have to be findable.

    The marker query escaped non-ASCII with `json.dumps`'s default, so
    "bestätigt" was searched as the literal `best\\u00e4tigt` and never matched.
    Every German marker in the contract - most of them - was unsearchable, and the
    failure looked like a missing log line rather than a broken query.
    """
    import sys
    from pathlib import Path as P

    from conftest import log, write_capture

    sys.path.insert(0, str(P(__file__).resolve().parent.parent))
    from lib.capture import build
    from lib.warehouse import WarehouseView

    logs = [log(1, "ticketing", "CAB: Datenschutzvorfall bestätigt, Änderung rückgängig machen",
                severity="WARN")]
    cap = write_capture(tmp_path / "capture", [], logs, [])
    wh = build(cap, tmp_path / "w.db")
    try:
        view = WarehouseView(wh)
        import json as _json
        for marker in ("CAB: Datenschutzvorfall bestätigt", "Änderung rückgängig"):
            ok = _json.dumps(marker, ensure_ascii=False)
            esc = _json.dumps(marker)
            found = view.logs.search('{service_name=~".+"} |=' + ok, 0, 2**63 - 1, limit=1)["matched"]
            assert found == 1, marker
            if esc != ok:
                assert view.logs.search('{service_name=~".+"} |=' + esc, 0, 2**63 - 1,
                                        limit=1)["matched"] == 0
    finally:
        wh.close()
