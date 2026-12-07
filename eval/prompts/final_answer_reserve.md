Stop investigating. The run has hit its budget ({reason}), so the remaining
allowance is reserved for your answer and **no further tool calls will be
executed** — asking for one only wastes the last turns you have.

Keep it short. The object below has to fit in a few thousand tokens; an answer
cut off mid-object is unparseable and scores zero. Aim for under 1500 words, one
short sentence per evidence entry, and at most six findings — drop a weak finding
rather than overrun.

Finish now with **one JSON object and nothing else**, using the evidence already
in this conversation. Do not claim anything you did not query, and do not invent
findings to fill a category: an empty list is a valid answer.

```json
{
  "diagnosis": {
    "summary": "...",
    "timeline": [{"time": "...", "event": "...", "evidence": "..."}],
    "root_causes": [{"cause": "...", "confidence": "high", "evidence": ["..."]}],
    "impact": "...",
    "detection_gap": "...",
    "what_would_have_helped": ["..."],
    "unanswered_questions": ["what you would have checked with more budget"]
  },
  "telemetry_review": {
    "realism_notes": [{"observation": "...", "why_it_matters": "...", "evidence": ["..."]}],
    "gaps": [{"missing_signal": "...", "why_it_matters": "...", "evidence": ["..."]}],
    "misleading": [{"signal": "...", "how_it_misleads": "...", "evidence": ["..."]}],
    "findings": [{
      "title": "...", "category": "wrong_data|missing_data|contradiction|misleading|unrealistic|naming|semconv|other",
      "severity": "critical|high|medium|low",
      "evidence": [{"query": "...", "observation": "..."}],
      "expected": "...", "actual": "...", "why_it_matters": "...",
      "confidence": "high|medium|low"
    }]
  }
}
```

Partial but honest beats complete but fabricated. Put whatever you did not get to
in `unanswered_questions`.
