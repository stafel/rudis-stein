from __future__ import annotations

import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from lib.querylang import (Aggregate, Matcher, QueryError, RangeFunc, Selector,
                           parse_log_selector, parse_metric, render)


def test_selector_without_matchers():
    node = parse_metric("postfix.qmgr.messages_deferred")
    assert isinstance(node, Selector)
    assert node.name == "postfix.qmgr.messages_deferred"
    assert render(node) == "postfix.qmgr.messages_deferred"


def test_matchers_and_regex():
    node = parse_metric('http.server.request.count{http.route="/", http.response.status_code=~"5.."}')
    assert [m.op for m in node.matchers] == ["=", "=~"]
    assert node.matchers[1].value == "5.."
    assert render(node).startswith("http.server.request.count{")


def test_rate_inside_aggregation():
    node = parse_metric("sum by (code) (rate(smtp.delivery.attempts_total[5m]))")
    assert isinstance(node, Aggregate)
    assert node.func == "sum"
    assert node.by == ("code",)
    assert isinstance(node.inner, RangeFunc)
    assert node.inner.window_ns == 5 * 60 * 1_000_000_000
    assert render(node) == "sum by (code) (rate(smtp.delivery.attempts_total[5m]))"


def test_aggregation_without_by():
    node = parse_metric("sum(http.server.request.count)")
    assert isinstance(node, Aggregate)
    assert node.by == ()


def test_empty_by_is_rejected_with_a_useful_message():
    with pytest.raises(QueryError) as exc:
        parse_metric("sum by () (x)")
    assert "by ()" in str(exc.value)


def test_unknown_function_is_treated_as_a_metric_name_then_rejected():
    with pytest.raises(QueryError) as exc:
        parse_metric("histogram_quantile(0.9, x)")
    assert "expected eof" in str(exc.value) or "unexpected" in str(exc.value)


def test_unbalanced_selector():
    with pytest.raises(QueryError):
        parse_metric('x{a="b"')


def test_log_selector_with_filters():
    sel = parse_log_selector('{service_name="mail01", severity=~"WARN|ERROR"} |= "550" != "status=sent"')
    assert sel.matchers == (Matcher("service_name", "=", "mail01"),
                            Matcher("severity", "=~", "WARN|ERROR"))
    assert sel.filters == (("|=", "550"), ("!=", "status=sent"))


def test_log_selector_rejects_sql_like_prose():
    with pytest.raises(QueryError) as exc:
        parse_log_selector('{service_name="mail01"} contains "550"')
    assert "unsupported log filter" in str(exc.value)


def test_log_selector_requires_braces():
    with pytest.raises(QueryError):
        parse_log_selector('service_name="mail01"')
