from __future__ import annotations

import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from lib import timeutil
from lib.warehouse import Limits, WarehouseView


def test_info_reports_the_compression(warehouse_view: WarehouseView):
    info = warehouse_view.info()
    assert info["counts"]["metric_points"] > 0
    assert info["simulation"]["story_seconds_per_wall_second"] > 1
    assert "compressed replay" in info["simulation"]["note"]


def test_metric_inventory_and_labels(warehouse_view: WarehouseView):
    names = {m["name"] for m in warehouse_view.metrics.metrics()}
    assert "smtp.delivery.attempts_total" in names
    labels = {row["label"] for row in warehouse_view.metrics.labels("smtp.delivery.attempts_total")}
    assert "code" in labels
    values = {row["value"] for row in
              warehouse_view.metrics.label_values("smtp.delivery.attempts_total", "code")}
    assert values == {"550"}


def test_raw_selector_returns_points_in_order(warehouse_view: WarehouseView):
    series, stats = warehouse_view.metrics.evaluate(
        "postfix.qmgr.messages_deferred", warehouse_view.wh.start_ns,
        warehouse_view.wh.end_ns, 60 * timeutil.NS)
    assert stats["mode"] == "raw"
    assert len(series) == 1
    values = [v for _, v in series[0].points]
    assert values == sorted(values)
    assert series[0].labels["queue"] == "deferred"


def test_rate_of_a_counter(warehouse_view: WarehouseView):
    series, stats = warehouse_view.metrics.evaluate(
        "rate(smtp.delivery.attempts_total[30s])", warehouse_view.wh.start_ns,
        warehouse_view.wh.end_ns, 15 * timeutil.NS)
    assert stats["mode"] == "rate"
    assert series
    assert series[0].points[-1][1] > 0


def test_aggregation_by_label(warehouse_view: WarehouseView):
    series, _ = warehouse_view.metrics.evaluate(
        "sum by (code) (smtp.delivery.attempts_total)", warehouse_view.wh.start_ns,
        warehouse_view.wh.end_ns, 15 * timeutil.NS)
    assert len(series) == 1
    assert series[0].labels == {"code": "550"}
    assert series[0].points[-1][1] == 90


def test_histogram_quantiles_need_two_samples(warehouse_view: WarehouseView):
    out, stats = warehouse_view.metrics.histogram_quantiles(
        "dovecot.imap.command.duration", warehouse_view.wh.start_ns,
        warehouse_view.wh.end_ns, 15 * timeutil.NS, [0.95], ("command",))
    assert stats["series"] == 1
    assert out and out[0]["labels"]["command"] == "FETCH"
    assert 0 < out[0]["points"][-1][1] <= 10


def test_log_search_with_filters(warehouse_view: WarehouseView):
    res = warehouse_view.logs.search(
        '{service_name="mail01"} |= "550 5.7.1"', warehouse_view.wh.start_ns,
        warehouse_view.wh.end_ns)
    assert res["matched"] == 1
    assert "SPAM filter" in res["lines"][0]["body"]


def test_log_search_truncation_is_reported(warehouse_view: WarehouseView):
    res = warehouse_view.logs.search('{service_name=~".+"}', warehouse_view.wh.start_ns,
                                     warehouse_view.wh.end_ns, limit=2)
    assert res["returned"] == 2
    assert res["truncated"] is True
    assert res["matched"] > 2


def test_log_selector_supports_attribute_labels(warehouse_view: WarehouseView):
    res = warehouse_view.logs.search('{http.response.status_code="200"}',
                                     warehouse_view.wh.start_ns, warehouse_view.wh.end_ns)
    assert res["matched"] == 1


def test_trace_lookup_and_parenting(warehouse_view: WarehouseView):
    trace = warehouse_view.spans.get_trace("t1")
    assert trace["found"]
    assert trace["span_count"] == 2
    assert trace["roots"] == ["s1"]
    child = [s for s in trace["spans"] if s["span_id"] == "s2"][0]
    assert child["parent_span_id"] == "s1"


def test_search_traces_by_attribute(warehouse_view: WarehouseView):
    res = warehouse_view.spans.search(attribute_filters={"newsletter.mode": "to_field"})
    assert res["matched"] == 1
    assert res["spans"][0]["name"] == "newsletter campaign"


def test_missing_metric_is_a_clear_error(warehouse_view: WarehouseView):
    from lib.querylang import QueryError

    with pytest.raises(QueryError) as exc:
        warehouse_view.metrics.evaluate("sum by () (postfix.qmgr.messages_deferred)", warehouse_view.wh.start_ns,
                                        warehouse_view.wh.end_ns, timeutil.NS)
    assert "by ()" in str(exc.value)
