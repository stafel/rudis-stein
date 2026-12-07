# Telemetry evaluation harness

A black-box harness that asks an LLM to act as the on-call SRE, investigate the
simulated incident **through query tools only**, and then review the telemetry
itself for wrong, missing, unrealistic and misleading signals.

It exists because reading the emitter cannot tell you whether the data *works*.
The only way to know is to hand it to somebody who does not know the answer and
watch where they get stuck.

```
shop-sim load --capture DIR        ← the OTLP records a collector would receive
        │
        ├── SQLite warehouse  ──► read-only query tools ──► investigator ──┐
        │                                                                  │
        ├── deterministic oracle ──────────────────────────────────────────┤
        │                                                                  ▼
        └────────────────────────► judge ──► findings.yaml + report.md
```

No collector, no Prometheus/Loki/Tempo, no container runtime. The simulation
writes JSONL and the harness queries it directly, so the whole thing runs on a
laptop with Python and Go.

## Quick start

```bash
make eval-deps                       # PyYAML + pytest into .venv
make eval-oracle                     # deterministic checks only, no model, no cost
make eval                            # the full run (needs an LLM config)
```

The first run builds `bin/shop-sim`, captures a 45-minute compressed replay of
the default `leak-to-field` variant (about 290k log lines, 200k spans, 15k
metric points), loads it into `eval/reports/<run-id>/warehouse.db`, and writes
`report.md`, `findings.yaml`, `oracle.json` and `transcript.json` there.

## Configuration

Copy `config.example.yaml` to `eval/config.yaml` (git-ignored) and fill in the
endpoint. Anything OpenAI-compatible works:

```yaml
llm:
  base_url: https://api.deepseek.com/v1
  model: deepseek-chat
  api_key_env: DEEPSEEK_API_KEY     # or `api_key:` for a local endpoint
  supports_tools: auto              # probe function calling, fall back to JSON

budgets:
  max_wall_seconds: 1800            # stop the investigator after 30 minutes
  max_total_tokens: 400000          # hard token ceiling for the run
  max_tool_calls: 120               # stops repeated querying
  answer_reserve: 0.25              # share of each budget kept for the verdict
  answer_max_output_tokens: 12000   # the verdict needs more than a working turn
```

**The run always gets to answer.** Investigation stops at `1 - answer_reserve` of
any budget (tokens, tool calls, wall clock, steps) and the rest is spent on the
final JSON verdict, with tools switched off. Three things make that affordable:

- the reserve is measured, not assumed: the next call has to resend the whole
  transcript, so the trigger accounts for the size of the last turn;
- tool results are **shortened for the answer turn only**
  (`answer_tool_result_chars`), which is where the transcript cost comes from;
- the verdict gets its own output cap, because a working turn's 4000 truncates
  the object into something no parser can read.

A run that exhausts a budget mid-query used to end with an empty answer and a
0/5 on every judge axis. It now ends with `stop_reason: budget_answer` and
whatever the investigator had established. Set `answer_reserve: 0` for the old
hard-stop behaviour.

`stop_reason` in `run.json` (and in the report header) is one of `final`,
`budget_answer` (cut short, answer captured), `budget` (cut short, no answer),
`max_steps`, `unstructured`, `empty` or `llm_error`.

Environment variables win over the file: `LLM_BASE_URL`, `LLM_API_KEY`,
`LLM_MODEL` (and the `JUDGE_*` equivalents, plus `EVAL_MAX_*` for the budgets).
For a quick local check, `base_url: http://localhost:11434/v1` with any model
name and no key points at Ollama.

**Every knob that costs money is a setting.** A run with no `base_url` still
produces the oracle report; the investigator and judge are simply skipped with a
message.

## What each piece does

| Piece | Responsibility |
|---|---|
| `shop-sim load --capture` | writes the OTLP requests as `metrics.jsonl`, `logs.jsonl`, `spans.jsonl` plus a `run.json` sidecar (the answer key of the run) |
| `lib/capture.py` | loads the JSONL into SQLite with indexes |
| `lib/warehouse.py` | read-only query surface: metric expressions, histogram quantiles, log search, span search, trace lookup |
| `lib/tools.py` | the OpenAI tool definitions and the dispatcher; every result is bounded and says so when truncated |
| `lib/agent.py` | the investigator loop: tool calling, JSON fallback, budgets, transcript |
| `lib/oracle.py` | deterministic checks against the documentation and the laws of telemetry |
| `lib/judge.py` | second model that scores the investigation, classifies every finding and adds what was missed |
| `lib/findings.py` | normalisation, deduplication and matching against `oracle/known_issues.yaml` |
| `lib/report.py` | `findings.yaml` (for the next coding round) and `report.md` (for a human) |

## Blind by default

The capture omits the `shop_sim.*` identity attributes unless `--simtags` is
passed, so the investigator cannot read the fault variant off a resource instead
of investigating. The `run.json` sidecar keeps the variant, the axes and the
phase table; only the oracle and the judge read it.

## The compression is stated, not hidden

The dataset is a compressed replay: 987 active story-minutes are mapped onto 45
wall-clock minutes and idle phases are collapsed. The investigator's system
prompt says so explicitly, and `describe_dataset` reports the compression factor.
The instruction is to treat ordering, shape and causality as meaningful and
absolute durations as scaled, and **not** to report the compression as a defect.

## Query surface

The warehouse is close to, but smaller than, PromQL/LogQL. That is deliberate: a
query failure should teach something about the data, not about a parser.

```text
query_metric       name{label="v", label=~"re"}
                   rate(name[5m]) | increase(name[1h]) | delta(gauge[1h])
                   sum by (a,b) ( ... ) | avg | min | max | count
query_histogram    quantiles of a histogram family, merged over a group
query_logs         {service_name="mail01", severity=~"WARN|ERROR"} |= "550" != "sent"
count_logs         the same selector, counted per time bucket
search_traces      service, span name, status, duration, attribute filters
get_trace          the span tree of one trace
```

Metric names are OTLP names with dots; the Prometheus underscore form is accepted
everywhere. Unit suffixes and `_total` rewrites are **not** applied, so naming
problems stay visible instead of being papered over.

## Findings

`findings.yaml` is the hand-off to the next coding round. Every finding carries:

- a stable id and a defect-shaped title,
- category (`wrong_data`, `missing_data`, `contradiction`, `misleading`,
  `unrealistic`, `naming`, `semconv`, `other`) and severity,
- `expected` vs `actual`, the evidence query, and why it matters,
- its sources (`oracle`, `investigator`, `judge`),
- `known_issue` when it matches `oracle/known_issues.yaml`,
- a reproduction command.

Findings that match a known issue are marked `known` and are not counted as new
work. That is what stops the next round from fixing the same thing twice.

## Variants and scope

The harness currently evaluates **`leak-to-field` only**, at `--window 45m`, with
the full-volume `vm` profile. The oracle reads the variant's axes from the
capture sidecar, so adding a variant means adding its contract to
`lib/expectations.py` (`VARIANT_CONTRACT`, `VARIANT_LOG_MARKERS`) and a brief.

## Tests

```bash
make eval-test
```

The suite covers the query parser, the warehouse, the tool dispatcher, the
investigator loop with a scripted fake model (tool calling *and* JSON fallback,
including budget exhaustion), the findings merge, and a contract test that keeps
`lib/expectations.py` in step with `internal/model/metrics.go` and the answer key.

## Limits worth knowing

- The warehouse is not Prometheus. `histogram_quantile` is a tool, not an
  expression, and there is no `subquery`, `offset` or `without`.
- Log filtering is substring/regex on the body plus label equality. No
  `pattern`/`json` parsers.
- The judge does not query the data; it reasons over the investigator's report
  and the oracle's findings. That keeps its cost bounded and its role clear.
- **The judge needs room to answer.** The verdict is a large JSON object and a
  reasoning model spends most of its output getting to it, so the cap is 24k
  tokens and the timeout 900 s (`judge.max_output_tokens` / `judge.timeout_s`).
  A verdict that times out or parses as nothing is retried once with an excerpt
  of the answer and a request for a compact object, because by then the
  investigation is already paid for and an unclassified run teaches nothing.
  `judge.json` records `errors` and the usage of every attempt.
- **Two captures, one story.** `eval/config.redherrings.yaml` runs the same
  incident with the trap enabled (`--nasty redherrings`), which adds metrics that
  correlate with the incident without explaining it. Compare it against the clean
  run: the useful number is `agent_error` in the judge's verdicts, the count of
  claims the investigator had the evidence to disprove. Results of both are in
  `docs/telemetry-eval-findings.md`.
- One capture is one run. Cross-variant comparison (for example
  `leak-to-field` vs `clean-run` as a false-positive test) is still the next step.
