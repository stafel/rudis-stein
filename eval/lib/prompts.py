"""Prompt loading.

Prompts live in ``eval/prompts`` as Markdown so they can be reviewed and diffed
like code. A prompt is data, not a string literal buried in the agent.
"""

from __future__ import annotations

from pathlib import Path

PROMPTS_DIR = Path(__file__).resolve().parent.parent / "prompts"


class PromptError(RuntimeError):
    pass


def load(name: str, directory: Path | None = None) -> str:
    path = (directory or PROMPTS_DIR) / name
    if not path.exists():
        raise PromptError(f"prompt file not found: {path}")
    return path.read_text(encoding="utf-8")


def render(template: str, **values: str) -> str:
    """Substitute ``{key}`` placeholders without touching JSON braces."""
    out = template
    for key, value in values.items():
        out = out.replace("{" + key + "}", value)
    return out
