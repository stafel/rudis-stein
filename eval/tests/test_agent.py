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

    def __init__(self, replies: list[Reply], use_tools: bool = True,
                 answer: Reply | None = None):
        self.replies = replies
        self.use_tools = use_tools
        # When set, a call without tools (the answer phase) returns this instead
        # of consuming the investigation script.
        self.answer = answer
        self.usage = Usage()
        self.calls: list[list[dict]] = []

    def chat(self, messages, tools=None, response_format=None):
        self.calls.append(list(messages))
        if tools is None and self.answer is not None:
            reply = self.answer
            self.usage.add(reply.usage)
            return reply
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


def test_reserve_buys_the_final_answer_instead_of_scoring_zero(toolbox: Toolbox):
    # One tool call is inside the budget; the next turn must go to the answer
    # rather than to a query that would end the run with nothing to grade.
    client = FakeClient([
        reply_with_tool("describe_dataset", {}),
        reply_with_final(FINAL),
    ])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_tool_calls=1)).run()
    assert result.stop_reason == "budget_answer"
    assert result.final["diagnosis"]["summary"] == "The spool filled."
    assert result.tool_calls == 1
    assert not result.errors
    kinds = [e["type"] for e in result.transcript]
    assert "budget_notice" in kinds
    # No tools are advertised once the reserve is entered.
    assert client.calls[-1][-1]["role"] == "user"


def test_the_answer_is_funded_by_the_reserve(toolbox: Toolbox):
    spend = Reply(content="", tool_calls=[{"id": "c", "name": "describe_dataset",
                                           "arguments": "{}"}],
                  usage=Usage(prompt_tokens=2000, completion_tokens=5, calls=1))
    client = FakeClient([spend for _ in range(20)], answer=reply_with_final(FINAL))
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_total_tokens=24000, answer_reserve=0.25,
                                          answer_max_output_tokens=3000)).run()
    assert result.stop_reason == "budget_answer"
    assert result.final
    # The reserve is not just spent, it is respected.
    assert client.usage.total <= 24000
    assert 0 < result.tool_calls < 20


def test_reserve_counts_what_the_answer_itself_will_cost(toolbox: Toolbox):
    # A generous answer cap must push the wrap-up earlier, or the answer call
    # overruns the ceiling the reserve was supposed to protect.
    spend = Reply(content="", tool_calls=[{"id": "c", "name": "describe_dataset",
                                           "arguments": "{}"}],
                  usage=Usage(prompt_tokens=100, completion_tokens=5, calls=1))
    client = FakeClient([spend for _ in range(20)])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_total_tokens=1000, answer_reserve=0.25,
                                          answer_max_output_tokens=600,
                                          max_answer_attempts=1)).run()
    # 250 tokens of fraction-reserve is not enough for a 600-token answer plus a
    # ~105-token transcript, so the run stops after two turns, not seven.
    assert result.tool_calls == 2
    assert client.usage.total <= 1000
    assert any("reserved budget" in e for e in result.errors)


def test_the_answer_gets_a_larger_output_cap_than_a_working_turn(toolbox: Toolbox):
    client = FakeClient([reply_with_tool("describe_dataset", {}), reply_with_final(FINAL)])
    client.max_output_tokens = 4000
    Investigator(client=client, toolbox=toolbox, brief="brief",
                 budgets=Budgets(max_tool_calls=1)).run()
    assert client.max_output_tokens == Budgets().answer_max_output_tokens


def test_an_unaffordable_answer_is_not_attempted(toolbox: Toolbox):
    # The transcript alone costs more than what is left, so a call would only
    # push the run past its ceiling without any room to write.
    spend = Reply(content="", tool_calls=[{"id": "c", "name": "describe_dataset",
                                           "arguments": "{}"}],
                  usage=Usage(prompt_tokens=900, completion_tokens=10, calls=1))
    client = FakeClient([spend for _ in range(3)])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_total_tokens=1000,
                                          answer_reserve=0.1)).run()
    assert result.stop_reason == "budget"
    assert any("resend the transcript" in e for e in result.errors)
    assert client.usage.total <= 1000


def test_the_answer_turn_sees_shortened_tool_results(toolbox: Toolbox):
    # The verdict must be affordable out of the reserve, so the transcript it
    # is asked to summarise is compacted first.
    client = FakeClient([reply_with_tool("describe_dataset", {})],
                        answer=reply_with_final(FINAL))
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_tool_calls=1,
                                          answer_tool_result_chars=50)).run()
    assert result.stop_reason == "budget_answer"
    tool_messages = [m for m in client.calls[-1] if m["role"] == "tool"]
    assert tool_messages
    assert "shortened for the final answer" in tool_messages[0]["content"]
    assert len(tool_messages[0]["content"]) < 400
    kinds = [e["type"] for e in result.transcript]
    assert "transcript_compacted" in kinds


def test_a_truncated_answer_is_retried_shorter(toolbox: Toolbox):
    cut = Reply(content='{"diagnosis": {"summary": "the spool fil',
                usage=Usage(prompt_tokens=10, completion_tokens=5, calls=1),
                finish_reason="length")
    client = FakeClient([reply_with_tool("describe_dataset", {}), cut,
                         reply_with_final(FINAL)])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_tool_calls=1)).run()
    assert result.stop_reason == "budget_answer"
    assert result.final
    assert "cut off at the output limit" in client.calls[-1][-1]["content"]


def test_a_model_that_ignores_the_reserve_still_stops(toolbox: Toolbox):
    client = FakeClient([reply_with_tool("describe_dataset", {}) for _ in range(10)])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_tool_calls=2, max_answer_attempts=2)).run()
    assert result.stop_reason == "budget"
    assert not result.final
    assert any("reserved budget" in e for e in result.errors)


def test_no_reserve_means_the_hard_budget_is_the_only_limit(toolbox: Toolbox):
    client = FakeClient([reply_with_tool("describe_dataset", {}) for _ in range(3)])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_tool_calls=2, answer_reserve=0.0)).run()
    assert result.stop_reason == "budget"
    assert result.tool_calls == 2
    assert "budget_notice" not in [e["type"] for e in result.transcript]


def test_an_unspent_budget_never_wraps_up_early(toolbox: Toolbox):
    # A tiny budget must not be read as "already exhausted" on the first step.
    client = FakeClient([reply_with_tool("describe_dataset", {}),
                         reply_with_final(FINAL)])
    result = Investigator(client=client, toolbox=toolbox, brief="brief",
                          budgets=Budgets(max_steps=4, max_answer_attempts=2)).run()
    assert result.stop_reason == "final"
    assert result.tool_calls == 1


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
