"""The investigator agent: an SRE with tools and a budget.

The loop is intentionally boring: ask the model, run the tools it asks for, hand
the results back, repeat until it produces a final JSON answer or a budget runs
out. Everything is recorded, because the judge and the human reviewer both need
the evidence trail, not just the conclusion.
"""

from __future__ import annotations

import json
import re
import time
from dataclasses import dataclass, field

from . import prompts
from .llm import ChatClient, LLMError, Usage
from .tools import ToolError, Toolbox, schema as tool_schema

_JSON_BLOCK = re.compile(r"```(?:json)?\s*(\{.*?\})\s*```", re.S)


class BudgetExceeded(RuntimeError):
    pass


@dataclass
class Budgets:
    max_wall_seconds: float = 1800.0
    max_total_tokens: int = 400_000
    max_tool_calls: int = 120
    max_steps: int = 40

    def to_json(self) -> dict:
        return {"max_wall_seconds": self.max_wall_seconds,
                "max_total_tokens": self.max_total_tokens,
                "max_tool_calls": self.max_tool_calls,
                "max_steps": self.max_steps}


@dataclass
class AgentResult:
    final: dict = field(default_factory=dict)
    text: str = ""
    transcript: list[dict] = field(default_factory=list)
    usage: Usage = field(default_factory=Usage)
    stop_reason: str = "final"
    elapsed_s: float = 0.0
    tool_calls: int = 0
    tool_calls_by_name: dict = field(default_factory=dict)
    protocol: str = "tools"
    errors: list[str] = field(default_factory=list)

    def to_json(self) -> dict:
        return {
            "final": self.final,
            "text": self.text,
            "stop_reason": self.stop_reason,
            "elapsed_s": round(self.elapsed_s, 2),
            "tool_calls": self.tool_calls,
            "tool_calls_by_name": self.tool_calls_by_name,
            "usage": self.usage.to_json(),
            "protocol": self.protocol,
            "errors": self.errors,
            "transcript": self.transcript,
        }


def extract_json(text: str) -> dict | None:
    """Pull the first complete JSON object out of a model answer."""
    text = (text or "").strip()
    if not text:
        return None
    m = _JSON_BLOCK.search(text)
    if m:
        text = m.group(1)
    try:
        obj = json.loads(text)
        return obj if isinstance(obj, dict) else None
    except json.JSONDecodeError:
        pass
    start = text.find("{")
    while start >= 0:
        depth = 0
        in_str = False
        escape = False
        for i in range(start, len(text)):
            c = text[i]
            if in_str:
                if escape:
                    escape = False
                elif c == "\\":
                    escape = True
                elif c == '"':
                    in_str = False
                continue
            if c == '"':
                in_str = True
            elif c == "{":
                depth += 1
            elif c == "}":
                depth -= 1
                if depth == 0:
                    try:
                        obj = json.loads(text[start:i + 1])
                        if isinstance(obj, dict):
                            return obj
                    except json.JSONDecodeError:
                        break
        start = text.find("{", start + 1)
    return None


class Investigator:
    def __init__(self, *, client: ChatClient, toolbox: Toolbox, brief: str,
                 budgets: Budgets, system_prompt: str | None = None,
                 max_result_chars: int = 16000):
        self.client = client
        self.toolbox = toolbox
        self.brief = brief
        self.budgets = budgets
        self.system_prompt = system_prompt or prompts.load("investigator_system.md")
        self.max_result_chars = max_result_chars
        self.started = time.monotonic()
        self.result = AgentResult()
        self.messages: list[dict] = []
        self.json_protocol = False

    # -- budget ------------------------------------------------------------
    def _check_budget(self) -> None:
        elapsed = time.monotonic() - self.started
        if elapsed > self.budgets.max_wall_seconds:
            raise BudgetExceeded(f"wall-clock budget exhausted after {elapsed:.0f}s")
        if self.client.usage.total > self.budgets.max_total_tokens:
            raise BudgetExceeded(
                f"token budget exhausted ({self.client.usage.total} > "
                f"{self.budgets.max_total_tokens})")
        if self.toolbox.calls >= self.budgets.max_tool_calls:
            raise BudgetExceeded(
                f"tool-call budget exhausted ({self.toolbox.calls} calls)")

    def _record(self, entry: dict) -> None:
        self.result.transcript.append(entry)

    # -- prompt ------------------------------------------------------------
    def _system(self) -> str:
        text = prompts.render(self.system_prompt, brief=self.brief)
        if self.json_protocol:
            text += "\n\n" + prompts.load("investigator_json_protocol.md")
        return text

    def _enable_json_protocol(self) -> None:
        if self.json_protocol:
            return
        self.json_protocol = True
        if self.messages and self.messages[0].get("role") == "system":
            self.messages[0]["content"] = self._system()
            self._record({"type": "system_note",
                          "content": "endpoint has no tool calling; switched to JSON protocol"})

    def run(self) -> AgentResult:
        if self.client.use_tools is False:
            self._enable_json_protocol()
        self.messages = [
            {"role": "system", "content": self._system()},
            {"role": "user", "content": self.brief.strip()},
        ]
        self._record({"type": "system", "content": self.messages[0]["content"]})
        self._record({"type": "user", "content": self.brief.strip()})
        nudges = 0
        try:
            for _step in range(self.budgets.max_steps):
                self._check_budget()
                tools = None if self.json_protocol else tool_schema()
                reply = self.client.chat(self.messages, tools=tools)
                if self.client.use_tools is False and not self.json_protocol:
                    # The endpoint rejected `tools`; the client re-sent without
                    # them. From here on every turn uses the JSON protocol.
                    self._enable_json_protocol()
                    if reply.content:
                        self.messages.append({"role": "assistant", "content": reply.content})
                    self.messages.append({"role": "user", "content": prompts.load(
                        "investigator_json_protocol.md")})
                    continue
                self.result.protocol = "json" if self.json_protocol else "tools"

                if reply.tool_calls and not self.json_protocol:
                    self._run_tool_calls(reply)
                    continue

                if reply.content:
                    self._record({"type": "assistant", "content": reply.content})
                    payload = extract_json(reply.content)
                    if payload and self._is_final(payload):
                        self.result.final = _unwrap_final(payload)
                        self.result.text = reply.content
                        self.result.stop_reason = "final"
                        break
                    if payload and ("tool" in payload or "tool_name" in payload):
                        self._run_json_tool(payload)
                        continue
                    if self.json_protocol and nudges < 2:
                        nudges += 1
                        self.messages.append({"role": "assistant", "content": reply.content})
                        self.messages.append({
                            "role": "user",
                            "content": ('Reply with a single JSON object: either '
                                        '{"tool": "<name>", "arguments": {...}} or '
                                        '{"final": {...}}. No prose.'),
                        })
                        continue
                    # Prose without JSON: keep it, but ask once for the schema.
                    if nudges < 1:
                        nudges += 1
                        self.messages.append({"role": "assistant", "content": reply.content})
                        self.messages.append({"role": "user", "content": prompts.load(
                            "final_answer_nudge.md")})
                        continue
                    self.result.text = reply.content
                    self.result.stop_reason = "unstructured"
                    break

                # Empty answer: one retry, then give up.
                if nudges < 1:
                    nudges += 1
                    self.messages.append({"role": "user", "content":
                                          "Your last reply was empty. Continue the investigation "
                                          "or return the final JSON answer."})
                    continue
                self.result.stop_reason = "empty"
                break
            else:
                self.result.stop_reason = "max_steps"
        except BudgetExceeded as exc:
            self.result.errors.append(str(exc))
            self.result.stop_reason = "budget"
        except LLMError as exc:
            self.result.errors.append(str(exc))
            self.result.stop_reason = "llm_error"

        self.result.elapsed_s = time.monotonic() - self.started
        self.result.usage = self.client.usage
        self.result.tool_calls = self.toolbox.calls
        self.result.tool_calls_by_name = dict(self.toolbox.by_name)
        if not self.result.final and self.result.text:
            payload = extract_json(self.result.text)
            if payload:
                self.result.final = _unwrap_final(payload)
        return self.result

    # -- tool dispatch -----------------------------------------------------
    def _is_final(self, payload: dict) -> bool:
        return "final" in payload or "diagnosis" in payload or "telemetry_review" in payload

    def _execute(self, name: str, arguments: str | dict) -> str:
        self._record({"type": "tool_call", "tool": name, "arguments": arguments})
        try:
            output = self.toolbox.call(name, arguments)
        except ToolError as exc:
            output = json.dumps({"error": str(exc)})
            self.result.errors.append(f"{name}: {exc}")
        self._record({"type": "tool_result", "tool": name, "content": output})
        return output

    def _run_tool_calls(self, reply) -> None:
        self.messages.append({
            "role": "assistant",
            "content": reply.content or None,
            "tool_calls": [
                {"id": c["id"] or f"call_{i}", "type": "function",
                 "function": {"name": c["name"], "arguments": c["arguments"]}}
                for i, c in enumerate(reply.tool_calls)
            ],
        })
        for i, call in enumerate(reply.tool_calls):
            output = self._execute(call["name"], call["arguments"])
            self.messages.append({
                "role": "tool",
                "tool_call_id": call["id"] or f"call_{i}",
                "content": output,
            })

    def _run_json_tool(self, payload: dict) -> None:
        self.json_protocol = True
        name = payload.get("tool") or payload.get("tool_name")
        arguments = payload.get("arguments") or payload.get("args") or {}
        self.messages = [{"role": "system", "content": self._system()}] + [
            m for m in self.messages if m.get("role") != "system"]
        self.messages.append({"role": "assistant", "content": json.dumps(payload)})
        output = self._execute(str(name), arguments)
        self.messages.append({"role": "user", "content": json.dumps({"tool_result": output})})


def _unwrap_final(payload: dict) -> dict:
    """Accept both ``{"final": {...}}`` and the bare answer object."""
    inner = payload.get("final")
    if isinstance(inner, dict):
        if any(k in inner for k in ("diagnosis", "telemetry_review", "summary")):
            return inner
    return payload
