"""Configuration for the evaluation harness.

One YAML file, with environment variables taking precedence so a key never has to
be written to disk. Everything that costs money or time is a setting: the
endpoint, the model, the wall-clock budget, the token budget and the number of
tool calls.
"""

from __future__ import annotations

import os
from dataclasses import dataclass, field
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parent.parent.parent


class ConfigError(RuntimeError):
    pass


@dataclass
class LLMSettings:
    base_url: str = ""
    api_key: str = ""
    model: str = ""
    temperature: float = 0.2
    max_output_tokens: int = 4000
    timeout_s: float = 180.0
    supports_tools: str | bool = "auto"

    @property
    def configured(self) -> bool:
        return bool(self.base_url and self.model)


@dataclass
class JudgeSettings:
    enabled: bool = True
    base_url: str = ""
    api_key: str = ""
    model: str = ""
    temperature: float = 0.0
    # A verdict is a few kilobytes of JSON, and an endpoint that is allowed to
    # spend 130k output tokens on it will be cut off by any sane timeout. The cap
    # keeps the answer bounded; the timeout is generous because a reasoning model
    # reading a whole investigation is slow, and losing the verdict costs the
    # classification of every finding in the run.
    max_output_tokens: int = 24000
    timeout_s: float = 900.0
    supports_tools: str | bool = "auto"
    tools: bool = False

    def resolved(self, fallback: LLMSettings) -> LLMSettings:
        """Judge settings default to the investigator endpoint."""
        out = LLMSettings(
            base_url=self.base_url or fallback.base_url,
            api_key=self.api_key or fallback.api_key,
            model=self.model or fallback.model,
            temperature=self.temperature,
            max_output_tokens=self.max_output_tokens,
            timeout_s=self.timeout_s,
            supports_tools=self.supports_tools,
        )
        return out


@dataclass
class Budgets:
    max_wall_seconds: float = 1800.0
    max_total_tokens: int = 400_000
    max_tool_calls: int = 120
    max_steps: int = 40
    max_output_tokens: int = 4000
    max_tool_result_chars: int = 12000
    # Held back from every budget so a truncated run can still be graded.
    answer_reserve: float = 0.25
    max_answer_attempts: int = 3
    answer_max_output_tokens: int = 12000
    answer_tool_result_chars: int = 1500


@dataclass
class CaptureSettings:
    dir: str = ""
    variant: str = "leak-to-field"
    window: str = "45m"
    seed: int = 20241201
    profile: str = "vm"
    sim_tags: bool = False
    binary: str = "bin/shop-sim"
    extra_args: list[str] = field(default_factory=list)


@dataclass
class ToolSettings:
    max_series: int = 25
    max_points_per_series: int = 400
    max_log_lines: int = 200
    max_spans: int = 200
    max_trace_spans: int = 400


@dataclass
class Settings:
    llm: LLMSettings = field(default_factory=LLMSettings)
    judge: JudgeSettings = field(default_factory=JudgeSettings)
    budgets: Budgets = field(default_factory=Budgets)
    capture: CaptureSettings = field(default_factory=CaptureSettings)
    tools: ToolSettings = field(default_factory=ToolSettings)
    brief: str = "eval/briefs/leak-to-field.md"
    out_dir: str = "eval/reports"
    keep_warehouse: bool = True
    source_path: str = ""

    def resolve_path(self, value: str) -> Path:
        path = Path(value)
        return path if path.is_absolute() else (ROOT / path)

    def use_variant_brief(self) -> None:
        """Pick `eval/briefs/<variant>.md` when it exists.

        The brief is what the investigator is told *before* it looks, so it has to
        match the capture: the fault variant gets the incident report, the control
        variant gets a neutral week. Without this a `clean-run` investigation is
        handed the `leak-to-field` brief and spends its budget hunting for an
        incident the data does not contain.
        """
        if not self.brief.endswith("leak-to-field.md"):
            return
        candidate = Path(self.brief).with_name(f"{self.capture.variant}.md")
        if candidate.exists():
            self.brief = str(candidate)


def _env(name: str, default: str = "") -> str:
    return os.environ.get(name, default).strip()


def load(path: str | Path | None = None) -> Settings:
    settings = Settings()
    explicit = path or _env("EVAL_CONFIG") or None
    if explicit and not Path(explicit).exists():
        # An explicit path that does not exist is a typo, not a reason to fall
        # back to the example and silently run with no endpoint.
        raise ConfigError(f"config file not found: {explicit}")
    candidates = [explicit] if explicit else [str(ROOT / "eval" / "config.yaml"),
                                              str(ROOT / "eval" / "config.example.yaml")]
    loaded = None
    for candidate in candidates:
        if candidate and Path(candidate).exists():
            loaded = Path(candidate)
            break
    if loaded:
        raw = yaml.safe_load(loaded.read_text(encoding="utf-8")) or {}
        if not isinstance(raw, dict):
            raise ConfigError(f"{loaded}: expected a mapping at the top level")
        settings.source_path = str(loaded)
        _apply(settings, raw)

    # Environment wins, so a key can stay out of the repository.
    if base := _env("LLM_BASE_URL"):
        settings.llm.base_url = base
    if key := _env("LLM_API_KEY"):
        settings.llm.api_key = key
    if model := _env("LLM_MODEL"):
        settings.llm.model = model
    if base := _env("JUDGE_BASE_URL"):
        settings.judge.base_url = base
    if key := _env("JUDGE_API_KEY"):
        settings.judge.api_key = key
    if model := _env("JUDGE_MODEL"):
        settings.judge.model = model
    for env_name, attr in (("EVAL_MAX_WALL_SECONDS", "max_wall_seconds"),
                           ("EVAL_MAX_TOTAL_TOKENS", "max_total_tokens"),
                           ("EVAL_MAX_TOOL_CALLS", "max_tool_calls")):
        if value := _env(env_name):
            try:
                setattr(settings.budgets, attr, type(getattr(settings.budgets, attr))(value))
            except ValueError as exc:
                raise ConfigError(f"{env_name}={value!r}: {exc}") from exc
    return settings


def _apply(settings: Settings, raw: dict) -> None:
    llm = raw.get("llm") or {}
    for key in ("base_url", "model", "temperature", "max_output_tokens", "timeout_s",
                "supports_tools"):
        if key in llm:
            setattr(settings.llm, key, llm[key])
    key_env = llm.get("api_key_env")
    if key_env and _env(key_env):
        settings.llm.api_key = _env(key_env)
    elif llm.get("api_key"):
        settings.llm.api_key = llm["api_key"]

    judge = raw.get("judge") or {}
    for key in ("enabled", "base_url", "model", "temperature", "max_output_tokens",
                "timeout_s", "supports_tools", "tools"):
        if key in judge:
            setattr(settings.judge, key, judge[key])
    judge_env = judge.get("api_key_env")
    if judge_env and _env(judge_env):
        settings.judge.api_key = _env(judge_env)
    elif judge.get("api_key"):
        settings.judge.api_key = judge["api_key"]

    for key, value in (raw.get("budgets") or {}).items():
        if hasattr(settings.budgets, key):
            setattr(settings.budgets, key, value)

    for key, value in (raw.get("capture") or {}).items():
        if hasattr(settings.capture, key):
            setattr(settings.capture, key, value)

    for key, value in (raw.get("tools") or {}).items():
        if hasattr(settings.tools, key):
            setattr(settings.tools, key, value)

    for key in ("brief", "out_dir", "keep_warehouse"):
        if key in raw:
            setattr(settings, key, raw[key])
    settings.use_variant_brief()
