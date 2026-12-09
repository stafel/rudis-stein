"""Findings: the artifact that closes the loop.

A finding is only useful for the next coding round if it carries what was
observed, what was expected, how to reproduce it, and how to know it is fixed.
The oracle, the investigator and the judge all produce findings in different
shapes; this module normalises them, deduplicates them and marks the ones that
are already documented so nobody has to fix the same thing twice.
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field
from pathlib import Path

import yaml

SEVERITY_ORDER = {"critical": 0, "high": 1, "medium": 2, "low": 3}
STATUS_ORDER = {"open": 0, "known": 1, "rejected": 2, "false_positive": 2, "agent_error": 3,
                "intentional": 4, "unreviewed": 5}

_STOP = {
    "the", "a", "an", "is", "are", "not", "and", "or", "of", "to", "in", "on", "for",
    "with", "that", "this", "it", "its", "as", "at", "by", "from", "no", "but", "does",
    "do", "has", "have", "was", "were", "be", "been", "than", "then", "only", "same",
    "one", "two", "value", "values", "data", "metric", "metrics", "log", "logs",
    "line", "lines", "series", "signal", "signals", "should", "would", "could",
    "while", "when", "which", "there", "their", "they", "them", "into", "over",
    "per", "all", "any", "each", "some", "very", "more", "most", "less", "also",
}


def _stem(word: str) -> str:
    """Crude singularisation so ``line``/``lines`` and ``drop``/``drops`` match."""
    if len(word) > 4 and word.endswith("es") and word[-3] in "sxz":
        return word[:-2]
    if len(word) > 3 and word.endswith("s"):
        return word[:-1]
    return word


def tokens(text: str) -> set[str]:
    words = re.findall(r"[a-z0-9_]+", (text or "").lower())
    return {_stem(w) for w in words if w not in _STOP and len(w) > 2}


def similarity(a: str, b: str) -> float:
    """Dice coefficient: forgiving enough for reworded titles, strict enough to
    keep two different defects apart."""
    ta, tb = tokens(a), tokens(b)
    if not ta or not tb:
        return 0.0
    return 2 * len(ta & tb) / (len(ta) + len(tb))


def containment(a: str, b: str) -> float:
    """Share of the *shorter* title's words that the longer one also has.

    A finding is often the same defect as a longer, more specific report of it:
    "bounced never increments" against "the 550 is logged as deferred while
    smtp.delivery.result_total{outcome=bounced} stays at rate 0 for the whole
    capture". Dice punishes the length difference; containment does not. It is
    only used above a floor of shared words so that a two-word title cannot
    match everything.
    """
    ta, tb = tokens(a), tokens(b)
    if not ta or not tb:
        return 0.0
    shared = len(ta & tb)
    if shared < 3:
        return 0.0
    return shared / min(len(ta), len(tb))


def closeness(a: str, b: str) -> float:
    """How likely two titles are the same defect: Dice, or containment."""
    return max(similarity(a, b), containment(a, b))


# Two titles are the same defect when they are close on the coefficient above
# *or* when they share a lot of vocabulary and say the same thing in a different
# number of words. The second test exists because the model writes the same
# finding once as a one-liner and once as a paragraph: "Remote 550 rejections
# logged as deferred; bounced counter never increments" scores 0.44 against the
# long version of itself, and both copies reached the report. Four shared content
# words, none of which is a stopword, is a high bar for unrelated defects.
MERGE_THRESHOLD = 0.55
MERGE_SHARED_WORDS = 4
MERGE_FLOOR = 0.40


def same_defect(a: str, b: str, threshold: float = MERGE_THRESHOLD) -> bool:
    score = closeness(a, b)
    if score >= threshold:
        return True
    return score >= MERGE_FLOOR and len(tokens(a) & tokens(b)) >= MERGE_SHARED_WORDS


@dataclass
class Finding:
    id: str
    title: str
    category: str
    severity: str
    sources: list[str] = field(default_factory=list)
    evidence: list[dict] = field(default_factory=list)
    expected: str = ""
    actual: str = ""
    why_it_matters: str = ""
    confidence: str = "medium"
    status: str = "open"
    known_issue: str | None = None
    verdict: str | None = None
    oracle_check: str | None = None
    repro: str = ""

    def to_yaml(self) -> dict:
        return {
            "id": self.id, "title": self.title, "category": self.category,
            "severity": self.severity, "status": self.status,
            "sources": self.sources, "confidence": self.confidence,
            "known_issue": self.known_issue, "verdict": self.verdict,
            "oracle_check": self.oracle_check,
            "expected": self.expected, "actual": self.actual,
            "why_it_matters": self.why_it_matters,
            "evidence": self.evidence,
            "repro": self.repro,
        }

    @property
    def sort_key(self) -> tuple:
        return (STATUS_ORDER.get(self.status, 9), SEVERITY_ORDER.get(self.severity, 9),
                self.title.lower())


class KnownIssues:
    """The findings that are already documented for the dataset author."""

    def __init__(self, entries: list[dict]):
        self.entries = entries

    @classmethod
    def load(cls, path: Path) -> "KnownIssues":
        if not path.exists():
            return cls([])
        raw = yaml.safe_load(path.read_text(encoding="utf-8")) or {}
        # A fixed issue is a record, not a silencer: once the defect is closed, a
        # report of the same symptom is a regression and must surface as new work.
        return cls([e for e in (raw.get("issues") or [])
                    if (e.get("status") or "open") != "fixed"])

    def match(self, title: str, category: str = "") -> dict | None:
        best, best_score = None, 0.0
        for entry in self.entries:
            # A regex is the only reliable way to pin a title that is mostly
            # numbers ("queue_age_seconds jumps 14340 -> 170460"): the alias list
            # would have to be rewritten every time a sample moved.
            if any(re.search(p, title, re.I) for p in entry.get("patterns") or ()):
                return entry
            score = closeness(title, entry.get("title", ""))
            for alias in entry.get("aliases") or []:
                score = max(score, closeness(title, alias))
            if category and entry.get("category") == category:
                score += 0.05
            if score > best_score:
                best, best_score = entry, score
        return best if best_score >= 0.45 else None


def from_oracle(checks: list, known: KnownIssues, repro: str) -> list[Finding]:
    out = []
    for check in checks:
        if not check.failed:
            continue
        match = known.match(getattr(check, "defect", "") or check.title, check.category)
        out.append(Finding(
            id="",
            title=getattr(check, "defect", "") or check.title,
            category=check.category,
            severity=check.severity,
            sources=["oracle"],
            evidence=check.evidence or [{"query": "", "observation": check.detail}],
            expected=check.expected,
            actual=check.actual or check.detail,
            why_it_matters=check.detail,
            confidence="high",
            status="known" if match else "open",
            known_issue=match["id"] if match else None,
            oracle_check=check.id,
            repro=repro,
        ))
    return out


# A confirmation is not a finding. The reviewer is asked to keep "checked and
# sound" separate, but models still drop those lines into `gaps`/`misleading`
# often enough that the report filled up with rows nobody could act on ("HTTP
# status mix is plausible ... consistent with the SLO"). Dropping them here keeps
# the finding list to defects, and the wording stays visible in the transcript.
_ALL_CLEAR = re.compile(
    r"\b(consistent with|not (a )?(defect|bug|problem|issue)|no (defect|leak|gap|problem|issue)\b"
    r"|is (correct|plausible|coherent|sound|fine)|correct bcc|as expected|by design"
    r"|matches? (the )?(answer|ground truth|slo))\b", re.I)


def _is_all_clear(title: str) -> bool:
    return bool(_ALL_CLEAR.search(title or ""))


def from_agent(payload: dict, known: KnownIssues) -> list[Finding]:
    review = (payload or {}).get("telemetry_review") or {}
    items = list(review.get("findings") or [])
    for key, category in (("gaps", "missing_data"), ("misleading", "misleading"),
                          ("realism_notes", "unrealistic")):
        for item in review.get(key) or []:
            title = item.get("title") or item.get("missing_signal") or item.get("signal") \
                or item.get("observation") or ""
            if not title:
                continue
            items.append({
                "title": title,
                "category": category,
                "severity": item.get("severity") or "medium",
                "evidence": item.get("evidence") or [],
                "expected": item.get("expected", ""),
                "actual": item.get("actual", ""),
                "why_it_matters": item.get("why_it_matters") or item.get("how_it_misleads") or "",
                "confidence": item.get("confidence") or "medium",
            })
    out = []
    for item in items:
        title = str(item.get("title") or "").strip()
        if not title or _is_all_clear(title):
            continue
        match = known.match(title, item.get("category", ""))
        out.append(Finding(
            id="",
            title=title,
            category=item.get("category", "other"),
            severity=_severity(item.get("severity")),
            sources=["investigator"],
            evidence=_evidence(item.get("evidence")),
            expected=item.get("expected", ""),
            actual=item.get("actual", ""),
            why_it_matters=item.get("why_it_matters", ""),
            confidence=item.get("confidence", "medium"),
            status="known" if match else "open",
            known_issue=match["id"] if match else None,
        ))
    return out


# When two reports of one defect disagree, which status wins. Two things drive
# this order. A *documented* verdict ("this is the known issue, or a deliberate
# design choice") is a decision the reviewer made with the oracle in front of it,
# and a second copy of the same finding must not reopen it. Everything else that
# was ruled out (agent error, false positive) outranks "open", because "open"
# only means nobody has looked at this copy yet. `open` outranks `unreviewed`
# for the same reason: a finding the judge ignored is still work.
STATUS_PRECEDENCE = {
    "known": 0,
    "intentional": 1,
    "agent_error": 2,
    "rejected": 2,
    "false_positive": 3,
    "unsupported": 4,
    "open": 5,
    "unreviewed": 6,
}


def _merge_status(a: str, b: str) -> str:
    return a if STATUS_PRECEDENCE.get(a, 9) <= STATUS_PRECEDENCE.get(b, 9) else b


def merge(findings: list[Finding], threshold: float = 0.55) -> list[Finding]:
    """Collapse findings about the same defect, keeping the best evidence."""
    merged: list[Finding] = []
    for finding in findings:
        target = None
        for candidate in merged:
            if same_defect(candidate.title, finding.title, threshold):
                target = candidate
                break
        if target is None:
            merged.append(finding)
            continue
        target.sources = sorted(set(target.sources) | set(finding.sources))
        target.evidence = _dedupe_evidence(target.evidence + finding.evidence)
        for attr in ("expected", "actual", "why_it_matters"):
            if not getattr(target, attr) and getattr(finding, attr):
                setattr(target, attr, getattr(finding, attr))
        if SEVERITY_ORDER.get(finding.severity, 9) < SEVERITY_ORDER.get(target.severity, 9):
            target.severity = finding.severity
        if finding.known_issue and not target.known_issue:
            target.known_issue = finding.known_issue
        # A merged finding is one row in the report, so it needs one status. Two
        # copies of one defect used to survive as separate rows with opposite
        # verdicts (open and intentional), which read as two defects and inflated
        # the open count by exactly the amount of the duplication.
        target.status = _merge_status(target.status, finding.status)
        if finding.status == "known":
            target.known_issue = target.known_issue or finding.known_issue
        if finding.verdict and not target.verdict:
            target.verdict = finding.verdict
    for i, finding in enumerate(sorted(merged, key=lambda f: f.sort_key), 1):
        finding.id = f"F-{i:03d}"
    return sorted(merged, key=lambda f: f.sort_key)


def apply_verdicts(findings: list[Finding], payload: dict, known: KnownIssues) -> list[Finding]:
    """Fold the judge's per-finding verdicts into the findings.

    This runs *before* :func:`merge`, not after. The judge reviews the
    investigator's answer, so it returns one verdict per finding the investigator
    reported; if two of those are the same defect and get opposite verdicts, only
    the merge step can decide which one describes the row, and it can only do
    that while both are still separate. Applying verdicts to already-merged rows
    dropped one of the two on the floor.
    """
    verdicts = (payload or {}).get("finding_verdicts") or []
    by_title = {v.get("title", ""): v for v in verdicts if v.get("title")}
    for finding in findings:
        verdict = by_title.get(finding.title)
        if verdict is None:
            best, score = None, 0.0
            for title, candidate in by_title.items():
                s = closeness(finding.title, title)
                if s > score:
                    best, score = candidate, s
            verdict = best if best is not None and same_defect(finding.title, best.get("title", "")) else None
        if verdict is None:
            # No verdict is not a vote for "open": nothing was said about this
            # finding at all. Saying so is what stops an ignored item from being
            # counted as confirmed work for the next round.
            if finding.status == "open":
                finding.status = "unreviewed"
            continue
        finding.verdict = verdict.get("verdict")
        if verdict.get("approved_severity"):
            finding.severity = _severity(verdict["approved_severity"])
        if verdict.get("known_issue"):
            finding.known_issue = verdict["known_issue"]
        if finding.verdict in ("known",):
            finding.status = "known"
        elif finding.verdict in ("false_positive", "agent_error"):
            finding.status = finding.verdict
        elif finding.verdict == "intentional":
            finding.status = "intentional"
        elif finding.known_issue:
            finding.status = "known"
        else:
            finding.status = "open"
    for item in (payload or {}).get("new_findings") or []:
        title = str(item.get("title") or "").strip()
        if not title:
            continue
        match = known.match(title, item.get("category", ""))
        findings.append(Finding(
            id="",
            title=title,
            category=item.get("category", "other"),
            severity=_severity(item.get("severity")),
            sources=["judge"],
            evidence=_evidence(item.get("evidence")),
            expected=item.get("expected", ""),
            actual=item.get("actual", ""),
            why_it_matters=item.get("why_it_matters", ""),
            confidence=item.get("confidence", "medium"),
            status="known" if match else "open",
            known_issue=match["id"] if match else None,
        ))
    return sorted(findings, key=lambda f: f.sort_key)


def mark_unreviewed(findings: list[Finding]) -> list[Finding]:
    """Nothing was reviewed, so say that instead of calling everything confirmed.

    A judge that returns nothing (provider outage, unparseable verdict) used to
    leave every finding `open`, which reads as "confirmed work for the next round"
    when in fact no reviewer ever looked. The distinction matters most in exactly
    that case: an unrunnable judge is not evidence of nine defects.
    """
    for finding in findings:
        if finding.status == "open" and finding.verdict is None:
            finding.status = "unreviewed"
    return findings


def _severity(value) -> str:
    text = str(value or "medium").lower().strip()
    return text if text in SEVERITY_ORDER else "medium"


def _evidence(raw) -> list[dict]:
    out = []
    for item in raw or []:
        if isinstance(item, str):
            out.append({"query": item, "observation": ""})
        elif isinstance(item, dict):
            out.append({"query": item.get("query", ""), "observation": item.get("observation", "")})
    return out


def _dedupe_evidence(items: list[dict]) -> list[dict]:
    seen, out = set(), []
    for item in items:
        key = (item.get("query", ""), item.get("observation", ""))
        if key in seen:
            continue
        seen.add(key)
        out.append(item)
    return out[:6]
