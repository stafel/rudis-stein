"""Response parsing across OpenAI-compatible endpoints.

Providers disagree on the shape of ``choices[0].message.content`` and of
``tool_calls[].function.arguments``. A run must not die on a shape difference,
so both are normalised in one place.
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from lib.llm import ChatClient, content_text  # noqa: E402


def client() -> ChatClient:
    return ChatClient(base_url="http://localhost:1/v1", model="test")


def envelope(message: dict, **extra) -> dict:
    return {"choices": [{"message": message, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 3, "completion_tokens": 4}, **extra}


def test_content_text_accepts_a_plain_string():
    assert content_text("  hello \n") == "hello"


def test_content_text_accepts_content_parts():
    content = [{"type": "text", "text": "part one "}, {"type": "text", "text": "two"}]
    assert content_text(content) == "part one two"


def test_content_text_skips_chunks_without_text():
    content = [{"type": "thinking", "thinking": "why"}, {"type": "text", "text": "ok"}]
    assert content_text(content) == "ok"


def test_content_text_handles_null_and_nested_values():
    assert content_text(None) == ""
    assert content_text([{"text": {"value": "nested"}}]) == "nested"


def test_parse_handles_a_content_list():
    reply = client()._parse(envelope({"role": "assistant", "content":
                                      [{"type": "text", "text": "spool filled"}]}))
    assert reply.content == "spool filled"
    assert reply.finish_reason == "stop"
    assert reply.usage.total == 7


def test_parse_handles_tool_call_arguments_as_an_object():
    reply = client()._parse(envelope({
        "role": "assistant",
        "content": None,
        "tool_calls": [{"id": "c1", "function": {"name": "query_logs",
                                                 "arguments": {"selector": "{}"}}}],
    }))
    assert reply.content == ""
    assert reply.tool_calls[0]["name"] == "query_logs"
    assert json.loads(reply.tool_calls[0]["arguments"]) == {"selector": "{}"}


def test_parse_defaults_missing_arguments_to_an_empty_object():
    reply = client()._parse(envelope({
        "role": "assistant", "content": "",
        "tool_calls": [{"id": "c2", "function": {"name": "describe_dataset"}}],
    }))
    assert reply.tool_calls[0]["arguments"] == "{}"


def test_parse_rejects_a_response_without_choices():
    with pytest.raises(Exception):
        client()._parse({"choices": []})
