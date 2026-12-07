Your last answer was prose. Finish now with **one JSON object and nothing else**,
matching this shape. Use empty lists where you found nothing; do not invent
findings to fill a category.

```json
{
  "diagnosis": {
    "summary": "...",
    "timeline": [{"time": "...", "event": "...", "evidence": "..."}],
    "root_causes": [{"cause": "...", "confidence": "high", "evidence": ["..."]}],
    "impact": "...",
    "detection_gap": "...",
    "what_would_have_helped": ["..."],
    "unanswered_questions": ["..."]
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
