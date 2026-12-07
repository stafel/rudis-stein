"""The agent loop, driven by a fake model.

These tests are the reason the loop has no network dependency: a scripted reply
sequence proves that tool calls are dispatched, results are fed back, the JSON
fallback works, and a budget stop still produces a usable result.
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from lib.agent import Budgets, Investigator, extract_json
from lib.llm import Reply, Usage
from lib.tools import Toolbox
from lib.warehouse import WarehouseView

FINAL = {
    "diagnosis": {"summary": "The spool filled.", "root_causes": [], "timeline": []},
    "telemetry_review": {"findings": [{
        "title": "Rejection lines drop the recipient address",
        "category": "wrong_data", "severity": "high",
        "evidence": [{"query": "{service_name=\"mail01\"}", "observation": "generic"}],
    }]},
}


class FakeClient:
    """Mimics ChatClient for the parts the agent uses."""

    def __init__(self, replies: list[Reply], use_tools: bool = True):
        self.replies = replies
        self.use_tools = use_tools
        self.usage = Usage()
        self.calls: list[list[dict]] = []

    def chat(self, messages, tools=None, response_format=None):
        self.calls.append(list(messages))
        if not self.replies:
            raise AssertionError("the agent asked for more replies than scripted")
        reply = self.replies.pop(0)
        self.usage.add(reply.usage)
        return reply


def reply_with_tool(name: str, arguments: dict, call_id: str = "c1") -> Reply:
    return Reply(content="", tool_calls=[{"id": call_id, "name": name,
                                         "arguments": json.dumps(arguments)}],
                 usage=Usage(prompt_tokens=10, completion_tokens=5, calls=1))


def reply_with_final(payload: dict) -> Reply:
    return Reply(content=json.dumps(payload), usage=Usage(prompt_tokens=20,
                                                         completion_tokens=10, calls=1))


@pytest.fixture()
def toolbox(warehouse_view: WarehouseView) -> Toolbox:
    return Toolbox(warehouse_view, warehouse_view.limits)


def test_tool_call_then_final_answer(toolbox: Toolbox):
    client = FakeClient([
        reply_with_tool("describe_dataset", {}),
        reply_with_final(FINAL),
    ])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets()).run()
    assert result.stop_reason == "final"
    assert result.final["diagnosis"]["summary"] == "The spool filled."
    assert result.tool_calls == 1
    assert result.protocol == "tools"
    kinds = [e["type"] for e in result.transcript]
    assert "tool_call" in kinds and "tool_result" in kinds
    # The tool result must be fed back as a tool message, not as prose.
    second = client.calls[1]
    assert second[-1]["role"] == "tool"
    assert "metric_points" in second[-1]["content"]


def test_json_protocol_fallback(toolbox: Toolbox):
    client = FakeClient([
        Reply(content=json.dumps({"tool": "describe_dataset", "arguments": {}}),
              usage=Usage(prompt_tokens=5, completion_tokens=5, calls=1)),
        Reply(content=json.dumps({"final": FINAL}), usage=Usage(prompt_tokens=5,
                                                               completion_tokens=5, calls=1)),
    ], use_tools=False)
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets()).run()
    assert result.stop_reason == "final"
    assert result.protocol == "json"
    assert result.final["diagnosis"]["summary"] == "The spool filled."
    assert result.tool_calls == 1


def test_budget_exhaustion_still_returns_a_result(toolbox: Toolbox):
    client = FakeClient([reply_with_tool("describe_dataset", {}) for _ in range(5)])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_tool_calls=1)).run()
    assert result.stop_reason == "budget"
    assert result.tool_calls == 1
    assert result.errors


def test_token_budget_is_enforced(toolbox: Toolbox):
    big = Reply(content="", tool_calls=[{"id": "c", "name": "describe_dataset",
                                         "arguments": "{}"}],
                usage=Usage(prompt_tokens=1000, completion_tokens=1, calls=1))
    client = FakeClient([big for _ in range(4)])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_total_tokens=500)).run()
    assert result.stop_reason == "budget"


def test_unstructured_answer_is_recorded_once(toolbox: Toolbox):
    client = FakeClient([
        Reply(content="I think the spool filled.", usage=Usage(calls=1)),
        Reply(content="Still prose.", usage=Usage(calls=1)),
    ])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets()).run()
    assert result.stop_reason == "unstructured"
    assert result.text


def test_tool_error_is_fed_back_not_fatal(toolbox: Toolbox):
    client = FakeClient([
        reply_with_tool("query_logs", {"query": "{service_name="}),
        reply_with_final(FINAL),
    ])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets()).run()
    assert result.stop_reason == "final"
    assert any("query_logs" in e for e in result.errors)
    tool_message = client.calls[1][-1]
    assert "error" in tool_message["content"]


def test_extract_json_handles_fences_and_noise():
    assert extract_json('```json\n{"a": 1}\n```') == {"a": 1}
    assert extract_json('sure: {"a": {"b": 2}} done') == {"a": {"b": 2}}
    assert extract_json("no json here") is None
