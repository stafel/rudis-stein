"""Deterministic oracle over a capture.

The oracle exists so that a finding does not depend on the mood of a model. It
checks the claims the documentation makes against the data: presence, absence,
ordering, arithmetic, cross-signal consistency and the realism rules a real
exporter would satisfy.

Every check is independent and classified:

    pass    the data satisfies the claim
    fail    the data contradicts it - this becomes a finding
    warn    the data is defensible but suspicious, worth a second look
    skip    the check could not run, with the reason in ``detail``

An oracle failure is *not* automatically a simulator bug: ``intentional``
behaviour (an untraced MTA, an absent series for a code that never occurred) is
encoded as a pass, and the deliberate gaps are listed in ``known_issues.yaml``.
"""

from __future__ import annotations

import json
import re
from dataclasses import dataclass, field

from . import expectations as exp
from . import timeutil
from .storyclock import StoryClock
from .warehouse import WarehouseView


@dataclass
class Check:
    id: str
    title: str
    category: str
    severity: str
    status: str = "skip"
    detail: str = ""
    expected: str = ""
    actual: str = ""
    evidence: list[dict] = field(default_factory=list)
    # defect is the finding title: a check states the claim, a finding states the
    # problem. Keeping them apart stops the report from reading like a list of
    # assertions the data happens to violate.
    defect: str = ""

    def to_json(self) -> dict:
        return {
            "id": self.id, "title": self.title, "category": self.category,
            "severity": self.severity, "status": self.status, "detail": self.detail,
            "expected": self.expected, "actual": self.actual,
            "evidence": self.evidence, "defect": self.defect,
        }

    @property
    def failed(self) -> bool:
        return self.status in ("fail", "warn")


# What a failing check means, in the words a finding should use.
DEFECTS = {
    "declared_services_emit": "A declared service emits no telemetry at all",
    "documented_metrics_exist": "Documented metric families are not emitted",
    "promised_metrics_without_emitter": "Documentation promises metrics the emitter cannot produce",
    "documented_spans_exist": "Documented span names are not emitted",
    "documented_log_lines_exist": "Documented log statements are missing",
    "unanswered_log_lines": "Log lines state the diagnosis instead of the symptom",
    "no_answer_attributes": "The dataset names its own fault variant",
    "550_present": "The blocking 550 is not observable",
    "452_absent_from_attempts": "452 leaks into the remote reply counter",
    "no_bounces_in_false_hope": "Messages are bounced although the variant retries 5xx forever",
    "campaign_trace": "The campaign trace is missing or carries the wrong attributes",
    "relay_rejected_present": "The relay's rejected outcome is missing",
    "untraced_services": "An uninstrumented system emits spans",
    "550_before_humans_notice": "The rejection is not visible before the human-facing phase",
    "shop_detection_gap": "The shop outage detection gap is wrong",
    "mail_tickets_wait_for_monday": "The helpdesk complains about mail before it is supposed to notice",
    "enospc_follows_spool": "The no-space error is not explained by the spool gauge",
    "queue_grows_before_550": "The deferred queue is not the first signal",
    "restart_relief": "The restart's relief cannot be observed",
    "histogram_consistency": "Histogram buckets do not add up to the sample count",
    "counter_monotonicity": "Cumulative counters decrease",
    "spool_accounting": "Spool and filesystem metrics disagree",
    "queue_bytes_arithmetic": "queue_bytes prices every message at the newsletter size",
    "attempt_result_ratio": "The retry factor is not visible in the counters",
    "deferred_matches_result": "The deferred gauge and the deferred outcome disagree",
    "no_duplicate_samples": "Duplicate (series, timestamp) samples",
    "no_future_timestamps": "Records are timestamped after the capture ends",
    "span_parenting": "Child spans extend past their parent",
    "trace_roots": "Traces do not have exactly one root span",
    "log_trace_references": "Log lines reference traces that do not exist",
    "fd_pressure_direction": "Descriptor pressure falls while the queue grows",
    "cpu_slope": "The CPU counter advances faster than the hardware can",
    "restart_is_observable": "The restart leaves no trace outside the log",
    "cpu_modes": "The CPU modes do not say whether the host computes or waits on the disk",
    "spool_follows_mail": "The spool does not move while mail flows through it",
    "counter_appears_with_history": "A cumulative counter appears mid-capture already holding a total",
    "slo_budget_matches_burn": "The error budget and the burn rate contradict each other",
    "queue_drains_when_healthy": "A healthy week never shows a backlog, so 'stuck' is unmeasurable",
    "cluster_identity": "The cluster the deploy log describes emits no pod or node identity",
    "golden_signals_per_tier": "A service in the request path has no server-side golden signals",
    "provider_classes_are_distinguishable": "Every provider is merged into one rate",
    "tempfail_has_log_evidence": "The counter reports 4xx answers that no log explains",
    "queue_split_partitions": "The queue cannot be split into stuck and moving",
    "acceptance_streams_are_split": "Submission and inbound mail are one undifferentiated stream",
    "failure_has_a_denominator": "A failure counter has nothing to be a rate of",
    "login_failures_track_the_mail_outage": "The customer-side face of the incident is invisible",
    "node_exporter_shape": "Host metrics are not node_exporter-shaped",
    "login_failures_semantics": "Login failures have no attempt denominator",
    "relay_retry_attempt": "The relay promises a retry it never attempts",
    "rejected_latency_series": "Rejected sends have no latency signal",
    "newsletter_counter_overlap": "Campaign outcome counters overlap",
    "550_recipient_address": "Rejection lines drop the recipient address",
    "semconv_label_consistency": "Sibling HTTP families carry different dimensions",
    "service_version_resource": "service.version is not a resource attribute",
    "scope_name": "The instrumentation scope is not plausible",
    "signal_gaps": "An unexplained hole in a series",
    "counter_start_time": "A cumulative counter changes its start time",
    "business_reset": "The restore does not reset the order counter",
    "resource_identity": "Per-resource identity is not queryable",
    "control_week_is_quiet": "The control variant contains incident artefacts",
    "message_id_namespace": "Message-IDs borrow another mail stream's id",
    "duration_scale": "A log duration and its span disagree by more than the compression",
}


# A check that describes a fault is only meaningful on a capture that has the
# fault. Each entry lists axis conditions, all of which have to hold; when one
# does not, the check is skipped with the reason instead of failing. Without this
# the control variant (`clean-run`) reports twelve "defects" that are just the
# absence of the incident, which is the opposite of a false-positive test.
APPLIES_WHEN = {
    "550_present": [("mta_fault", ("retry_on_550", "bounce_after_5xx"))],
    "no_bounces_in_false_hope": [("mta_fault", ("retry_on_550",))],
    "attempt_result_ratio": [("mta_fault", ("retry_on_550",))],
    # The relay only sees a 452 once the spool is full, which is the retry variant:
    # a bounce variant answers every message, so the second victim never happens.
    "relay_rejected_present": [("mta_fault", ("retry_on_550",))],
    "rejected_latency_series": [("mta_fault", ("retry_on_550",))],
    "queue_bytes_arithmetic": [("mta_fault", ("retry_on_550", "bounce_after_5xx"))],
    "queue_age_series": [("mta_fault", ("retry_on_550", "bounce_after_5xx"))],
    # The shop-chain checks describe the destructive DELETE. A correct remediation
    # switches the campaign off instead, so the whole chain is absent rather than
    # broken, and reporting it as a defect would penalise the good variant.
    "business_reset": [("operator_action", ("db_delete_where",))],
    "destructive_statement_is_visible": [("operator_action", ("db_delete_where",))],
    "postgres_aftermath": [("operator_action", ("db_delete_where",))],
    "shop_detection_gap": [("operator_action", ("db_delete_where",))],
    "restart_relief": [("mta_fault", ("retry_on_550", "bounce_after_5xx"))],
    # The other direction: this check only makes sense on a capture that declares
    # no fault at all, which is what makes it the dataset-level false-positive test.
    "control_week_is_quiet": [("mta_fault", ("none",)), ("operator_action", ("none",))],
    # The queue is supposed to drain when nothing is wrong: on an incident capture
    # it does not, and demanding that it does would report the fault as a defect.
    "queue_drains_when_healthy": [("mta_fault", ("none",))],
    "slo_budget_is_alive": [("operator_action", ("db_delete_where",))],
}


class Oracle:
    def __init__(self, view: WarehouseView):
        self.view = view
        self.wh = view.wh
        self.story_scale = self._story_scale()
        self.story = StoryClock.from_meta(self.wh.meta, self.wh.start_ns, self.wh.end_ns)
        self.axes = dict(self.wh.meta.get("run.json", {}).get("axes") or {})
        self.checks: list[Check] = []

    # -- helpers -----------------------------------------------------------
    def _axis(self, name: str) -> str:
        return self.axes.get(name, "")

    def _variant_filter(self, documented: dict, absent: dict) -> tuple[dict, list[str]]:
        """Drop contract entries that only exist while a fault is active."""
        kept, dropped = dict(documented), []
        for axis, items in absent.items():
            key, value = axis.split("=", 1)
            if self.axes.get(key) != value:
                continue
            for item in items:
                if kept.pop(item, None):
                    dropped.append(item)
        return kept, dropped

    def _not_applicable(self, name: str) -> str:
        """Why a fault-shaped check does not apply to this capture, or ''."""
        for axis, allowed in APPLIES_WHEN.get(name, ()):
            if self.axes.get(axis, "") not in allowed:
                return (f"not applicable: {axis}={self.axes.get(axis) or 'unknown'} "
                        f"(the check describes {'/'.join(allowed)})")
        return ""

    def _story_scale(self) -> float:
        """Story seconds per wall second, from the capture sidecar."""
        meta = self.wh.meta.get("run.json", {})
        try:
            active = timeutil.parse_duration(meta.get("story_active", "")) / timeutil.NS
        except ValueError:
            return 1.0
        span = (self.wh.end_ns - self.wh.start_ns) / timeutil.NS
        return active / span if span > 0 else 1.0

    def story_minutes(self, wall_ns: int) -> float:
        """Absolute story offset of a wall timestamp, in story minutes."""
        return self.story.story_ns(wall_ns) / 60e9

    def story_gap_minutes(self, a_wall_ns: int, b_wall_ns: int) -> float:
        return self.story.minutes_between(a_wall_ns, b_wall_ns)

    def add(self, check: Check) -> None:
        self.checks.append(check)

    def _metric_names(self) -> set[str]:
        if not hasattr(self, "_names"):
            self._names = {m["name"] for m in self.view.metrics.metrics()}
        return self._names

    def _first_log(self, query: str) -> dict | None:
        res = self.view.logs.search(query, self.wh.start_ns, self.wh.end_ns, limit=1, order="asc")
        return res["lines"][0] if res["lines"] else None

    def _last_log(self, query: str) -> dict | None:
        res = self.view.logs.search(query, self.wh.start_ns, self.wh.end_ns, limit=1, order="desc")
        return res["lines"][0] if res["lines"] else None

    def _log_count(self, query: str) -> int:
        return self.view.logs.search(query, self.wh.start_ns, self.wh.end_ns, limit=1)["matched"]

    def _series_end(self, metric: str, labels: dict | None = None) -> dict | None:
        """Last point of the series matching ``labels`` exactly."""
        expr = metric
        if labels:
            inner = ",".join(f'{k}="{v}"' for k, v in labels.items())
            expr = f"{metric}{{{inner}}}"
        series, _ = self.view.metrics.evaluate(expr, self.wh.start_ns, self.wh.end_ns,
                                               60 * timeutil.NS)
        if not series:
            return None
        return series[0].points[-1][1] if series[0].points else None

    def _series_any(self, metric: str, labels: dict | None = None) -> list:
        expr = metric
        if labels:
            inner = ",".join(f'{k}="{v}"' for k, v in labels.items())
            expr = f"{metric}{{{inner}}}"
        series, _ = self.view.metrics.evaluate(expr, self.wh.start_ns, self.wh.end_ns,
                                               60 * timeutil.NS)
        return series

    def _queue_parts(self) -> dict[str, list]:
        """mailq's queues by name, as separate series."""
        return {s.labels.get("queue", ""): s for s in self._series_any("postfix.qmgr.messages")}

    def _queue_total(self) -> list:
        """The whole queue, summed from its parts.

        There is no unlabelled total: a total next to its own parts double-counts on
        `sum()`, which is the overlap KI-03 removed from the newsletter outcomes. So
        the headline is derived here, exactly as a student would derive it.
        """
        parts = [s for s in self._series_any("postfix.qmgr.messages") if s.labels.get("queue")]
        if not parts:
            return []
        by_time: dict[int, float] = {}
        for s in parts:
            for t, v in s.points:
                by_time[t] = by_time.get(t, 0.0) + v
        from .querylang import ResultSeries
        out = ResultSeries(metric="postfix.qmgr.messages{__name__=~\".+\"}", labels={})
        out.points = sorted(by_time.items())
        return [out]

    def _queue_deferred(self) -> list:
        return self._series_any("postfix.qmgr.messages", {"queue": "deferred"})

    def _spans(self, **kwargs) -> dict:
        return self.view.spans.search(start_ns=self.wh.start_ns, end_ns=self.wh.end_ns,
                                      limit=self.view.limits.max_spans,
                                      include_attributes=True, **kwargs)

    # -- registry ----------------------------------------------------------
    def run(self) -> list[Check]:
        for name in sorted(dir(self)):
            if not name.startswith("check_"):
                continue
            fn = getattr(self, name)
            check = Check(id="", title=fn.__doc__ or name, category="other", severity="medium")
            reason = self._not_applicable(name[len("check_"):])
            if reason:
                check.status = "skip"
                check.detail = reason
            else:
                try:
                    fn(check)
                except Exception as exc:  # a broken check must not hide the others
                    check.status = "skip"
                    check.detail = f"check raised {type(exc).__name__}: {exc}"
            if not check.id:
                check.id = "O-" + name[len("check_"):].replace("_", "-")
            check.defect = DEFECTS.get(name[len("check_"):], check.title)
            self.checks.append(check)
        return self.checks

    # =====================================================================
    # inventory and contract
    # =====================================================================
    def check_declared_services_emit(self, c: Check) -> None:
        """Every declared service emits at least one signal"""
        c.category, c.severity = "missing_data", "medium"
        emits = {row["service"] for row in self.view.metrics.metrics()}
        emits |= {row["service"] for row in self.view.logs.services()}
        emits |= {row["service"] for row in self.view.spans.services()}
        silent = [s for s in exp.SERVICES if s not in emits]
        c.expected = "every service in the cast emits at least one signal"
        c.actual = f"silent: {silent or 'none'}; metric-only services are a separate finding"
        c.evidence = [{"query": "list_services"}]
        if silent:
            c.status = "fail"
            c.detail = ("declared in internal/model/metrics.go and used in prose, but no "
                        "signal carries this service.name: " + ", ".join(silent))
        else:
            c.status = "pass"
            c.detail = "all declared services are present in the data"

    def check_documented_metrics_exist(self, c: Check) -> None:
        """Every metric family the documentation names is emitted"""
        c.category, c.severity = "missing_data", "high"
        names = self._metric_names()
        documented, skipped = self._variant_filter(exp.DOCUMENTED_METRICS,
                                                   exp.VARIANT_ABSENT_METRICS)
        missing = {n: src for n, src in documented.items() if n not in names}
        c.expected = f"{len(documented)} documented families"
        c.actual = f"{len(names)} families emitted"
        c.evidence = [{"query": "list_metrics"}]
        if missing:
            c.status = "fail"
            c.detail = "documented but absent: " + "; ".join(f"{n} ({s})" for n, s in missing.items())
        else:
            c.status = "pass"
            c.detail = "every documented family is present"
        if skipped:
            c.detail += f"; not applicable to this fault mode: {', '.join(skipped)}"

    def check_promised_metrics_without_emitter(self, c: Check) -> None:
        """Documentation does not promise metrics the emitter cannot produce"""
        c.category, c.severity = "missing_data", "medium"
        names = self._metric_names()
        present = [n for n in exp.DOCUMENTED_WITHOUT_EMITTER if n in names]
        c.expected = "no documented-but-unimplemented families"
        c.actual = f"still missing: {list(exp.DOCUMENTED_WITHOUT_EMITTER)}"
        c.evidence = [{"query": "list_metrics"}]
        c.status = "fail" if exp.DOCUMENTED_WITHOUT_EMITTER else "pass"
        c.detail = "; ".join(f"{n}: {why}" for n, why in exp.DOCUMENTED_WITHOUT_EMITTER.items())
        if present:
            c.detail += f" (now present: {present})"

    def check_documented_spans_exist(self, c: Check) -> None:
        """Every span name the documentation names is emitted"""
        c.category, c.severity = "missing_data", "high"
        names = {row["name"] for row in self.view.spans.names()}
        documented, skipped = self._variant_filter(exp.DOCUMENTED_SPANS,
                                                   exp.VARIANT_ABSENT_SPANS)
        missing = {n: src for n, src in documented.items() if n not in names}
        c.expected = f"{len(documented)} documented span names"
        c.actual = f"{len(names)} distinct span names"
        c.evidence = [{"query": "list_span_names"}]
        if missing:
            c.status = "fail"
            c.detail = "documented but absent: " + "; ".join(f"{n} ({s})" for n, s in missing.items())
        else:
            c.status = "pass"
            c.detail = "every documented span name is present"
        if skipped:
            c.detail += f"; not applicable to this fault mode: {', '.join(skipped)}"

    def check_documented_log_lines_exist(self, c: Check) -> None:
        """Every log statement the answer key queries exists"""
        c.category, c.severity = "missing_data", "high"
        axes = self.wh.meta.get("run.json", {}).get("axes") or {}
        markers = dict(exp.DOCUMENTED_LOG_MARKERS)
        skipped = []
        for axis, extra in exp.VARIANT_LOG_MARKERS.items():
            key, value = axis.split("=", 1)
            if axes.get(key) == value:
                markers.update(extra)
            else:
                skipped.extend(extra)
        for axis, dropped in exp.VARIANT_ABSENT_LOG_MARKERS.items():
            key, value = axis.split("=", 1)
            if axes.get(key) != value:
                continue
            for marker in dropped:
                if markers.pop(marker, None):
                    skipped.append(marker)
        missing = {}
        for marker, source in markers.items():
            # ensure_ascii=False: the markers are German, and the default escapes
            # "bestätigt" to "best\u00e4tigt", which no log line contains. That made
            # every non-ASCII marker unsearchable - the failure looked like a missing
            # log line rather than a broken query.
            query = '{service_name=~".+"} |=' + json.dumps(marker, ensure_ascii=False)
            if self._log_count(query) == 0:
                missing[marker] = source
        c.expected = f"{len(markers)} queryable log statements (variant-specific markers included)"
        c.actual = "missing: " + (", ".join(missing) if missing else "none")
        c.evidence = [{"query": f'{{service_name=~".+"}} |= "{m}"'} for m in list(missing)[:3]]
        if missing:
            c.status = "fail"
            c.detail = "; ".join(f'"{m}" ({s})' for m, s in missing.items())
        else:
            c.status = "pass"
            c.detail = "every documented log statement is present"
        if skipped:
            c.detail += f"; not applicable to this fault mode: {', '.join(skipped)}"

    def check_unanswered_log_lines(self, c: Check) -> None:
        """Log lines never state the diagnosis"""
        c.category, c.severity = "misleading", "medium"
        leaks = [
            ("{service_name=\"mail01\"} |= \"because\"", "the MTA explains why its queue is stuck"),
            ("{service_name=\"mail01\"} |= \"spool is full because\"", "self-diagnosis in the MTA log"),
            ("{service_name=\"mail01\"} |= \"retried forever\"", "the defect is described, not observed"),
        ]
        found = [(q, why) for q, why in leaks if self._log_count(q)]
        c.expected = "vendor-style lines that describe symptoms, never causes"
        c.actual = f"{len(found)} explanatory lines"
        c.evidence = [{"query": q} for q, _ in found]
        c.status = "warn" if found else "pass"
        c.detail = "; ".join(f"{q}: {why}" for q, why in found) or "no self-explaining log lines"
        c.evidence = c.evidence or [{"query": '{service_name="mail01"} |= "because"'}]

    def check_resource_identity(self, c: Check) -> None:
        """Every signal carries service.name and service.instance.id"""
        c.category, c.severity = "wrong_data", "medium"
        expr = '$."service.instance.id"'
        vexpr = '$."service.version"'
        rows = self.wh.conn.execute(
            "SELECT service, json_extract(resource, ?), json_extract(resource, ?), COUNT(*)"
            " FROM metric_points GROUP BY service, 2, 3 ORDER BY service",
            (expr, vexpr)).fetchall()
        missing = [r[0] for r in rows if not r[1]]
        per_service: dict[str, set] = {}
        versions: dict[str, set] = {}
        for service, instance, version, _n in rows:
            per_service.setdefault(service, set()).add(instance)
            versions.setdefault(service, set()).add(version)
        # A new instance is legitimate exactly when the version changed: a deploy
        # replaces the pod. One instance id across a version change, or several
        # ids at one version, is a defect either way.
        unstable = {s: sorted(i for i in ids if i) for s, ids in per_service.items()
                    if len([i for i in ids if i]) > 1 and len(versions.get(s) or ()) < 2}
        c.expected = ("one service.instance.id per service, and a new one only when the version "
                      "changes")
        c.actual = (f"{len(rows)} service/instance pairs, missing: {missing or 'none'}"
                    + (f", unstable: {unstable}" if unstable else ""))
        c.evidence = [{"query": "list_services"}]
        c.status = "fail" if missing or unstable else "pass"
        c.detail = "" if not (missing or unstable) else \
            ("without a stable instance id the series cannot be told apart from another host's, "
             "and an id that changes without a release says the same process became a different one")

    def check_no_answer_attributes(self, c: Check) -> None:
        """No resource attribute names the fault variant"""
        c.category, c.severity = "misleading", "high"
        meta = self.wh.meta.get("run.json", {})
        sim_tags = bool(meta.get("sim_tags"))
        c.expected = "the data must not name its own variant when the run is blind"
        c.actual = f"sim_tags={sim_tags}"
        c.evidence = [{"query": "describe_dataset"}]
        if sim_tags:
            c.status = "warn"
            c.detail = "the capture kept shop_sim.* identity attributes; use --simtags off for evaluation"
        else:
            c.status = "pass"
            c.detail = "no shop_sim.* attributes in the capture; the variant is not readable"

    # =====================================================================
    # variant contract (leak-to-field)
    # =====================================================================
    def check_550_present(self, c: Check) -> None:
        """The blocking 550 is visible in metric and log"""
        c.category, c.severity = "missing_data", "critical"
        series = self._series_any("smtp.delivery.attempts_total", {"code": "550"})
        lines = self._log_count('{service_name="mail01"} |= "550 5.7.1"')
        c.expected = "attempts_total{code=\"550\"} exists and the MTA log records the rejection"
        c.actual = f"{len(series)} series, {lines} log lines"
        c.evidence = [{"query": 'sum by (code) (rate(smtp.delivery.attempts_total[5m]))'},
                      {"query": '{service_name="mail01"} |= "550 5.7.1"'}]
        c.status = "pass" if series and lines else "fail"
        c.detail = "" if series and lines else "the central fault of the variant is not observable"

    def check_452_absent_from_attempts(self, c: Check) -> None:
        """452 is not a reply code of the delivery counter"""
        c.category, c.severity = "wrong_data", "high"
        series = self._series_any("smtp.delivery.attempts_total", {"code": "452"})
        c.expected = 'only 250/450/550 label the attempt counter; 452 is a local reject, not a remote reply'
        c.actual = f"{len(series)} series with code=452"
        c.evidence = [{"query": 'smtp.delivery.attempts_total{code="452"}'}]
        c.status = "fail" if series else "pass"
        c.detail = "452 leaked into the remote reply counter" if series else "counter stays disjoint"

    def check_no_bounces_in_false_hope(self, c: Check) -> None:
        """retry_on_550 never bounces a message"""
        c.category, c.severity = "wrong_data", "high"
        series = self._series_any("smtp.delivery.result_total", {"outcome": "bounced"})
        value = self._series_end("smtp.delivery.result_total", {"outcome": "bounced"}) or 0
        c.expected = "outcome=bounced has no series, because a 550 is retried, not honoured"
        c.actual = f"{len(series)} series, final value {value}"
        c.evidence = [{"query": 'smtp.delivery.result_total{outcome="bounced"}'}]
        c.status = "fail" if value else "pass"
        c.detail = "a message was bounced although the variant retries 5xx forever" if value else ""

    def check_campaign_trace(self, c: Check) -> None:
        """The campaign is one trace carrying 12400 recipients and the disclosure mode"""
        c.category, c.severity = "wrong_data", "high"
        res = self._spans(service="newsletter-worker", name="newsletter campaign")
        if res["matched"] != 1:
            c.status = "fail"
            c.detail = f"expected exactly one campaign span, found {res['matched']}"
            c.actual = str(res["matched"])
            c.evidence = [{"query": "search_traces(service=newsletter-worker, name=newsletter campaign)"}]
            return
        attrs = res["spans"][0]["attributes"]
        mode = self._axis("recipient_disclosure") or "to_field"
        c.expected = f"one span, newsletter.recipients=12400, newsletter.mode={mode}"
        c.actual = json.dumps({k: attrs.get(k) for k in
                               ("newsletter.recipients", "newsletter.mode")})
        c.evidence = [{"query": "search_traces(service=newsletter-worker, name=newsletter campaign)"}]
        ok = (attrs.get("newsletter.recipients") == exp.SUBSCRIBERS
              and attrs.get("newsletter.mode") == mode)
        c.status = "pass" if ok else "fail"
        c.detail = "" if ok else "the disclosure evidence is missing or wrong on the only trace of the campaign"

    def check_relay_rejected_present(self, c: Check) -> None:
        """The relay reports rejected sends once the spool is full"""
        c.category, c.severity = "missing_data", "high"
        series = self._series_any("messaging.client.messages.sent", {"smtp.outcome": "rejected"})
        c.expected = "smtp.outcome=rejected appears after the spool fills"
        c.actual = f"{len(series)} rejected series"
        c.evidence = [{"query": 'messaging.client.messages.sent{smtp.outcome="rejected"}'}]
        c.status = "pass" if series else "fail"
        c.detail = "" if series else "the second victim of the incident is invisible"

    def check_untraced_services(self, c: Check) -> None:
        """The MTA and the helpdesk never emit spans"""
        c.category, c.severity = "wrong_data", "high"
        offenders = []
        for svc in exp.UNTRACED_SERVICES:
            res = self._spans(service=svc)
            if res["matched"]:
                offenders.append(f"{svc}: {res['matched']} spans")
        c.expected = "mail01 and ticketing are untraced by design"
        c.actual = ", ".join(offenders) or "no spans"
        c.evidence = [{"query": f"search_traces(service={s})"} for s in exp.UNTRACED_SERVICES]
        c.status = "fail" if offenders else "pass"
        c.detail = "inventing spans for an uninstrumented system removes the correlation gap" if offenders else ""

    # =====================================================================
    # ordering / timeline
    # =====================================================================
    def check_550_before_humans_notice(self, c: Check) -> None:
        """The machine knew long before the Monday helpdesk ramp"""
        c.category, c.severity = "wrong_data", "high"
        first_550 = self._first_log('{service_name="mail01"} |= "550 5.7.1"')
        if not first_550:
            c.status = "skip"
            c.detail = "no rejection line in the capture"
            return
        story_min = self.story.story_ns(timeutil.parse_ns(first_550["time"])) / 60e9
        phase = next((p for p in self.story.phases if p.id == "imap-degradation"), None)
        monday = phase.story_start_ns / 60e9 if phase else 3720.0
        c.expected = f"the first 550 happens during the campaign week, well before story minute {monday:.0f}"
        c.actual = f"first 550 at story minute {story_min:.0f}"
        c.evidence = [{"query": '{service_name="mail01"} |= "550 5.7.1"'},
                      {"query": '{service_name="ticketing"} |= "Postfach empfängt seit Samstag"'}]
        c.status = "pass" if story_min < monday - 600 else "fail"
        c.detail = "" if story_min < monday - 600 else \
            "the rejection is not visible before the human-facing phase"

    def check_shop_detection_gap(self, c: Check) -> None:
        """The shop outage is undetected for about an hour"""
        c.category, c.severity = "high", "high"
        audit = self._first_log('{service_name="postgres"} |= "AUDIT statement executed"')
        first_ticket = self._first_log('{service_name="ticketing"} |= "Onlineshop nicht erreichbar"')
        if not audit or not first_ticket:
            c.status = "skip"
            c.detail = "missing the audit line or the outage ticket"
            return
        gap = self.story_gap_minutes(timeutil.parse_ns(audit["time"]),
                                     timeutil.parse_ns(first_ticket["time"]))
        c.expected = f"about {exp.DETECTION_GAP_STORY_MINUTES} story-minutes from the destructive command to the first ticket"
        c.actual = f"{gap:.0f} story-minutes"
        c.evidence = [{"query": '{service_name="postgres"} |= "AUDIT statement executed"'},
                      {"query": '{service_name="ticketing"} |= "Onlineshop nicht erreichbar"'}]
        c.status = "pass" if 30 <= gap <= 120 else "warn"
        c.detail = "" if 30 <= gap <= 120 else "the promised detection gap is off by more than 2x"

    def check_mail_tickets_wait_for_monday(self, c: Check) -> None:
        """The helpdesk does not hear about the mail problem before Monday"""
        c.category, c.severity = "contradiction", "high"
        first = self._first_log('{service_name="ticketing"} |= "Postfach empfängt seit Samstag"')
        if not first:
            alternative = self._first_log('{service_name="ticketing"} |= "E-Mail-Client reagiert nicht"')
            first = alternative
        if not first:
            c.status = "skip"
            c.detail = "no mail-complaint ticket in the capture"
            return
        story_min = self.story.story_ns(timeutil.parse_ns(first["time"])) / 60e9
        # The imap-degradation phase is Monday 08:00, story offset 3720 minutes.
        phase = next((p for p in self.story.phases if p.id == "imap-degradation"), None)
        monday = phase.story_start_ns / 60e9 if phase else 3720.0
        c.expected = f"no mail complaint before the Monday helpdesk ramp (story minute {monday:.0f})"
        c.actual = f"first mail complaint at story minute {story_min:.0f}"
        c.evidence = [{"query": '{service_name="ticketing"} |= "Postfach empfängt seit Samstag"'}]
        c.status = "pass" if story_min >= monday - 30 else "fail"
        c.detail = "" if story_min >= monday - 30 else (
            "the helpdesk log says customers complained days before the humans are supposed to "
            "have noticed, which contradicts the detection-gap story")

    def check_enospc_follows_spool(self, c: Check) -> None:
        """No-space errors only appear once the spool is full"""
        c.category, c.severity = "contradiction", "critical"
        enospc = self._first_log('{service_name="mail01"} |= "No space left on device"')
        if not enospc:
            c.status = "skip"
            c.detail = "no ENOSPC line in the capture"
            return
        t = timeutil.parse_ns(enospc["time"])
        rows, _ = self.view.metrics.evaluate(
            "postfix.qmgr.spool_used_bytes", max(self.wh.start_ns, t - 10 * 60 * timeutil.NS),
            min(self.wh.end_ns, t + 30 * timeutil.NS), 15 * timeutil.NS)
        # The spool sawtooths near the top (a delivery frees 3.1 MB, the relay
        # refills it), so a single sample can sit below the maximum.
        value = max((p[1] for p in rows[0].points), default=None) if rows else None
        c.expected = "the spool reaches its ceiling around the first ENOSPC"
        c.actual = f"peak {value:.0f} bytes around the first ENOSPC" if value is not None else "no spool sample"
        avail, _ = self.view.metrics.evaluate(
            f'node_filesystem_avail_bytes{{mountpoint="{exp.SPOOL_MOUNTPOINT}"}}',
            max(self.wh.start_ns, t - 10 * 60 * timeutil.NS), min(self.wh.end_ns, t + 30 * timeutil.NS),
            15 * timeutil.NS)
        free, _ = self.view.metrics.evaluate(
            f'node_filesystem_free_bytes{{mountpoint="{exp.SPOOL_MOUNTPOINT}"}}',
            max(self.wh.start_ns, t - 10 * 60 * timeutil.NS), min(self.wh.end_ns, t + 30 * timeutil.NS),
            15 * timeutil.NS)
        c.evidence = [{"query": '{service_name="mail01"} |= "No space left on device"'},
                      {"query": "postfix.qmgr.spool_used_bytes"},
                      {"query": f'node_filesystem_avail_bytes{{mountpoint="{exp.SPOOL_MOUNTPOINT}"}}'}]
        if value is None:
            c.status = "skip"
            c.detail = "spool metric is missing, so the causal link cannot be checked"
            return
        ratio = value / exp.SPOOL_MAX_BYTES
        problems = []
        if ratio <= 0.9:
            problems.append(f"ENOSPC at {ratio:.0%} of the spool: the mechanism is broken")
        # The disk is full *for Postfix*: `avail` is what an unprivileged writer may
        # still use, so it has to be at (or near) zero, while `free` still shows the
        # root reserve. Two different numbers for one disk is the realistic shape,
        # and it is why an alert belongs on avail and not on free.
        if avail:
            low = min(p[1] for p in avail[0].points)
            c.actual += f", avail min {low:.0f}"
            # The spool sawtooths near the top (one delivery frees a message, the
            # relay refills it), so "full" means "less than a batch of messages",
            # not "exactly zero".
            if low > exp.MESSAGE_BYTES * 20:
                problems.append(f"the filesystem still offers {low / 2**20:.0f} MiB to an "
                                "unprivileged writer when the MTA reports ENOSPC")
        if free and avail:
            reserve = min(p[1] for p in free[0].points) - min(p[1] for p in avail[0].points)
            c.actual += f", reserve {reserve / 2**20:.0f} MiB"
            if reserve <= 0:
                problems.append("free_bytes never exceeds avail_bytes, so the root reserve this "
                                "host has does not exist and the two series are the same number")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_queue_grows_before_550(self, c: Check) -> None:
        """The deferred queue is the first signal, before the first 550"""
        c.category, c.severity = "missing_data", "medium"
        first_550 = self._first_log('{service_name="mail01"} |= "550 5.7.1"')
        # The *deferred* queue, by name: the headline is the sum of the split, and
        # the active queue legitimately holds the campaign backlog before anything
        # is refused. What has to grow first is the deferred one.
        series = self._queue_deferred()
        if not first_550 or not series:
            c.status = "skip"
            c.detail = "missing the 550 line or the deferred gauge"
            return
        t = timeutil.parse_ns(first_550["time"])
        # Logs and metrics of one tick are stamped to the same instant apart from
        # sub-second jitter (a log is clamped to the end of the tick it belongs
        # to), so the ordering has to be judged at scrape granularity. One scrape
        # of tolerance is the state the rejection found the queue in.
        window = 15 * timeutil.NS
        before = [p for p in series[0].points if p[0] <= t + window]
        clipped = all(p[0] > t for p in before)
        c.expected = "deferred > 0 before the first rejection is logged"
        c.actual = f"max before first 550: {max((v for _, v in before), default=0):.0f}"
        c.evidence = [{"query": "postfix.qmgr.messages"},
                      {"query": '{service_name="mail01"} |= "550 5.7.1"'}]
        c.status = "pass" if before and max(v for _, v in before) > 0 else "warn"
        if clipped and c.status == "pass":
            c.detail = "the queue and the first rejection share a scrape; the backlog is already deep"
        elif c.status == "warn":
            c.detail = "the queue never grew before the first rejection"

    def check_restart_relief(self, c: Check) -> None:
        """The restart gives minutes of relief, then everything re-blocks"""
        c.category, c.severity = "contradiction", "high"
        restart = self._first_log('{service_name="mail01"} |= "restart requested by operator"')
        if not restart:
            c.status = "skip"
            c.detail = "no restart line in the capture"
            return
        t = timeutil.parse_ns(restart["time"])
        # A cumulative histogram needs two samples to form a delta, so the window
        # is two scrapes. A wider window would average the relief away: the false
        # hope lasts about one wall minute at this compression, and a 60 s mean
        # over it is mostly incident.
        p95, _stats = self.view.metrics.histogram_quantiles(
            "dovecot.imap.command.duration", self.wh.start_ns, self.wh.end_ns,
            15 * timeutil.NS, [0.95], ("command",), window_ns=30 * timeutil.NS)
        target = [s for s in p95 if s["labels"].get("command") == "FETCH"]
        if not target:
            c.status = "skip"
            c.detail = "no FETCH latency series"
            return
        points = [(timeutil.parse_ns(ts), v) for ts, v in target[0]["points"]]
        before = [v for ts, v in points if ts < t][-6:]
        # The relief is the only dip after the restart, so the minimum over the
        # whole tail is the right comparison: taking a fixed number of samples
        # would step over a window whose length depends on the compression.
        after = [(ts, v) for ts, v in points if ts >= t]
        if not before or not after:
            c.status = "skip"
            c.detail = "not enough samples around the restart"
            return

        # The relief has to outlast one scrape interval after compression, or the
        # "false hope" is never sampled - which is itself the finding.
        relief_wall_ns = int(exp.RESTART_RELIEF_STORY_MINUTES * 60e9 / self.story_scale)
        interval_ns = 15 * timeutil.NS
        stuck_before = max(before)
        low = min(v for _, v in after)
        c.evidence = [{"query": '{service_name="mail01"} |= "restart requested by operator"'},
                      {"query": "query_histogram(dovecot.imap.command.duration, quantiles=[0.95])"}]
        c.expected = "p95 falls for a few minutes, then returns to the stuck level"
        c.actual = (f"before {stuck_before:.2f}s, lowest after {low:.2f}s, "
                    f"relief window {relief_wall_ns / 1e9:.0f}s wall vs {interval_ns / 1e9:.0f}s scrape")
        if relief_wall_ns < interval_ns:
            c.status = "warn"
            c.detail = ("the four story-minute relief is shorter than one scrape interval at this "
                        "window, so the false-hope window cannot be observed in the metrics; "
                        "the documented teaching point is unsampleable at the default window")
            return
        # The check describes the *false hope*: a restart that relieves a degraded
        # server and then re-blocks. A variant whose MTA honours the 550 never
        # fills the spool, so IMAP is never degraded and there is nothing to
        # relieve - "no dip" is then the correct reading, not a defect.
        baseline = 1.5  # seconds; the healthy FETCH p95 is a few hundred ms
        if stuck_before < baseline:
            c.status = "skip"
            c.detail = (f"IMAP p95 was already {stuck_before:.2f}s at the restart: nothing was "
                        "degraded, so there is no false hope to observe")
            return
        ok = low < stuck_before * 0.6
        c.status = "pass" if ok else "fail"
        c.detail = "" if ok else "the relief after the restart is not visible in IMAP latency"

    # =====================================================================
    # arithmetic and invariants
    # =====================================================================
    def check_histogram_consistency(self, c: Check) -> None:
        """Histogram bucket counts add up to the sample count"""
        c.category, c.severity = "wrong_data", "critical"
        bad = self.wh.conn.execute(
            "SELECT name, COUNT(*) FROM metric_points p WHERE p.bounds IS NOT NULL AND ("
            " (SELECT SUM(value) FROM json_each(p.counts)) != p.h_count) GROUP BY name"
        ).fetchall()
        c.expected = "sum(bucket_counts) == count for every histogram point"
        c.actual = "; ".join(f"{r[0]}: {r[1]} bad points" for r in bad) or "all consistent"
        c.evidence = [{"query": "query_histogram(dovecot.imap.command.duration)"}]
        c.status = "fail" if bad else "pass"
        c.detail = "" if not bad else "a histogram whose buckets do not add up cannot be queried"

    def check_counter_monotonicity(self, c: Check) -> None:
        """Counters only go down at the documented restore"""
        c.category, c.severity = "wrong_data", "critical"
        rows = self.wh.conn.execute(
            "SELECT name, labels, t_ns, value FROM metric_points"
            " WHERE mtype='sum' ORDER BY name, labels, t_ns").fetchall()
        resets: dict[str, int] = {}
        prev: dict[tuple, float] = {}
        for name, labels, _ts, value in rows:
            key = (name, labels)
            if key in prev and value < prev[key] - 1e-9:
                resets[name] = resets.get(name, 0) + 1
            prev[key] = value
        allowed = {"shop.orders.completed", "shop.revenue.total", "shop.cart.abandoned"}
        unexpected = {n: k for n, k in resets.items() if n not in allowed}
        c.expected = "monotonic counters, except one documented restore reset on the business counters"
        c.actual = "; ".join(f"{n}: {k} decreases" for n, k in resets.items()) or "no decreases"
        c.evidence = [{"query": "resets(shop.orders.completed[6h])"}]
        c.status = "fail" if unexpected else "pass"
        c.detail = ("unexpected reset in " + ", ".join(unexpected)) if unexpected else \
            "the only decreases are the documented restore"

    def check_spool_accounting(self, c: Check) -> None:
        """Spool usage and filesystem space are two views of one number"""
        c.category, c.severity = "contradiction", "high"
        spool = self._series_any("postfix.qmgr.spool_used_bytes")
        # The spool is one mountpoint among several; the check is about the
        # filesystem the queue lives on, and the log names the same string.
        mount = exp.SPOOL_MOUNTPOINT
        avail = self._series_any("node_filesystem_avail_bytes", {"mountpoint": mount})
        free = self._series_any("node_filesystem_free_bytes", {"mountpoint": mount})
        size = self._series_any("node_filesystem_size_bytes", {"mountpoint": mount})
        if not spool or not avail:
            c.status = "skip"
            c.detail = "spool or filesystem series missing"
            return
        ratio = [p[1] for p in spool[0].points]
        avail_vals = [p[1] for p in avail[0].points]
        c.expected = ("spool_used + avail == spool_max, and used + free == size with free >= avail "
                      "on the same mountpoint")
        c.evidence = [{"query": "postfix.qmgr.spool_used_bytes"},
                      {"query": f'node_filesystem_avail_bytes{{mountpoint="{mount}"}}'},
                      {"query": f'node_filesystem_free_bytes{{mountpoint="{mount}"}}'}]
        problems = []
        over = max(ratio) > exp.SPOOL_MAX_BYTES * 1.01
        gap = abs((max(ratio) + min(avail_vals)) - exp.SPOOL_MAX_BYTES)
        if over:
            problems.append(f"spool_used reaches {max(ratio):.0f} bytes on a "
                            f"{exp.SPOOL_MAX_BYTES}-byte spool")
        if gap > exp.SPOOL_MAX_BYTES * 0.05:
            problems.append("the spool gauge and the filesystem gauge are not two views of one disk")
        if not size or not free:
            # Without size and free the fullness ratio cannot be computed from the
            # data, only quoted from the answer key.
            problems.append("no node_filesystem_size_bytes/free_bytes: 'how full is the spool' is "
                            "not answerable from the metrics")
        else:
            by_avail = {t: v for t, v in avail[0].points}
            for t, fv in free[0].points:
                sv = dict(size[0].points).get(t)
                av = by_avail.get(t)
                if sv is None or av is None:
                    continue
                if fv > sv + 1:
                    problems.append(f"free_bytes {fv:.0f} exceeds size_bytes {sv:.0f}")
                    break
                if av > fv + 1:
                    problems.append(f"avail_bytes {av:.0f} exceeds free_bytes {fv:.0f}: the reserve "
                                    "is negative")
                    break
        c.actual = (f"spool max {max(ratio):.0f} of {exp.SPOOL_MAX_BYTES}, avail min "
                    f"{min(avail_vals):.0f}"
                    + (f", free min {min(p[1] for p in free[0].points):.0f}" if free else ""))
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_queue_bytes_arithmetic(self, c: Check) -> None:
        """queue_bytes is the queued messages times their real size"""
        c.category, c.severity = "wrong_data", "high"
        qb = self._series_any("postfix.qmgr.queue_bytes")
        total = self._series_any("postfix.qmgr.messages")
        if not qb or not total:
            c.status = "skip"
            c.detail = "queue series missing"
            return
        # The largest sample, not the last one: the check is about the arithmetic
        # between the two gauges, and it can only be evaluated while something is
        # queued. A variant whose queue is empty at the final scrape (a bounce
        # strategy drains immediately) has nothing to divide and must not be
        # reported as a pricing defect.
        peak = max(range(len(total[0].points)), key=lambda i: total[0].points[i][1], default=0)
        # postfix.qmgr.messages is the whole queue, so it is the denominator; the
        # deferred series is a subset of it and would double-count.
        messages = total[0].points[peak][1] if total[0].points else 0
        end_bytes = qb[0].points[peak][1] if qb[0].points else 0
        if messages < 10:
            c.status = "skip"
            c.detail = f"the queue never exceeds {messages:.0f} messages, so there is no byte " \
                        "arithmetic to check"
            return
        implied = end_bytes / messages
        c.expected = f"implied message size near {exp.MESSAGE_BYTES} bytes for newsletter traffic"
        c.actual = f"implied {implied:.0f} bytes per queued message"
        c.evidence = [{"query": "postfix.qmgr.queue_bytes"}, {"query": "postfix.qmgr.messages"}]
        # A DSN is a few KB, not 3.1 MB, so a capture that also contains bounce
        # traffic inflates this number. For leak-to-field there are no DSNs.
        c.status = "pass" if abs(implied - exp.MESSAGE_BYTES) < exp.MESSAGE_BYTES * 0.2 else "warn"
        c.detail = "" if c.status == "pass" else \
            "queue_bytes prices every queued message at the newsletter size, including DSNs and ordinary mail"

    def check_headline_queue_depth(self, c: Check) -> None:
        """The queue metric called "messages" counts the whole queue"""
        c.category, c.severity = "misleading", "high"
        total = self._queue_total()
        deferred = self._queue_deferred()
        if not total or not deferred:
            c.status = "skip"
            c.detail = "queue series missing"
            return
        peak_deferred = max((p[1] for p in deferred[0].points), default=0)
        peak_total = max((p[1] for p in total[0].points), default=0)
        c.expected = ("postfix.qmgr.messages is never smaller than the deferred queue it "
                      "contains, so an on-call reading it cannot conclude the queue is empty")
        c.actual = f"peak messages {peak_total:.0f}, peak deferred {peak_deferred:.0f}"
        c.evidence = [{"query": "postfix.qmgr.messages"},
                      {"query": "postfix.qmgr.messages"}]
        c.status = "pass" if peak_total >= peak_deferred else "fail"
        c.detail = "" if peak_total >= peak_deferred else (
            "the metric named 'messages' reports only the in-flight queue, so it reads 0 while "
            "thousands of messages are stuck")

    def check_spool_follows_mail(self, c: Check) -> None:
        """The spool moves while mail flows through it"""
        c.category, c.severity = "wrong_data", "high"
        received = self._series_any("postfix.smtpd.messages_received_total")
        spool = self._series_any("postfix.qmgr.spool_used_bytes")
        queue = self._queue_total()
        c.expected = ("a queue and a filesystem that respond to the mail passing through them: "
                      "a gauge that never moves while thousands of messages are queued is not "
                      "measuring the disk")
        c.evidence = [{"query": "postfix.smtpd.messages_received_total"},
                      {"query": "postfix.qmgr.spool_used_bytes"},
                      {"query": "postfix.qmgr.messages"}]
        if not received or not spool:
            c.status = "skip"
            c.detail = "the inbound counter or the spool gauge is missing"
            return
        inbound = received[0].points[-1][1] - received[0].points[0][1]
        distinct = len({v for _, v in spool[0].points})
        peak_spool = max((v for _, v in spool[0].points), default=0)
        peak_queue = max((v for _, v in queue[0].points), default=0) if queue else 0
        c.actual = (f"{inbound:.0f} messages received, spool peak {peak_spool / 2**20:.0f} MiB in "
                    f"{distinct} distinct values, queue peak {peak_queue:.0f}")
        problems = []
        # A *frozen* gauge is the defect (KI-38: the control week's spool read one
        # value of 18 432 bytes while 12 755 messages went through it). A bounce
        # variant keeps the queue near-empty by design, so a small spread is right
        # and only a single value means the series is not measuring the disk.
        if inbound > 1000 and distinct < 2:
            problems.append(f"the spool takes {distinct} distinct value over {inbound:.0f} received "
                            "messages: the filesystem does not respond to the mail at all")
        if inbound > 1000 and peak_queue <= 0:
            problems.append("the queue gauge never rises above zero while thousands of messages are "
                            "in flight")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_queue_drains_when_healthy(self, c: Check) -> None:
        """A campaign with no fault queues and then drains"""
        c.category, c.severity = "misleading", "medium"
        queue = self._queue_total()
        age = self._series_any("postfix.qmgr.queue_age_seconds")
        c.expected = ("a backlog that builds during the campaign and is gone by the end of the "
                      "week: a queue that never forms makes 'stuck' unmeasurable")
        c.evidence = [{"query": "postfix.qmgr.messages"},
                      {"query": "postfix.qmgr.queue_age_seconds"}]
        if not queue:
            c.status = "skip"
            c.detail = "no queue series in the capture"
            return
        points = [v for _, v in queue[0].points]
        peak, last = max(points), points[-1]
        c.actual = f"peak {peak:.0f}, last {last:.0f}"
        if peak < 100:
            c.status = "fail"
            c.detail = ("the queue never holds more than a handful of messages, so the control week "
                        "cannot show what a healthy backlog looks like")
            return
        if last > peak * 0.05:
            c.status = "fail"
            c.detail = f"the queue ends at {last:.0f} of a {peak:.0f} peak: a healthy week drains"
            return
        if age and age[0].points:
            last_age = age[0].points[-1][1]
            c.actual += f", queue age ends at {last_age:.0f}s"
            if last_age > 3600:
                c.status = "fail"
                c.detail = "the queue still holds an hour-old message at the end of a healthy week"
                return
        c.status = "pass"

    def check_queue_age_series(self, c: Check) -> None:
        """Queue age exists and grows while the backlog does"""
        c.category, c.severity = "missing_data", "medium"
        age = self._series_any("postfix.qmgr.queue_age_seconds")
        if not age:
            c.status = "fail"
            c.expected = "a gauge holding the age of the oldest deferred message"
            c.actual = "no postfix.qmgr.queue_age_seconds series"
            c.evidence = [{"query": "list_metrics mail01"}]
            c.detail = "a count cannot distinguish a one-second queue from a two-day one"
            return
        points = [p[1] for p in age[0].points]
        c.expected = "the oldest message gets older while the queue never drains"
        c.actual = f"max {max(points):.0f}s, last {points[-1]:.0f}s"
        c.evidence = [{"query": "postfix.qmgr.queue_age_seconds"}]
        rising = max(points) > 3600
        c.status = "pass" if rising else "warn"
        c.detail = "" if rising else "the queue age never exceeds an hour"

    def check_destructive_statement_is_visible(self, c: Check) -> None:
        """A bulk DELETE stands out from ordinary housekeeping"""
        c.category, c.severity = "missing_data", "high"
        rows = self.wh.conn.execute(
            "SELECT t_ns, value FROM metric_points WHERE name = 'db.client.rows_affected_total'"
            " AND labels LIKE '%DELETE%' ORDER BY t_ns").fetchall()
        if not rows:
            c.status = "fail"
            c.expected = "a row count per statement kind, so a bulk DELETE can be alerted on"
            c.actual = "no db.client.rows_affected_total{db.operation.name=\"DELETE\"} series"
            c.evidence = [{"query": 'db.client.rows_affected_total{db.operation.name="DELETE"}'}]
            c.detail = ("the destructive statement is only findable in an audit log line, so no "
                        "alert could have stopped it before the shop died")
            return
        steps = [rows[i][1] - rows[i - 1][1] for i in range(1, len(rows))]
        peak = max(steps, default=0)
        background = max([d for d in steps if 0 < d < 100], default=0)
        c.expected = (f"one statement touches about {exp.SUBSCRIBERS} rows and ordinary "
                      f"housekeeping stays far below it, so a threshold can separate them")
        c.actual = f"largest single step {peak:.0f} rows, ordinary deletes up to {background:.0f}"
        c.evidence = [{"query": 'db.client.rows_affected_total{db.operation.name="DELETE"}'},
                      {"query": '{service_name="postgres"} |= "AUDIT statement executed"'}]
        if peak < exp.SUBSCRIBERS * 0.9:
            c.status = "fail"
            c.detail = "the bulk DELETE is not visible in the row counts"
        elif background and peak < background * 5:
            c.status = "warn"
            c.detail = "the bulk DELETE is not distinct enough from housekeeping to alert on"
        else:
            c.status = "pass"

    def check_ticket_rate_is_observable(self, c: Check) -> None:
        """The helpdesk has a rate, so the detection gap is a number"""
        c.category, c.severity = "missing_data", "medium"
        series = self._series_any("ticketing.tickets.created_total")
        if not series or len(series[0].points) < 10:
            c.status = "fail"
            c.expected = "a ticket counter the human-detection ramp can be measured from"
            c.actual = "ticketing emits logs only"
            c.evidence = [{"query": "list_metrics ticketing"}]
            c.detail = ("without it, 'the machines knew days before the humans did' can only be "
                        "counted by grepping a log stream")
            return
        points = series[0].points
        deltas = [points[i][1] - points[i - 1][1] for i in range(1, len(points))]
        positive = sorted(d for d in deltas if d > 0)
        if not positive:
            c.status = "warn"
            c.actual = "the counter never rises"
            c.detail = "a ticket counter that does not move cannot time the detection gap"
            c.evidence = [{"query": "ticketing.tickets.created_total"}]
            return
        quiet = positive[len(positive) // 2]        # median: the everyday trickle
        peak = positive[-1]
        c.expected = "a visible ramp: the helpdesk notices later and all at once"
        c.actual = f"median {quiet:.0f} tickets/scrape, peak {peak:.0f}"
        c.evidence = [{"query": "ticketing.tickets.created_total"}]
        if quiet <= 0:
            c.status = "warn"
            c.detail = "no everyday ticket trickle at all, so the ramp has no baseline"
            return
        c.status = "pass" if peak >= quiet * 2 else "warn"
        c.detail = "" if peak >= quiet * 2 else \
            "ticket volume never rises above the background rate, so the detection gap has no ramp"

    def check_count_counters_are_integral(self, c: Check) -> None:
        """A counter of discrete things counts whole things"""
        c.category, c.severity = "wrong_data", "medium"
        rows = self.wh.conn.execute(
            "SELECT name, COUNT(*) n FROM metric_points"
            " WHERE mtype = 'sum' AND unit LIKE '{%' AND value != CAST(value AS INTEGER)"
            " GROUP BY name ORDER BY n DESC").fetchall()
        c.expected = "counters with a dimensionless {thing} unit report whole units"
        c.actual = ("; ".join(f"{r[0]}: {r[1]} fractional samples" for r in rows)
                    or "every count of things is an integer")
        c.evidence = [{"query": 'postfix.local.status_total{status="sent"}'},
                      {"query": "newsletter.recipients"},
                      {"query": "shop.orders.completed"}]
        c.status = "fail" if rows else "pass"
        c.detail = "" if not rows else (
            "a message, a recipient or an order arrives one at a time; a fractional total means a "
            "rate was published where a counter belongs, and increase() accumulates the drift")

    def check_slo_budget_is_alive(self, c: Check) -> None:
        """The error budget distinguishes a healthy shop from a burning one"""
        c.category, c.severity = "misleading", "high"
        series = self._series_any("slo.error_budget.remaining")
        if not series or not series[0].points:
            c.status = "fail"
            c.expected = "an error-budget series that is near full when healthy and empty after the outage"
            c.actual = "no slo.error_budget.remaining series"
            c.evidence = [{"query": "list_metrics shop-web"}]
            c.detail = "without it the burn-rate alarm the story describes cannot fire"
            return
        points = series[0].points
        values = [v for _, v in points]
        peak = max(values)
        first_zero = next((ts for ts, v in points if v == 0), None)
        c.expected = ("the budget starts near full and is spent by the outage: a constant 0 is a dead "
                      "signal, not a burnt one")
        c.actual = f"peak {peak:.2f}, {sum(1 for v in values if v == 0)}/{len(values)} samples at 0"
        c.evidence = [{"query": "slo.error_budget.remaining"}]
        if peak < 0.5:
            c.status = "fail"
            c.detail = ("the budget is exhausted from the start, so it cannot separate a healthy period "
                        "from a burning one: the target is tighter than the healthy error rate")
        elif first_zero is None:
            c.status = "warn"
            c.detail = "the outage never spends the budget, so no burn-rate alarm would fire"
        else:
            c.status = "pass"

    def check_attempt_result_ratio(self, c: Check) -> None:
        """Attempts outnumber messages, and the ratio is the retry factor"""
        c.category, c.severity = "wrong_data", "high"
        codes = {"250", "450", "550"}
        attempts = {s.labels.get("code"): s.points[-1][1]
                    for s in self._series_any("smtp.delivery.attempts_total") if s.points}
        results = {s.labels.get("outcome"): s.points[-1][1]
                   for s in self._series_any("smtp.delivery.result_total") if s.points}
        if not attempts or not results:
            c.status = "skip"
            c.detail = "delivery counters missing"
            return
        total_attempts = sum(v for k, v in attempts.items() if k in codes)
        total_messages = sum(results.values())
        ratio = total_attempts / total_messages if total_messages else 0
        c.expected = "attempts > messages during a retry loop"
        c.actual = f"{ratio:.1f} attempts per message ({total_attempts:.0f}/{total_messages:.0f})"
        c.evidence = [{"query": "sum(rate(smtp.delivery.attempts_total[5m]))"},
                      {"query": "sum(rate(smtp.delivery.result_total[5m]))"}]
        c.status = "pass" if ratio >= 2 else "warn"
        c.detail = "" if ratio >= 2 else "the retry ladder is not visible in the counters"

    def check_slo_budget_matches_burn(self, c: Check) -> None:
        """The budget is spent at the burn rate the other gauge reports"""
        c.category, c.severity = "contradiction", "high"
        budget = self._series_any("slo.error_budget.remaining")
        burn = self._series_any("slo.burn_rate")
        c.expected = ("remaining == 1 - burn_rate x covered/window: the two gauges describe one "
                      "error stream, so a week that burns at 0.2 cannot lose a quarter of a "
                      "30-day budget")
        c.evidence = [{"query": "slo.error_budget.remaining"}, {"query": "slo.burn_rate"}]
        if not budget or not burn or not budget[0].points:
            c.status = "skip"
            c.detail = "one of the two SLO series is missing"
            return
        # The window the capture covers, in story time, against the declared 30d.
        covered = min(self.story.story_ns(self.wh.end_ns) / 1e9 / 86400.0, 30.0)
        spent = 1.0 - budget[0].points[-1][1]
        rate = burn[0].points[-1][1] if burn[0].points else 0.0
        # The budget cannot go below zero, so an exhausted budget and a burn rate
        # of 348 agree: both say "spent". Clamping before the comparison keeps the
        # check about contradiction rather than about the floor.
        implied = min(rate * covered / 30.0, 1.0)
        c.actual = (f"budget spent {spent:.1%} over {covered:.1f} story days while burn_rate "
                    f"reads {rate:.2f}, which implies {implied:.1%}")
        # Tolerance is generous because both gauges are shares of a noisy counter:
        # the point is a contradiction of orders of magnitude, not a decimal.
        if implied > 0 and (spent > implied * 4 + 0.05 or spent < implied / 4 - 0.05):
            c.status = "fail"
            c.detail = ("the budget and the burn rate disagree by more than an order of magnitude, "
                        "so an alert on either one fires when the other says everything is fine")
            return
        if spent > implied * 4 + 0.05:
            c.status = "fail"
            c.detail = "the budget is spent far faster than the burn rate can explain"
            return
        c.status = "pass"

    def check_deferred_matches_result(self, c: Check) -> None:
        """The deferred gauge and the deferred outcome describe the same messages"""
        c.category, c.severity = "contradiction", "high"
        gauge = self._series_end("postfix.qmgr.messages") or 0
        # The gauge counts *messages in the deferred queue*, which is a queue of
        # messages waiting for another attempt - it is a stock, and it is small
        # next to the cumulative count of deferrals that have happened. What has to
        # hold is the shape: a capture with transient deferrals cannot report an
        # empty deferred queue, and a capture with a stuck queue cannot report one
        # that drains.
        stuck = self._series_end("smtp.delivery.result_total",
                                 {"outcome": "deferred", "queue": "deferred"}) or 0
        transient = self._series_any("smtp.delivery.result_total",
                                     {"outcome": "deferred", "queue": "incoming"})
        transient_end = transient[0].points[-1][1] if transient and transient[0].points else 0
        gauge_series = self._queue_deferred()
        gauge_points = [v for _, v in gauge_series[0].points] if gauge_series else []
        c.expected = ("a deferred queue that holds what is waiting for another attempt: non-zero "
                      "while transient deferrals are in flight, and tracking the 550-stuck "
                      "population when there is one")
        c.actual = (f"gauge last {gauge:.0f} peak {max(gauge_points, default=0):.0f}, "
                    f"stuck counter {stuck:.0f}, transient deferrals {transient_end:.0f}")
        c.evidence = [{"query": "postfix.qmgr.messages"},
                      {"query": 'smtp.delivery.result_total{outcome="deferred",queue=~"deferred|incoming"}'}]
        if not gauge_points:
            c.status = "skip"
            c.detail = "no deferred queue series"
            return
        peak = max(gauge_points)
        problems = []
        if stuck > 100 and peak < stuck * 0.5:
            problems.append(f"the gauge peaks at {peak:.0f} while {stuck:.0f} messages a permanent "
                            "error stopped: the queue does not show what is stuck in it")
        # The control-week case: 148 transient deferrals passed through and the
        # gauge read zero at every scrape, so a queue-depth alert could never fire.
        if transient_end > 20 and peak <= 0:
            problems.append(f"{transient_end:.0f} messages were deferred transiently and the "
                            "deferred gauge never left zero: no queue-depth alert could fire on "
                            "this week")
        if stuck <= 0 and transient_end <= 0 and peak > 0:
            problems.append(f"the deferred gauge peaks at {peak:.0f} on a capture that deferred "
                            "nothing")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_counter_appears_with_history(self, c: Check) -> None:
        """An enumerated counter reports every value from the first scrape"""
        c.category, c.severity = "wrong_data", "high"
        c.expected = ("the DB row and error families - a fixed enumeration of operations and error "
                      "classes - report every value from the first scrape, with 0 if nothing has "
                      "happened yet, so increase() never starts from an unexplained total")
        c.evidence = [{"query": "db.client.query.errors_total"},
                      {"query": "db.client.rows_affected_total"}]
        first_tick = self.wh.conn.execute("SELECT MIN(t_ns) FROM metric_points").fetchone()[0]
        rows = self.wh.conn.execute(
            "SELECT p.name, p.labels, MIN(p.t_ns), (SELECT value FROM metric_points p2"
            " WHERE p2.name=p.name AND p2.labels=p.labels ORDER BY t_ns LIMIT 1)"
            " FROM metric_points p WHERE p.mtype='sum'"
            " AND p.name IN ('db.client.query.errors_total','db.client.rows_affected_total')"
            " GROUP BY p.name, p.labels").fetchall()
        if not rows:
            c.status = "skip"
            c.detail = "the DB row and error families are missing"
            return
        late = []
        for name, labels, first_ns, first_value in rows:
            if first_ns == first_tick:
                continue
            late.append(f"{name}{{{labels}}} starts at {first_value or 0:.0f}, "
                        f"{self.story.story_ns(first_ns) / 60e9:.0f} story minutes in")
        # Deliberately no generic "begins late" rule: a request counter whose 500
        # series first appears with 66 responses in one outage tick is correct, and
        # a heuristic that flagged it would be a false positive on the very data it
        # is meant to protect. The enumerations above are the part that can be
        # asserted without guessing.
        problems = []
        if late:
            problems.append("enumerated families that appear only once something happened: "
                            + "; ".join(late[:3]))
        c.actual = ("; ".join(problems) if problems else
                    f"{len(rows)} enumerated series, all present from the first scrape")
        c.status = "fail" if problems else "pass"
        c.detail = ("a cumulative series with no history before its first point has a first value "
                    "nobody measured, and every increase() derived from it is wrong"
                    if problems else "")

    def check_no_duplicate_samples(self, c: Check) -> None:
        """No two samples share a series and a timestamp"""
        c.category, c.severity = "wrong_data", "high"
        row = self.wh.conn.execute(
            # service is part of the series identity (Prometheus: job/instance),
            # so two tiers reporting the same route are not duplicates.
            "SELECT COUNT(*) FROM (SELECT service, name, labels, t_ns, COUNT(*) n"
            " FROM metric_points GROUP BY service, name, labels, t_ns HAVING n > 1)").fetchone()
        c.expected = "one sample per series per timestamp"
        c.actual = f"{row[0]} duplicated (series,timestamp) pairs"
        c.evidence = [{"query": "query_metric(...) around a duplicated timestamp"}]
        c.status = "fail" if row[0] else "pass"
        c.detail = "" if not row[0] else "duplicates make every rate() ambiguous"

    def check_no_future_timestamps(self, c: Check) -> None:
        """No record claims a time after the capture ends"""
        c.category, c.severity = "unrealistic", "high"
        later = self.wh.conn.execute(
            "SELECT COUNT(*) FROM metric_points WHERE t_ns > ?", (self.wh.end_ns,)).fetchone()[0]
        c.expected = "nothing is timestamped after the data ends"
        c.actual = f"{later} metric points after data_end"
        c.evidence = [{"query": "describe_dataset"}]
        c.status = "fail" if later else "pass"
        c.detail = "" if not later else "a live-looking run must never emit from the future"

    def check_span_parenting(self, c: Check) -> None:
        """Every child span sits inside its parent"""
        c.category, c.severity = "wrong_data", "high"
        bad = self.wh.conn.execute(
            "SELECT COUNT(*) FROM spans child JOIN spans parent"
            " ON child.trace_id = parent.trace_id AND child.parent_id = parent.span_id"
            " WHERE child.start_ns < parent.start_ns OR child.end_ns > parent.end_ns").fetchone()[0]
        total = self.wh.conn.execute("SELECT COUNT(*) FROM spans").fetchone()[0]
        c.expected = "parent.start <= child.start and child.end <= parent.end"
        c.actual = f"{bad} violations out of {total} spans"
        c.evidence = [{"query": "get_trace(<id>)"}]
        c.status = "fail" if bad else "pass"
        c.detail = "" if not bad else "a trace with impossible nesting cannot be trusted"

    def check_trace_roots(self, c: Check) -> None:
        """Every trace has exactly one root span"""
        c.category, c.severity = "wrong_data", "medium"
        rows = self.wh.conn.execute(
            "SELECT trace_id, SUM(CASE WHEN parent_id='' OR parent_id IS NULL THEN 1 ELSE 0 END)"
            " FROM spans GROUP BY trace_id HAVING SUM(CASE WHEN parent_id='' OR parent_id IS NULL"
            " THEN 1 ELSE 0 END) != 1 LIMIT 10").fetchall()
        c.expected = "one root per trace"
        c.actual = f"{len(rows)} traces with != 1 root"
        c.evidence = [{"query": "search_traces(...) then get_trace(...)"}]
        c.status = "fail" if rows else "pass"
        c.detail = "" if not rows else f"examples: {[r[0] for r in rows[:3]]}"

    def check_log_trace_references(self, c: Check) -> None:
        """A log line with a trace id points at a span that exists"""
        c.category, c.severity = "wrong_data", "high"
        bad = self.wh.conn.execute(
            "SELECT COUNT(*) FROM logs l WHERE l.trace_id != '' AND NOT EXISTS"
            " (SELECT 1 FROM spans s WHERE s.trace_id = l.trace_id)").fetchone()[0]
        with_id = self.wh.conn.execute(
            "SELECT COUNT(*) FROM logs WHERE trace_id != ''").fetchone()[0]
        c.expected = "every correlated log line resolves to a trace"
        c.actual = f"{bad} of {with_id} correlated lines dangle"
        c.evidence = [{"query": '{service_name="shop-api"} |= "pq:"'}]
        c.status = "fail" if bad else "pass"
        c.detail = "" if not bad else "a dangling trace id is worse than no trace id"

    def check_business_reset(self, c: Check) -> None:
        """The restore resets the order counter exactly once"""
        c.category, c.severity = "wrong_data", "high"
        rows = self.wh.conn.execute(
            "SELECT t_ns, value FROM metric_points WHERE name='shop.orders.completed'"
            " ORDER BY t_ns").fetchall()
        drops = []
        for (t_a, v_a), (t_b, v_b) in zip(rows, rows[1:]):
            if v_b < v_a - 1e-9:
                drops.append((t_b, v_a, v_b))
        c.expected = "exactly one reset, at the restore"
        c.actual = f"{len(drops)} resets" + (
            f", largest {drops[0][1]:.0f} -> {drops[0][2]:.0f}" if drops else "")
        c.evidence = [{"query": "resets(shop.orders.completed[6h])"},
                      {"query": "shop.orders.completed"}]
        c.status = "pass" if len(drops) == 1 else ("fail" if not drops else "warn")
        if not drops:
            c.detail = "the data-loss proof the exercise relies on is missing"
        elif len(drops) > 1:
            c.detail = "more than one reset makes the counter look unreliable"
        else:
            c.detail = f"reset at story minute {self.story.story_ns(drops[0][0]) / 60e9:.0f}"

    # =====================================================================
    # realism
    # =====================================================================
    def check_fd_pressure_direction(self, c: Check) -> None:
        """File descriptors tighten as the spool fills, and the count looks measured"""
        c.category, c.severity = "unrealistic", "medium"
        # Postfix's own table, not the exporter's: node_exporter reports the
        # descriptors of the process it *is*, so the pressure that matters is the
        # one a process collector on the MTA reports.
        fds = self._series_any("postfix.process.open_fds", {"postfix.process": "qmgr"})
        spool = self._series_any("postfix.qmgr.spool_used_bytes")
        if not fds or not spool:
            c.status = "skip"
            c.detail = "one of the series is missing"
            return
        points = fds[0].points
        first, last = points[0][1], points[-1][1]
        values = [v for _, v in points]
        distinct = len(set(values))
        # The direction is the defect this check was written for. The second
        # condition exists because the first version passed a series that was a
        # straight line drawn from the queue depth: a measurement takes many
        # values and moves around its trend, a formula takes a few and does not.
        c.expected = ("open fds rise or stay flat while the queue backs up, with the "
                      "scatter of a real process")
        c.actual = f"{first:.0f} -> {last:.0f} in {len(points)} samples, {distinct} distinct values"
        c.evidence = [{"query": 'postfix.process.open_fds{postfix.process="qmgr"}'},
                      {"query": "postfix.qmgr.spool_used_bytes"}]
        problems = []
        if last < first:
            problems.append("descriptor count falls as pressure rises, which no exporter would report")
        if distinct < max(12, len(points) // 6):
            problems.append(f"only {distinct} distinct values in {len(points)} samples: "
                            "the series reads as a formula, not as a measurement")
        c.status = "fail" if last < first else ("warn" if problems else "pass")
        c.detail = "; ".join(problems)

    def check_cpu_slope(self, c: Check) -> None:
        """The CPU counter advances no faster than the cores that produce it"""
        c.category, c.severity = "wrong_data", "high"
        series = self._series_any("node_cpu_seconds_total")
        if not series:
            c.status = "skip"
            c.detail = "no CPU series in the capture"
            return
        cpus = {s.labels.get("cpu", "") for s in series}
        n = max(1, len(cpus))
        c.expected = (f"at most {n} CPU-seconds per elapsed second across {n} cores, and cores that "
                      "do measurably different amounts of work")
        c.evidence = [{"query": "node_cpu_seconds_total"},
                      {"query": "node_cpu_utilization_ratio"}]
        problems: list[str] = []

        # The counter accumulates *story* seconds, so it is measured against the
        # story clock: a 45-minute replay of four days covers twenty-something
        # story seconds per wall second, and dividing by wall time is what made an
        # honest counter look like it was running on three thousand cores.
        first_t = min(p[0] for s in series for p in s.points)
        last_t = max(p[0] for s in series for p in s.points)
        story_total = (self.story.story_ns(last_t) - self.story.story_ns(first_t)) / 1e9
        grown = 0.0
        for s in series:
            if len(s.points) >= 2:
                grown += s.points[-1][1] - s.points[0][1]
        # One world step of slack: the integrator moves in whole story minutes, so
        # a counter can be up to a minute ahead of the instant a sample names.
        bound = n * (story_total + 60)
        if story_total > 0 and grown > bound * 1.02:
            problems.append(f"{grown / max(story_total, 1):.1f} cores' worth of CPU accumulated "
                            f"over {story_total / 3600:.1f} story hours: {n} cores cannot report "
                            "that many seconds")

        # A local slope over a run of samples, so one tick's granularity cannot
        # trip the check, and a genuine factor-of-twenty error still does.
        lag = 8
        worst = (0.0, "")
        for s in series:
            for i in range(len(s.points) - lag):
                t1, v1 = s.points[i]
                t2, v2 = s.points[i + lag]
                story_dt = (self.story.story_ns(t2) - self.story.story_ns(t1)) / 1e9
                if story_dt < 300:      # inside a collapsed phase, or a partial step
                    continue
                cores = (v2 - v1) / (story_dt + 60)
                if cores > worst[0]:
                    worst = (cores, s.labels.get("mode", ""))
        if worst[0] > 1.05:
            problems.append(f"a single core reports {worst[0]:.2f} CPU-seconds per second in "
                            f"mode={worst[1] or 'n/a'}")

        # Lockstep cores are the other half of the tell: one aggregate value
        # divided by the CPU count produces four identical curves.
        by_mode: dict[str, dict[str, list[float]]] = {}
        for s in series:
            by_mode.setdefault(s.labels.get("mode", ""), {})[s.labels.get("cpu", "")] = \
                [v for _, v in s.points]
        # A mode that is uniformly zero (steal on a quiet host) is not evidence of
        # anything; the tell is four *moving* curves that are the same curve.
        identical = [mode for mode, per_cpu in by_mode.items()
                     if len(per_cpu) > 1
                     and len({tuple(v) for v in per_cpu.values()}) == 1
                     and len(set(next(iter(per_cpu.values())))) > 1]
        if identical:
            problems.append("every core reports the same value in mode "
                            + ", ".join(sorted(identical)) + ", which no host does")

        # The scale-invariant reading has to exist and agree with the counter,
        # because in a compressed replay it is the only one a rate can be read off.
        ratio = self._series_any("node_cpu_utilization_ratio")
        if ratio:
            per_time: dict[int, float] = {}
            for s in ratio:
                for t, v in s.points:
                    per_time[t] = per_time.get(t, 0.0) + v
            worst_sum = max(per_time.values()) if per_time else 0.0
            if abs(worst_sum - 1.0) > 0.05:
                problems.append(f"node_cpu_utilization_ratio sums to {worst_sum:.2f} instead of 1")
        else:
            problems.append("no node_cpu_utilization_ratio: in a compressed replay nothing states "
                            "CPU usage in a scale-independent way")

        c.actual = (f"{len(series)} series over {n} cores; "
                    f"{grown / max(story_total, 1):.2f} core-seconds per story second overall, "
                    f"worst local slope {worst[0]:.2f} in mode={worst[1] or 'n/a'}"
                    + (f"; lockstep modes: {', '.join(sorted(identical))}" if identical else ""))
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_cpu_modes(self, c: Check) -> None:
        """The CPU modes say whether the host computes or waits for the disk"""
        c.category, c.severity = "unrealistic", "medium"
        series = self._series_any("node_cpu_seconds_total")
        modes = {s.labels.get("mode", "") for s in series}
        expected_modes = {"user", "nice", "system", "idle", "iowait", "irq", "softirq", "steal"}
        missing = sorted(expected_modes - modes)
        c.expected = ("every mode node_exporter reports, with iowait dominating the spool rewrite "
                      "because the incident is I/O bound")
        c.evidence = [{"query": "list_label_values(node_cpu_seconds_total, mode)"},
                      {"query": "node_cpu_utilization_ratio"}]
        if not series:
            c.status = "skip"
            c.detail = "no CPU series in the capture"
            return
        problems = []
        if missing:
            problems.append("missing modes: " + ", ".join(missing)
                            + ("; without idle the counter cannot be turned into a utilisation"
                               if "idle" in missing else "")
                            + ("; without iowait 'busy' and 'waiting on the disk' are the same number"
                               if "iowait" in missing else ""))
        # At the busiest interval, iowait has to beat user: a spool rewrite is I/O
        # bound, and a chart where user time leads sends a reader to the CPU.
        by_mode: dict[str, dict[str, list[tuple[int, float]]]] = {}
        for s in series:
            by_mode.setdefault(s.labels.get("mode", ""), {})[s.labels.get("cpu", "")] = s.points
        idle = by_mode.get("idle", {}).get("0") or next(iter(by_mode.get("idle", {}).values()), [])
        iowait = by_mode.get("iowait", {}).get("0") or next(iter(by_mode.get("iowait", {}).values()), [])
        user = by_mode.get("user", {}).get("0") or next(iter(by_mode.get("user", {}).values()), [])
        detail = ""
        if len(idle) > 2 and len(iowait) == len(idle) and len(user) == len(idle):
            busiest = min(range(1, len(idle)), key=lambda i: idle[i][1] - idle[i - 1][1])
            d_iowait = iowait[busiest][1] - iowait[busiest - 1][1]
            d_user = user[busiest][1] - user[busiest - 1][1]
            detail = f"busiest interval: iowait {d_iowait:.2f}s vs user {d_user:.2f}s"
            if d_iowait > 0 and d_user > 0 and d_iowait < d_user:
                problems.append(f"user time leads iowait at the busiest interval ({d_user:.2f}s vs "
                                f"{d_iowait:.2f}s): a disk-bound rewrite reported as a CPU problem")
        c.actual = f"{len(modes)} modes ({', '.join(sorted(modes))})" + (f"; {detail}" if detail else "")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_duration_scale(self, c: Check) -> None:
        """A duration quoted in a log and the span of the same event agree once scaled"""
        c.category, c.severity = "contradiction", "low"
        line = self._first_log('{service_name="newsletter-worker"} |= "Test send to self: OK"')
        spans = self._spans(service="newsletter-worker", name="newsletter test send")["spans"]
        c.evidence = [{"query": '{service_name="newsletter-worker"} |= "Test send to self"'},
                      {"query": 'search_traces(service="newsletter-worker", name="newsletter test send")'}]
        if not line or not spans:
            c.status = "skip"
            c.detail = "the test send is not in the capture"
            return
        match = re.search(r"in ([0-9.]+)s", line["body"])
        if not match:
            c.status = "skip"
            c.detail = "the log line quotes no duration"
            return
        story_s = float(match.group(1))
        span_s = spans[0]["duration_ms"] / 1000.0
        expected = story_s / self.story_scale if self.story_scale else span_s
        c.expected = (f"the span lasts {story_s:.1f}s of story time / {self.story_scale:.1f}x "
                      f"compression = {expected:.2f}s")
        c.actual = f"log {story_s:.1f}s, span {span_s:.2f}s"
        c.status = "pass" if abs(span_s - expected) <= max(0.05, expected * 0.25) else "fail"
        if c.status == "fail":
            c.detail = "the log and the span of the same send describe different durations"

    def check_message_id_namespace(self, c: Check) -> None:
        """Message-IDs name the message, not the campaign that happens to be running"""
        c.category, c.severity = "misleading", "medium"
        res = self.view.logs.search('{service_name="mail-relay"}', self.wh.start_ns,
                                    self.wh.end_ns, limit=self.view.limits.max_log_lines)
        messages = [l["attributes"] for l in res["lines"]
                    if l.get("attributes", {}).get("email.message_id")]
        c.expected = ("one Message-ID per message, namespaced by its kind; the newsletter "
                      f"campaign id ({exp.NEWSLETTER_ID}) belongs to campaign mail only")
        c.actual = f"{len(messages)} relay messages with an id"
        c.evidence = [{"query": '{service_name="mail-relay"}'},
                      {"query": "list_label_values(email.message_id)"}]
        if not messages:
            c.status = "skip"
            c.detail = "no relay Message-IDs in the capture"
            return
        # A shared namespace is what makes a grep for the campaign return every
        # order confirmation, and dates the campaign from the first of them.
        bad = [m for m in messages
               if m.get("email.kind") != "newsletter"
               and exp.NEWSLETTER_ID in m.get("email.message_id", "")]
        if bad:
            c.status = "fail"
            c.detail = (f"{len(bad)} relay messages borrow the campaign id, e.g. "
                        f"{bad[0]['email.kind']}: {bad[0]['email.message_id']}")
        else:
            c.status = "pass"
            c.detail = ""

    def check_disclosure_is_alertable(self, c: Check) -> None:
        """The To:-header disclosure is a series an alert rule can select"""
        c.category, c.severity = "missing_data", "medium"
        series = self._series_any("newsletter.message.header_recipients")
        mode = self._axis("recipient_disclosure") or "to_field"
        c.expected = ("a gauge carrying the addresses in the To: header, labelled by "
                      "newsletter.mode, so a rule can fire on a bulk disclosure")
        c.evidence = [{"query": "newsletter.message.header_recipients"},
                      {"query": 'newsletter.message.header_recipients{newsletter.mode="to_field"}'}]
        if not series:
            c.status = "fail"
            c.actual = "no series"
            c.detail = ("the disclosure exists only as a span attribute; span attributes "
                        "cannot be alerted on")
            return
        peak = max((v for s in series for _, v in s.points), default=0)
        modes = {s.labels.get("newsletter.mode") for s in series}
        c.actual = f"peak {peak:.0f}, modes {sorted(m for m in modes if m)}"
        problems = []
        if mode not in modes:
            problems.append(f"no series labelled newsletter.mode={mode}")
        if mode == "to_field" and peak < exp.SUBSCRIBERS:
            problems.append(f"the bulk message never shows more than {peak:.0f} header recipients")
        if mode != "to_field" and peak != 1:
            problems.append(f"a per-recipient variant shows {peak:.0f} addresses in one To: header")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_postgres_aftermath(self, c: Check) -> None:
        """The database log explains the outage it is at the centre of"""
        c.category, c.severity = "missing_data", "medium"
        total = self._log_count('{service_name="postgres"}')
        statement = self._log_count('{service_name="postgres"} |= "duration: "')
        lock = self._log_count('{service_name="postgres"} |= "still waiting for"')
        c.expected = ("the audit line for the destructive statement, a lock wait when it "
                      "takes the table, and statement timings once the pool saturates")
        c.actual = f"{total} lines, {statement} with a duration, {lock} lock waits"
        c.evidence = [{"query": '{service_name="postgres"} |= "still waiting for"'},
                      {"query": '{service_name="postgres"} |= "duration: "'}]
        problems = []
        if statement == 0:
            problems.append("no statement duration: the slow query that saturates the pool is invisible")
        if lock == 0:
            problems.append("no lock wait: the DELETE's lock is not visible")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_baseline_500s(self, c: Check) -> None:
        """Healthy sporadic 500s exist and are an order below the outage"""
        c.category, c.severity = "misleading", "low"
        query = '{service_name="shop-api", severity="ERROR"}'
        audit = self._first_log('{service_name="postgres"} |= "AUDIT statement executed"')
        onset = timeutil.parse_ns(audit["time"]) if audit else self.wh.end_ns
        healthy = self.view.logs.search(query, self.wh.start_ns, onset, limit=1)["matched"]
        outage = self.view.logs.search(query, onset, self.wh.end_ns, limit=1)["matched"]
        healthy_min = max(1.0, self.story_gap_minutes(self.wh.start_ns, onset))
        outage_min = max(1.0, self.story_gap_minutes(onset, self.wh.end_ns))
        c.expected = ("sporadic dependency 500s during the healthy baseline, an order of "
                      "magnitude rarer than during the outage, so 'first ERROR line' dates "
                      "nothing")
        c.actual = (f"{healthy:.0f} before the destructive statement "
                    f"({healthy / healthy_min:.2f}/story-min), {outage:.0f} after "
                    f"({outage / outage_min:.2f}/story-min)")
        c.evidence = [{"query": query}]
        problems = []
        healthy_rate = healthy / healthy_min
        outage_rate = outage / outage_min
        if healthy == 0:
            problems.append("a healthy shop never fails, which makes error logging a perfect "
                            "outage detector")
        elif outage and outage_rate < 5 * healthy_rate:
            problems.append("the outage does not stand out from baseline noise in the log: "
                            "a threshold tuned on the baseline would never fire")
        c.status = "warn" if problems else "pass"
        c.detail = "; ".join(problems)
        if not problems:
            c.detail = ("baseline noise is sparse and the outage is two orders of magnitude "
                        "denser, so log density separates them even though the first ERROR "
                        "line does not")

    def check_control_week_is_quiet(self, c: Check) -> None:
        """A capture with no fault contains no incident artefacts"""
        c.category, c.severity = "contradiction", "high"
        failed = [s for s in self._spans(service="delivery", status="error")["spans"]]
        failures = self._series_end("delivery.build.failures") or 0
        restore = self._log_count('{service_name="postgres"} |= "Restore from backup"')
        audit = self._log_count('{service_name="postgres"} |= "AUDIT statement executed"')
        c.expected = ("no failed pipeline, no deploy-failure counter, no destructive statement "
                      "and no restore: nothing broke, so nothing broke")
        c.actual = (f"{len(failed)} failed pipelines, build.failures={failures:.0f}, "
                    f"{audit} audit lines, {restore} restore lines")
        c.evidence = [{"query": 'search_traces(service="delivery", status="error")'},
                      {"query": "delivery.build.failures"}]
        problems = []
        if failed:
            problems.append("failed pipelines: " + ", ".join(sorted({s["name"] for s in failed})))
        if failures:
            problems.append("delivery.build.failures is non-zero")
        if audit or restore:
            problems.append("the response to an outage is present")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_restart_is_observable(self, c: Check) -> None:
        """A restart is visible in the process age, not only in one log line"""
        c.category, c.severity = "missing_data", "medium"
        series = self._series_any("postfix.process.uptime_seconds",
                                  {"postfix.process": "master"})
        c.expected = ("a process age that falls to zero exactly once, at the maintenance "
                      "restart, and climbs again afterwards")
        c.evidence = [{"query": 'postfix.process.uptime_seconds{postfix.process="master"}'},
                      {"query": '{service_name="mail01"} |= "restart requested"'}]
        if not series:
            c.status = "skip"
            c.detail = "no process-age series in the capture"
            return
        points = series[0].points
        resets = [(t, v) for (t, v), (_pt, pv) in zip(points[1:], points) if v < pv]
        c.actual = (f"{len(points)} samples, {len(resets)} resets"
                    + (f"; first at story minute {self.story.story_ns(resets[0][0]) / 60e9:.0f}"
                       if resets else ""))
        problems = []
        if not resets:
            problems.append("the process age never falls, so the restart the story depends on leaves "
                            "no metric trace at all")
        elif len(resets) > 1:
            problems.append(f"{len(resets)} resets make 'the process restarted' unreadable")
        elif resets[0][1] > 3600:
            problems.append(f"the age falls to {resets[0][1]:.0f}s, which is not a fresh process")
        elif points[-1][1] <= points[-2][1]:
            problems.append("the age does not climb after the reset, so the series looks dead")
        line = self._first_log('{service_name="mail01"} |= "restart requested"')
        if line and resets:
            log_ns = timeutil.parse_ns(line["time"])
            drift = abs(self.story.story_ns(log_ns) - self.story.story_ns(resets[0][0])) / 60e9
            if drift > 30:
                problems.append(f"the metric reset and the log line are {drift:.0f} story minutes "
                                "apart, so they describe different restarts")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_provider_classes_are_distinguishable(self, c: Check) -> None:
        """A hard block and a greylist are different events, not one aggregate rate"""
        c.category, c.severity = "missing_data", "high"
        att = self._series_any("smtp.delivery.provider_attempts_total")
        if self._series_any("smtp.delivery.provider_permfail_total"):
            att = att or self._series_any("smtp.delivery.provider_permfail_total")
        c.expected = ("per-provider-class attempt, permfail and tempfail series, so a 4xx that "
                      "means 'come back later' cannot be read as reputation damage and a "
                      "greylisting receiver is not averaged into a hard block")
        c.evidence = [{"query": "smtp.delivery.provider_attempts_total"},
                      {"query": "smtp.delivery.provider_tempfail_total"},
                      {"query": "smtp.delivery.provider_permfail_total"}]
        if not att:
            c.status = "fail"
            c.actual = "no provider-class series at all"
            c.detail = ("the delivery counters carry one aggregate rate, so 'which provider is "
                        "refusing us, and is it a block or a greylist' is unanswerable")
            return
        classes = sorted({s.labels.get("provider.class", "") for s in att})
        temp_any = sum(
            (self._series_end("smtp.delivery.provider_tempfail_total",
                              {"provider.class": c}) or 0)
            for c in classes)
        perm = self._series_any("smtp.delivery.provider_permfail_total")
        per_class = {s.labels.get("provider.class", ""): s.points[-1][1]
                     for s in perm if s.points}
        c.actual = (f"classes {classes}; 4xx {temp_any:.0f}; "
                    f"permfail {per_class}")
        problems = []
        if len(classes) < 2:
            problems.append(f"only the class {classes} exists, so there is nothing to tell apart")
        # Any class can hold a first contact: a blocking greylister holds and then
        # refuses, an accepting receiver holds and then delivers. What matters is
        # that *some* 4xx is counted separately from the permanent failures, with
        # the class that sent it - that is the counter-example to "every 4xx is
        # reputation", and without it the lesson has nothing to stand on.
        if temp_any <= 0:
            problems.append("no 4xx is attributed to any provider class, so the counter-example "
                            "to 'every 4xx is reputation' is missing")
        # The two blocking classes must differ, or the split is decoration: a
        # greylister answers 4xx on the first contact and the hard blocker never
        # does, so their permfail shares cannot be equal.
        # Only meaningful when something was actually refused: in a week with no
        # blocking every share is zero and they are trivially "identical".
        if len(per_class) >= 2 and temp_any > 0 and sum(per_class.values()) > 0:
            shares = {k: v / max(1.0, sum(per_class.values())) for k, v in per_class.items()}
            spread = max(shares.values()) - min(shares.values())
            if spread < 0.05:
                problems.append("every blocking provider rejects the same share of its attempts, "
                                "so the classes describe identical receivers")
        # The classes have to reconcile with the aggregate they split: the sum of
        # the permanent failures is attempts_total{code="550"}. Two numbers for one
        # event is the defect a split invites, and reconciling them is the exercise.
        by_code = self._series_end("smtp.delivery.attempts_total", {"code": "550"})
        if by_code is not None and per_class:
            total = sum(per_class.values())
            if abs(total - by_code) > max(2.0, by_code * 0.02):
                problems.append(f"the classes sum to {total:.0f} permanent failures while "
                                f"attempts_total{{code=\"550\"}} says {by_code:.0f}")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_tempfail_has_log_evidence(self, c: Check) -> None:
        """Every 4xx the counter reports has a line that says who said it"""
        c.category, c.severity = "contradiction", "high"
        temp = self._series_end("smtp.delivery.provider_tempfail_total",
                               {"provider.class": "greylist"}) or 0
        grey = self._log_count('{service_name="mail01"} |~ "4\\.2\\.0|Greylisted"')
        c.expected = "a 4xx in the counters is also a 4xx in the log, with the host and the DSN"
        c.evidence = [{"query": "smtp.delivery.provider_tempfail_total"},
                      {"query": '{service_name="mail01"} |~ "Greylisted"'}]
        c.actual = f"counter {temp:.0f}, log lines {grey}"
        if temp <= 0:
            c.status = "skip"
            c.detail = "no transient provider failures in this capture"
            return
        # Matching counts exactly is impossible: the log is sampled by --volume and
        # thinned by a stride. Zero evidence for a non-zero counter is the defect.
        c.status = "pass" if grey > 0 else "fail"
        c.detail = "" if grey else (
            "a counter reports 4xx answers that no log line explains, and the honest reading of "
            "an unexplained 4xx is 'we are blacklisted'")

    def check_queue_split_partitions(self, c: Check) -> None:
        """The queue splits by name and the parts add up to the whole"""
        c.category, c.severity = "contradiction", "high"
        rows = self.wh.conn.execute(
            "SELECT labels, value FROM metric_points WHERE name = 'postfix.qmgr.messages'"
            " AND labels LIKE '%queue%'").fetchall()
        c.expected = ("postfix.qmgr.messages carries mailq's own split (active, deferred, "
                      "incoming) and the parts never exceed the unlabelled total")
        c.evidence = [{"query": "postfix.qmgr.messages"},
                      {"query": 'postfix.qmgr.messages{queue="deferred"}'}]
        queues = {json.loads(labels or "{}").get("queue") for labels, _ in rows}
        queues.discard(None)
        total = self._series_any("postfix.qmgr.messages")
        unlabelled = [s for s in total if not s.labels.get("queue")]
        c.actual = f"queue names {sorted(queues)}"
        problems = []
        if not queues:
            problems.append("no queue-name dimension: 'the queue is 6 600' cannot be turned into "
                            "'is it stuck or moving'")
        if {"active", "deferred"} - queues:
            problems.append("missing " + ", ".join(sorted({"active", "deferred"} - queues)))
        if unlabelled:
            by_time: dict[int, dict[str, float]] = {}
            for s in total:
                q = s.labels.get("queue")
                for t, v in s.points:
                    by_time.setdefault(t, {})[q or "_total"] = v
            over = [t for t, d in by_time.items()
                    if "_total" in d and
                    d.get("active", 0) + d.get("deferred", 0) + d.get("incoming", 0) > d["_total"] + 1]
            if over:
                problems.append(f"the split exceeds the total at {len(over)} timestamps")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_acceptance_streams_are_split(self, c: Check) -> None:
        """Submission and inbound mail are different streams on the same server"""
        c.category, c.severity = "missing_data", "high"
        series = self._series_any("postfix.smtpd.messages_received_total")
        origins = {s.labels.get("origin", "") for s in series}
        c.expected = ("the accepted messages split by origin - submission (the shop's relay) vs "
                      "inbound (the outside world) - and the parts sum to the total, so a "
                      "delivery change can be attributed to the stream it broke")
        c.evidence = [{"query": 'postfix.smtpd.messages_received_total{origin="submission"}'},
                      {"query": 'postfix.smtpd.messages_received_total{origin="inbound"}'}]
        c.actual = f"origins {sorted(origins)}"
        problems = []
        if not {"submission", "inbound"} <= origins:
            problems.append("no submission/inbound split: a policy change aimed at the campaign "
                            "cannot be shown to starve the shop's own mail")
        # The partition, exactly like the queue split.
        by_time: dict[int, dict[str, float]] = {}
        for s in series:
            o = s.labels.get("origin", "")
            for t, v in s.points:
                by_time.setdefault(t, {})[o] = v
        skew = [t for t, d in by_time.items()
                if "all" in d and abs(d.get("submission", 0) + d.get("inbound", 0) - d["all"]) > 2]
        if skew:
            problems.append(f"the two origins do not sum to the total at {len(skew)} timestamps")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_golden_signals_per_tier(self, c: Check) -> None:
        """Every HTTP tier exports latency, errors, traffic and saturation"""
        c.category, c.severity = "missing_data", "high"
        tiers = sorted({r["service"] for r in self.view.metrics.metrics()
                        if r["name"] == "http.server.request.duration"})
        c.expected = ("the semconv pair plus active_requests on every service that answers a "
                      "request, so the four golden signals can be read for it and not inferred "
                      "from a neighbour")
        c.evidence = [{"query": "http.server.request.duration"},
                      {"query": "http.server.request.count"},
                      {"query": "http.server.active_requests"}]
        # `shop-web` is the front door and `delivery` is CI; everything in the
        # request path between them answers HTTP and has to be measurable.
        expected = {"shop-web", "shop-api", "catalog", "cart", "checkout", "customer-account"}
        missing = sorted(expected - set(tiers))
        problems = []
        if missing:
            problems.append("tiers with no server-side golden signals: " + ", ".join(missing))
        # Errors: the status code has to be a dimension, not a separate family
        # nobody joins.
        dur_labels = {r["label"] for r in self.view.metrics.labels("http.server.request.duration")}
        if "http.response.status_code" not in dur_labels:
            problems.append("the latency histogram carries no status code, so a slow failure and "
                            "a slow success are the same series")
        c.actual = f"{len(tiers)} tiers export the pair: {', '.join(tiers) or 'none'}"
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_failure_has_a_denominator(self, c: Check) -> None:
        """Every failure counter has an attempt counter to be a rate of"""
        c.category, c.severity = "missing_data", "medium"
        pairs = [
            ("dovecot.imap.login.failures", "dovecot.imap.login.attempts"),
            ("customer.account.login.failures", "customer.account.login.attempts"),
        ]
        c.expected = ("each failure counter is accompanied by the attempts it is a share of, so "
                      "the failure *rate* can rise while the volume falls")
        c.evidence = [{"query": "customer.account.login.attempts"},
                      {"query": "customer.account.login.failures"}]
        rows = []
        problems = []
        for failure, attempts in pairs:
            f = self._series_end(failure)
            a = self._series_end(attempts)
            if f is None:
                continue  # absence is the other check's business
            rows.append(f"{failure.split('.')[0]}: {f:.0f}/{a or 0}")
            if not a:
                problems.append(f"{failure} has no attempt denominator")
            elif f > a:
                problems.append(f"{failure} ({f:.0f}) exceeds its attempts ({a:.0f})")
        if not rows:
            c.status = "skip"
            c.detail = "no login-failure counter in the capture"
            return
        c.actual = "; ".join(rows)
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems)

    def check_login_failures_track_the_mail_outage(self, c: Check) -> None:
        """Sign-in failures climb while reset mail cannot be delivered"""
        c.category, c.severity = "misleading", "medium"
        failures = self._series_any("customer.account.login.failures")
        resets = self._series_any("customer.account.password_reset.requested")
        c.expected = ("the account area is the customer-side face of the mail outage: while reset "
                      "mail cannot be delivered, the sign-in failure rate rises and reset requests "
                      "rise with it")
        c.evidence = [{"query": "customer.account.login.failures"},
                      {"query": "customer.account.password_reset.requested"},
                      {"query": "messaging.client.messages.sent"}]
        if not failures or not resets:
            c.status = "skip"
            c.detail = "the account-area counters are missing"
            return
        fp = [v for _, v in failures[0].points]
        rp = [v for _, v in resets[0].points]
        if len(fp) < 20:
            c.status = "skip"
            c.detail = "not enough samples to form a rate"
            return
        # First and last thirds, so a single tick cannot decide it.
        n = len(fp) // 3
        early = (fp[n] - fp[0]) / max(n, 1)
        late = (fp[-1] - fp[-n]) / max(n, 1)
        c.actual = (f"sign-in failures per sample {early:.3f} -> {late:.3f}; "
                    f"reset requests total {rp[-1]:.0f}")
        # The escalated rate is a design choice for the degraded phase; a capture
        # that never degrades (the control week) is not a defect.
        relay = self._series_any("messaging.client.messages.sent")
        if not relay or (self._series_end("messaging.client.messages.sent",
                                          {"smtp.outcome": "rejected"}) or 0) <= 0:
            c.status = "skip"
            c.detail = "the relay never rejects, so nothing degrades the account experience"
            return
        c.status = "pass" if late > early * 1.5 else "warn"
        c.detail = "" if c.status == "pass" else (
            "the sign-in failure rate does not move while reset mail is undeliverable, so the "
            "customer-side face of the incident is invisible")

    def check_cluster_identity(self, c: Check) -> None:
        """The shop runs in a cluster, and the data says which pod and node"""
        c.category, c.severity = "semconv", "medium"
        c.expected = ("k8s.namespace.name / pod / node on every pod-shaped signal, with "
                      "service.instance.id equal to the pod name - and no pod for the mail host "
                      "or the bought helpdesk")
        c.evidence = [{"query": "describe_dataset"}, {"query": "container.cpu.usage"},
                      {"query": "kube.pod.start_time"}]
        keys = ('k8s.namespace.name', 'k8s.pod.name', 'k8s.node.name', 'k8s.container.name')
        rows = self.wh.conn.execute(
            "SELECT service, resource FROM metric_points"
            " WHERE name = 'container.cpu.usage' GROUP BY service, resource").fetchall()
        if not rows:
            c.status = "fail"
            c.actual = "no container.cpu.usage: the cluster layer is missing entirely"
            c.detail = ("the deploy log runs `kubectl -n shop` and the rollout reports pods, so a "
                        "dataset with no k8s.* attribute describes a cluster that does not exist")
            return
        problems = []
        pods = set()
        for service, resource in rows:
            res = json.loads(resource or "{}")
            missing = [k for k in keys if not res.get(k)]
            if missing:
                problems.append(f"{service}: resource lacks {', '.join(missing)}")
                continue
            pods.add(service)
            if res.get("service.instance.id") != res.get("k8s.pod.name"):
                problems.append(f"{service}: instance {res.get('service.instance.id')!r} is not the "
                                f"pod name {res.get('k8s.pod.name')!r}, so `instance` does not "
                                "identify the pod")
        # A pod for the mail server or the SaaS helpdesk would be a fiction: one is
        # a host, the other is not in this cluster at all.
        for absent in ("mail01", "ticketing"):
            if absent in pods:
                problems.append(f"{absent} carries pod attributes, and it is not a pod")
        for family in ("container.memory.working_set", "kube.pod.start_time",
                       "kube.deployment.status.replicas_ready"):
            if not self._series_any(family):
                problems.append(f"no {family}")
        # The deploy has to be visible as a new pod, not only as a new version.
        starts = self._series_any("kube.pod.start_time")
        worker = [s for s in starts if s.labels.get("k8s.container.name") == "newsletter-worker"]
        if len(worker) < 2:
            problems.append("the newsletter worker never gets a new pod, so the release is not "
                            "observable in the cluster layer")
        c.actual = (f"{len(pods)} pods with k8s identity; "
                    f"{len(worker)} newsletter-worker pods across the story")
        c.status = "fail" if problems else "pass"
        c.detail = "; ".join(problems[:4])

    def check_node_exporter_shape(self, c: Check) -> None:
        """Host metrics carry the labels a real node_exporter emits"""
        c.category, c.severity = "unrealistic", "medium"
        issues = []
        cpu_labels = {row["label"] for row in self.view.metrics.labels("node_cpu_seconds_total")}
        if "cpu" not in cpu_labels:
            issues.append("node_cpu_seconds_total has no cpu label")
        if not cpu_labels & {"mode", "idle"}:
            issues.append("node_cpu_seconds_total has no mode label")
        elif cpu_labels == {"mode"}:
            values = {v["value"] for v in self.view.metrics.label_values(
                "node_cpu_seconds_total", "mode")}
            if values == {"user"}:
                issues.append("node_cpu_seconds_total only reports mode=user (no idle/system/iowait)")
        mountpoints = {v["value"] for v in self.view.metrics.label_values(
            "node_filesystem_avail_bytes", "mountpoint")} if self._series_any(
            "node_filesystem_avail_bytes") else set()
        # A real exporter lists every filesystem; a capture with a single one
        # cannot be joined with the cluster's node_exporter.
        if mountpoints and exp.SPOOL_MOUNTPOINT not in mountpoints:
            issues.append(f"the spool is not among the mountpoints {mountpoints}")
        elif len(mountpoints) < 2:
            issues.append(f"only one filesystem is reported: {mountpoints}")
        if mountpoints:
            for family in ("node_filesystem_size_bytes", "node_filesystem_free_bytes",
                           "node_filesystem_files", "node_filesystem_files_free"):
                if not self._series_any(family):
                    issues.append(f"no {family}: a mountpoint with only avail_bytes cannot be "
                                  "turned into a fullness ratio")
            # Every mountpoint is used by something: a host that wrote 45 000 log
            # lines has a /var/log that moves. A value pinned to an exact power of
            # two across every scrape is the same "this is a formula" tell the
            # descriptor count had, and it makes capacity reasoning on that disk
            # impossible.
            frozen = []
            for s_ in self._series_any("node_filesystem_avail_bytes"):
                vals = [v for _, v in s_.points]
                if len(vals) >= 12 and len(set(vals)) == 1:
                    frozen.append(f'{s_.labels.get("mountpoint", "?")}={vals[0]:.0f}')
            if frozen:
                issues.append("filesystems that never change at all: " + ", ".join(sorted(frozen)))
        fd_labels = {row["label"] for row in self.view.metrics.labels("process_open_fds")}
        if "process" in fd_labels:
            issues.append("process_open_fds is labelled by process name; node_exporter cannot do that")
        # The exporter reports its own table: a handful of descriptors out of a
        # modern limit. Postfix's numbers under this name are the tell that the
        # collector is reporting another process, which it cannot do.
        fds = self._series_any("process_open_fds")
        limit = self._series_any("process_max_fds")
        if fds:
            peak = max(p[1] for p in fds[0].points)
            if peak > 64:
                issues.append(f"process_open_fds peaks at {peak:.0f}: that is a busy daemon, not "
                              "the exporter scraping itself")
        if limit:
            ceiling = max(p[1] for p in limit[0].points)
            if ceiling < 65536:
                issues.append(f"process_max_fds reports {ceiling:.0f}, a limit no modern host "
                              "starts a process with")
        # The descriptor pressure a reader can act on has to exist somewhere, and
        # it has to say which process it belongs to.
        if not self._series_any("postfix.process.open_fds"):
            issues.append("no per-process descriptor series: nothing says which daemon is exhausted")
        c.expected = ("node_exporter-shaped host series (cpu/mode, one series per filesystem, an "
                      "exporter-sized process collector) plus the per-daemon descriptor and age "
                      "series a process collector on Postfix would export")
        c.actual = "; ".join(issues) or "shape is plausible"
        c.evidence = [{"query": "list_labels(node_cpu_seconds_total)"},
                      {"query": "list_labels(process_open_fds)"},
                      {"query": "list_labels(postfix.process.open_fds)"}]
        c.status = "warn" if issues else "pass"
        c.detail = "; ".join(issues)

    def check_login_failures_semantics(self, c: Check) -> None:
        """Login failures are a share of authentication attempts"""
        c.category, c.severity = "wrong_data", "medium"
        failures = self._series_any("dovecot.imap.login.failures")
        attempts = self._series_any("dovecot.imap.login.attempts")
        if not failures:
            c.status = "skip"
            c.detail = "login-failure series missing"
            return
        rise = failures[0].points[-1][1] - failures[0].points[0][1]
        c.evidence = [{"query": "dovecot.imap.login.failures"},
                      {"query": "dovecot.imap.login.attempts"}]
        c.expected = "a rate tied to authentication attempts"
        if not attempts:
            c.actual = f"{rise:.0f} failures accumulated over the story, no login-attempt metric exists"
            c.status = "warn"
            c.detail = ("a failure counter without an attempt counter cannot be turned into a "
                        "rate; the emitted value is derived from total IMAP commands, not logins")
            return
        total_attempts = attempts[0].points[-1][1]
        share = rise / total_attempts if total_attempts else 0
        c.actual = f"{rise:.0f} failures of {total_attempts:.0f} attempts ({share:.1%})"
        # A plausible share: a mail server whose logins fail more than half the
        # time is a credential-stuffing incident, not a disk-full story.
        c.status = "pass" if 0 < share < 0.5 and rise > 0 else "fail"
        c.detail = "" if c.status == "pass" else (
            "the failure count and the attempt count do not form a believable rate")

    def check_relay_retry_attempt(self, c: Check) -> None:
        """A promised retry can be observed, or the promise is unverifiable"""
        c.category, c.severity = "contradiction", "high"
        said = self.view.logs.search('{service_name="mail-relay"} |= "will retry"',
                                     self.wh.start_ns, self.wh.end_ns, limit=1)
        if not said["lines"]:
            c.status = "skip"
            c.detail = "the relay never logs a retryable failure"
            return
        attrs = said["lines"][0].get("attributes") or {}
        c.evidence = [{"query": '{service_name="mail-relay"} |= "will retry"'}]
        c.expected = "a rejected message is retried later, or an explicit terminal failure is logged"
        # A retry is only observable if the failing attempt carries an identity.
        # The relay log has neither a message id nor a queue id (a refused message
        # never got one), so two attempts for the same address cannot be told
        # apart from two different messages to the same address.
        identity = [k for k in attrs if k in ("email.message_id", "email.queue_id",
                                              "messaging.message.id", "retry.of")]
        if identity:
            recipient = ""
            m = re.search(r"to <([^>]+)>", said["lines"][0]["body"])
            if m:
                recipient = m.group(1)
            after = timeutil.parse_ns(said["lines"][0]["time"])
            later = self.view.logs.search(
                f'{{service_name="mail-relay"}} |= {json.dumps(recipient)}',
                after, self.wh.end_ns, limit=5)
            c.actual = f"{later['matched']} later lines for {recipient}"
            c.status = "pass" if later["matched"] else "fail"
            c.detail = "" if later["matched"] else "the identity is present but no retry follows"
            return
        c.status = "warn"
        c.actual = ("the failure carries retry.scheduled=true and no message identifier "
                    f"(attributes: {sorted(attrs)})")
        c.detail = ("the relay promises a retry, but a refused message has no queue id and the "
                    "log carries no message id, so no retry can be observed - or modelled - "
                    "from the data at all")

    def check_rejected_latency_series(self, c: Check) -> None:
        """Rejected sends are measured, not only counted"""
        c.category, c.severity = "missing_data", "medium"
        labels = {row["label"] for row in self.view.metrics.labels("messaging.client.send.duration")}
        rejected = self._series_any("messaging.client.send.duration", {"smtp.outcome": "rejected"})
        c.expected = "send duration for both accepted and rejected sends"
        c.actual = f"labels {sorted(labels)}, rejected series {len(rejected)}"
        c.evidence = [{"query": "list_labels(messaging.client.send.duration)"}]
        c.status = "pass" if rejected else "warn"
        c.detail = "" if rejected else (
            "the send-duration histogram only observes accepted mail, so a failing relay "
            "looks instantaneous")

    def check_newsletter_counter_overlap(self, c: Check) -> None:
        """newsletter.recipients outcomes partition the campaign"""
        c.category, c.severity = "wrong_data", "high"
        series = {s.labels.get("outcome"): s.points[-1][1] for s in
                  self._series_any("newsletter.recipients") if s.points}
        if not series:
            c.status = "skip"
            c.detail = "no newsletter.recipients series"
            return
        total = sum(series.values())
        pending_series = self._series_any("newsletter.campaign.pending")
        pending = pending_series[0].points[-1][1] if pending_series and pending_series[0].points else 0.0
        c.expected = (f"outcomes are terminal and disjoint, and with the pending gauge they "
                      f"add up to {exp.SUBSCRIBERS}")
        c.actual = (f"sum {total:.0f} + pending {pending:.0f}: "
                    + ", ".join(f"{k}={v:.0f}" for k, v in sorted(series.items())))
        c.evidence = [{"query": "sum(newsletter.recipients)"},
                      {"query": "newsletter.campaign.pending"},
                      {"query": "list_label_values(newsletter.recipients, outcome)"}]
        if total > exp.SUBSCRIBERS * 1.01:
            c.status = "fail"
            c.detail = ("the outcomes overlap, so no ratio can be formed: a stage counter is "
                        "being published alongside the terminal fates")
        elif pending_series and pending <= 0.5 and \
                abs(total - exp.SUBSCRIBERS) > exp.SUBSCRIBERS * 0.01:
            # The campaign is over (nothing pending) but the fates do not add up to
            # it: some messages are missing from the family.
            c.status = "warn"
            c.detail = "the campaign is complete but its outcomes do not add up to it"
        else:
            c.status = "pass"

    def check_550_recipient_address(self, c: Check) -> None:
        """A rejection line names the recipient it rejected"""
        c.category, c.severity = "wrong_data", "high"
        sample = self.view.logs.search('{service_name="mail01"} |= "550 5.7.1"',
                                       self.wh.start_ns, self.wh.end_ns, limit=1)
        if not sample["lines"]:
            c.status = "skip"
            c.detail = "no rejection lines"
            return
        body = sample["lines"][0]["body"]
        m = re.search(r"to=<([^>]+)>", body)
        generic = bool(m) and re.fullmatch(r"kunde@[a-z.]+", m.group(1) or "")
        c.expected = "to=<kunde.04213@gmx.ch>, matching the queued-as line"
        c.actual = (m.group(1) if m else "no to= field")
        c.evidence = [{"query": '{service_name="mail01"} |= "550 5.7.1"'},
                      {"query": '{service_name="mail01"} |= "queued as"'}]
        c.status = "fail" if generic or not m else "pass"
        c.detail = "" if not generic else \
            "the rejection drops the per-recipient address, so a rejected message cannot be traced back to its queue line"

    def check_semconv_label_consistency(self, c: Check) -> None:
        """Sibling HTTP families carry the same dimensions"""
        c.category, c.severity = "semconv", "medium"
        dur = {row["label"] for row in self.view.metrics.labels("http.server.request.duration")}
        cnt = {row["label"] for row in self.view.metrics.labels("http.server.request.count")}
        missing = sorted(dur - cnt)
        c.expected = "the count and duration families of one route share their dimensions"
        c.actual = f"duration labels {sorted(dur)}; count labels {sorted(cnt)}"
        c.evidence = [{"query": "list_labels(http.server.request.duration)"},
                      {"query": "list_labels(http.server.request.count)"}]
        c.status = "warn" if missing else "pass"
        c.detail = ("the counter is missing " + ", ".join(missing)) if missing else ""

    def check_service_version_resource(self, c: Check) -> None:
        """Version lives on the resource, so a deploy is visible to every signal"""
        c.category, c.severity = "semconv", "medium"
        rows = self.wh.conn.execute(
            'SELECT service, json_extract(resource, \'$."service.version"\'),'
            ' json_extract(resource, \'$."telemetry.sdk.name"\'),'
            ' json_extract(resource, \'$."telemetry.sdk.language"\')'
            ' FROM metric_points GROUP BY service').fetchall()
        missing_version = [r[0] for r in rows if not r[1]]
        missing_sdk = [r[0] for r in rows if not r[2] or not r[3]]
        distinct = {r[1] for r in rows if r[1]}

        c.expected = ("service.version and telemetry.sdk.* on every resource, with one version per "
                      "service rather than one version for the whole world")
        c.actual = (f"{len(distinct)} distinct versions across {len(rows)} services"
                    f"; without service.version: {missing_version or 'none'}"
                    f"; without telemetry.sdk.*: {missing_sdk or 'none'}")
        c.evidence = [{"query": "describe_dataset"},
                      {"query": "list_services"}]
        if missing_version or missing_sdk:
            c.status = "fail"
            c.detail = ("a version that only exists as a span attribute cannot be joined to a metric "
                        "change, which is what the restore phase relies on")
            return
        if len(distinct) < 3:
            c.status = "warn"
            c.detail = "every service reports the same version, which no real stack does"
            return
        c.status = "pass"

        # The deploy has to be observable as a version change, or the attribute is
        # decoration: the newsletter worker is the one service that gets released.
        versions = {r[0] for r in
                    self.wh.conn.execute(
                        'SELECT json_extract(resource, \'$."service.version"\') FROM metric_points'
                        " WHERE service = 'newsletter-worker'").fetchall() if r[0]}
        if len(versions) < 2:
            c.detail = ("the newsletter worker never changes version, so a deploy cannot be seen in "
                        "the metrics")
        else:
            c.detail = f"the newsletter worker is released during the story: {sorted(versions)}"

    def check_scope_name(self, c: Check) -> None:
        """The instrumentation scope names a library, not the simulator"""
        c.category, c.severity = "semconv", "low"
        rows = self.wh.conn.execute(
            "SELECT DISTINCT scope FROM metric_points WHERE scope != ''").fetchall()
        scopes = {r[0] for r in rows}
        c.expected = "one scope per emitting library, named the way an SDK names it"
        c.actual = f"{len(scopes)} scopes: {sorted(scopes)[:4]}{' …' if len(scopes) > 4 else ''}"
        c.evidence = [{"query": "list_metrics"}]
        if not scopes:
            c.status = "fail"
            c.detail = "the capture carries no instrumentation scope at all"
            return
        bad = {s for s in scopes
               if not any(tok in s for tok in ("/", "opentelemetry", "exporter", "otel", "log/"))}
        if bad:
            c.status = "fail"
            c.detail = f"scope names that no library would produce: {sorted(bad)}"
            return
        # A single scope for every signal is the tell KI-08 described.
        if len(scopes) < 3:
            c.status = "warn"
            c.detail = "every signal shares one scope, which no instrumented stack produces"
            return
        c.status = "pass"

    def check_signal_gaps(self, c: Check) -> None:
        """Long holes in a series are explained by an idle phase"""
        c.category, c.severity = "missing_data", "medium"
        rows = self.wh.conn.execute(
            "SELECT name, labels, t_ns, LAG(t_ns) OVER (PARTITION BY name, labels ORDER BY t_ns)"
            " FROM metric_points").fetchall()
        max_gap = 0
        worst = None
        for name, labels, t_ns, prev in rows:
            if prev is None:
                continue
            gap = t_ns - prev
            if gap > max_gap:
                max_gap, worst = gap, (name, labels)
        story_gap = max_gap / timeutil.NS * self.story_scale / 60.0
        c.expected = "gaps correspond to collapsed idle phases"
        c.actual = f"largest gap {story_gap:.0f} story-minutes in {worst[0] if worst else 'n/a'}"
        c.evidence = [{"query": "query_metric(...)"}]
        c.status = "pass" if story_gap < 24 * 60 else "warn"
        c.detail = "" if story_gap < 24 * 60 else "an unexplained day-long hole looks like lost data"

    def check_counter_start_time(self, c: Check) -> None:
        """Cumulative counters keep one stable start time"""
        c.category, c.severity = "wrong_data", "medium"
        rows = self.wh.conn.execute(
            "SELECT name, COUNT(DISTINCT start_ns) FROM metric_points"
            " WHERE mtype='sum' GROUP BY name HAVING COUNT(DISTINCT start_ns) > 1").fetchall()
        c.expected = "one start time per cumulative counter"
        c.actual = "; ".join(f"{r[0]}: {r[1]} start times" for r in rows) or "one start per family"
        c.evidence = [{"query": "query_metric(...)"}]
        c.status = "warn" if rows else "pass"
        c.detail = "" if not rows else "a changing start time resets the counter in every rate()"


def run(view: WarehouseView) -> list[Check]:
    return Oracle(view).run()
