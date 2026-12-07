"""A small OpenAI-compatible chat client.

Deliberately dependency-free (stdlib ``urllib``): the harness has to run on a
machine where only Python is guaranteed. DeepSeek, Mistral, OpenAI, vLLM and
Ollama all expose ``/chat/completions``; the only real difference is whether
they support the ``tools`` parameter, which is handled by falling back to a
JSON-in-content protocol instead of failing.
"""

from __future__ import annotations

import json
import socket
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field


class LLMError(RuntimeError):
    pass


@dataclass
class Usage:
    prompt_tokens: int = 0
    completion_tokens: int = 0
    calls: int = 0
    estimated: bool = False

    @property
    def total(self) -> int:
        return self.prompt_tokens + self.completion_tokens

    def add(self, other: "Usage") -> None:
        self.prompt_tokens += other.prompt_tokens
        self.completion_tokens += other.completion_tokens
        self.calls += other.calls
        self.estimated = self.estimated or other.estimated

    def to_json(self) -> dict:
        return {"prompt_tokens": self.prompt_tokens,
                "completion_tokens": self.completion_tokens,
                "total_tokens": self.total, "calls": self.calls,
                "estimated": self.estimated}


def estimate_tokens(text: str) -> int:
    return max(1, len(text) // 4)


def content_text(content) -> str:
    """Normalise a message ``content`` field to plain text.

    OpenAI sends a string, but Mistral (and other OpenAI-compatible endpoints
    with content parts or reasoning enabled) sends a list of typed chunks such
    as ``[{"type": "text", "text": "..."}]``. Both must reduce to the same
    string, because every caller treats content as text.
    """
    if content is None:
        return ""
    if isinstance(content, str):
        return content.strip()
    if isinstance(content, (list, tuple)):
        parts = []
        for chunk in content:
            if isinstance(chunk, str):
                parts.append(chunk)
            elif isinstance(chunk, dict):
                text = chunk.get("text")
                if isinstance(text, str):
                    parts.append(text)
                elif isinstance(text, dict) and isinstance(text.get("value"), str):
                    parts.append(text["value"])
        return "".join(parts).strip()
    return str(content).strip()


def _tool_arguments(fn: dict) -> str:
    """Tool arguments as a JSON string; endpoints differ between str and dict."""
    args = fn.get("arguments")
    if isinstance(args, (dict, list)):
        return json.dumps(args)
    return (args or "{}").strip() or "{}"


@dataclass
class Reply:
    content: str
    tool_calls: list[dict] = field(default_factory=list)
    raw: dict = field(default_factory=dict)
    usage: Usage = field(default_factory=Usage)
    model: str = ""
    finish_reason: str = ""


class ChatClient:
    def __init__(self, *, base_url: str, model: str, api_key: str = "",
                 temperature: float = 0.2, max_output_tokens: int = 4000,
                 timeout_s: float = 180.0, supports_tools: str | bool = "auto",
                 json_mode: bool = False, label: str = "llm"):
        if not base_url:
            raise LLMError(f"{label}: base_url is not configured")
        if not model:
            raise LLMError(f"{label}: model is not configured")
        self.base_url = base_url.rstrip("/")
        self.model = model
        self.api_key = api_key
        self.temperature = temperature
        self.max_output_tokens = max_output_tokens
        self.timeout_s = timeout_s
        self.label = label
        self.json_mode = json_mode
        if supports_tools in (True, "true", "yes", "1"):
            self.use_tools = True
        elif supports_tools in (False, "false", "no", "0"):
            self.use_tools = False
        else:
            self.use_tools = None  # decide on the first call
        self.usage = Usage()

    # -- transport ---------------------------------------------------------
    def _post(self, payload: dict) -> dict:
        url = f"{self.base_url}/chat/completions"
        body = json.dumps(payload).encode("utf-8")
        headers = {"Content-Type": "application/json", "User-Agent": "shop-sim-eval/1"}
        if self.api_key:
            headers["Authorization"] = f"Bearer {self.api_key}"
        last_error = None
        for attempt in range(3):
            req = urllib.request.Request(url, data=body, headers=headers, method="POST")
            try:
                with urllib.request.urlopen(req, timeout=self.timeout_s) as resp:
                    return json.loads(resp.read().decode("utf-8"))
            except urllib.error.HTTPError as exc:
                detail = exc.read().decode("utf-8", "replace")[:800]
                last_error = LLMError(f"{self.label}: HTTP {exc.code} from {url}: {detail}")
                if exc.code in (429, 500, 502, 503, 504) and attempt < 2:
                    time.sleep(1.5 * (attempt + 1))
                    continue
                raise last_error from exc
            except (urllib.error.URLError, socket.timeout, TimeoutError) as exc:
                last_error = LLMError(f"{self.label}: cannot reach {url}: {exc}")
                if attempt < 2:
                    time.sleep(1.0 * (attempt + 1))
                    continue
                raise last_error from exc
        raise last_error or LLMError(f"{self.label}: request failed")

    def chat(self, messages: list[dict], tools: list[dict] | None = None,
             response_format: dict | None = None) -> Reply:
        want_tools = bool(tools) and self.use_tools is not False
        payload = {
            "model": self.model,
            "messages": messages,
            "temperature": self.temperature,
            "max_tokens": self.max_output_tokens,
        }
        if want_tools:
            payload["tools"] = tools
            payload["tool_choice"] = "auto"
        if response_format:
            payload["response_format"] = response_format

        try:
            raw = self._post(payload)
        except LLMError:
            if want_tools and self.use_tools is None:
                # The endpoint does not implement function calling. Switch to the
                # JSON protocol once, permanently, and say so in the transcript.
                self.use_tools = False
                payload.pop("tools", None)
                payload.pop("tool_choice", None)
                raw = self._post(payload)
            else:
                raise
        else:
            if want_tools and self.use_tools is None:
                self.use_tools = True

        return self._parse(raw)

    def _parse(self, raw: dict) -> Reply:
        choices = raw.get("choices") or []
        if not choices:
            raise LLMError(f"{self.label}: response has no choices: {json.dumps(raw)[:400]}")
        message = choices[0].get("message") or {}
        usage_raw = raw.get("usage") or {}
        usage = Usage(
            prompt_tokens=int(usage_raw.get("prompt_tokens") or 0),
            completion_tokens=int(usage_raw.get("completion_tokens") or 0),
            calls=1,
        )
        if not usage.prompt_tokens and not usage.completion_tokens:
            usage.estimated = True
            usage.prompt_tokens = estimate_tokens(json.dumps(raw)[:2000])
        self.usage.add(usage)

        tool_calls = []
        for call in message.get("tool_calls") or []:
            fn = call.get("function") or {}
            tool_calls.append({
                "id": call.get("id") or "",
                "name": fn.get("name") or "",
                "arguments": _tool_arguments(fn),
            })
        return Reply(
            content=content_text(message.get("content")),
            tool_calls=tool_calls,
            raw=raw,
            usage=usage,
            model=raw.get("model", ""),
            finish_reason=choices[0].get("finish_reason", ""),
        )
