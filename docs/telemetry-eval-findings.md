# Telemetry evaluation — findings for the next round

Status: **first pass, `leak-to-field`, 45 m window, seed 20241201.**
Source: deterministic oracle over the raw OTLP capture, plus a code read of the
emitters while building the oracle. The black-box investigator has not run yet
(no endpoint configured), so its findings will be appended in a second pass.

This file is the human-readable companion to `eval/oracle/known_issues.yaml`.
The YAML is the machine-readable list the harness uses to avoid re-reporting a
known defect; this file explains *why* each one matters and what "fixed" means.

Reproduce the whole set with:

```bash
make eval-oracle          # writes eval/reports/<id>/{report.md,findings.yaml,oracle.json}
```

## Summary

| Severity | Count | Theme |
|---|---|---|
| critical | 1 | cumulative counters decrease |
| high | 8 | correlation gaps, overlapping counters, impossible traces, narrative contradictions |
| medium | 7 | host-metric realism, missing denominators, documented-but-absent signals |

Two groups are worth separating:

- **Correctness** (`wrong_data`, `contradiction`): the data says something no real
  system could produce. These break queries and undermine trust.
- **Fidelity** (`unrealistic`, `semconv`, `missing_data`): the data is internally
  consistent but would not come from the system it claims to describe, or would
  not let an SRE answer the question the exercise asks.

## Correctness

### KI-04 · Cumulative counters decrease — **critical**

`check_counter_monotonicity` scans every `sum` series and finds decreases in
`dovecot.imap.login.failures`, `newsletter.recipients` (14 of them),
`node_cpu_seconds_total` — and the two *documented* resets on the business
counters, which are fine.

Cause: these values are recomputed from the current rate instead of integrated.
`node_cpu_seconds_total = CPULoad × story_seconds`, so it falls when the CPU load
falls after the restart. `imap.login.failures = totalIMAP × LoginFailure`, so it
falls when the failure probability drops. `newsletter.recipients{outcome="blocked"}`
is a gauge value published as a counter, and `{outcome="pending"}` decreases by
design.

Why it matters: `rate()` and `increase()` on these series produce garbage, and a
student who checks monotonicity (a real Prometheus habit) finds a counter going
backwards in the *healthy* phase.

Fixed when: every `sum` series is non-decreasing except the single documented
restore reset on `shop.orders.completed` / `shop.revenue.total`, and any
genuinely bidirectional value is a gauge.

### KI-11 · Duplicate (series, timestamp) samples — **high**

`http.client.request.duration` is keyed internally by upstream *and* status but
only emits `server.address`. Two distinct series therefore collapse into one label
set and arrive as two or three points with the same timestamp in one scrape.

Why it matters: Prometheus rejects out-of-order/duplicate samples for a series;
an evaluator sees a latency distribution that cannot exist. It also hides the
5xx dimension of client latency.

Fixed when: `O-no-duplicate-samples` returns zero groups, either by adding the
missing label or by aggregating before emission.

### KI-12 · Child spans extend past their parent — **high**

`transactionalTrace` clamps the caller span with `atMost` but builds the child
from the unclamped `when`, so `SMTP submit` outlives the `POST /checkout` it
belongs to (observed: +7 to +65 ms).

Why it matters: impossible nesting is an instant "this data is fake" signal, and
trace-duration arithmetic in Tempo/Grafana relies on the invariant.

Fixed when: `O-span-parenting` reports zero violations.

### KI-03 · Campaign outcome counters overlap — **high**

`newsletter.recipients` publishes `sent=12400`, `blocked=6700`, `delivered=5700`,
`pending=0`. `sent` is a superset of the others, so the family sums to 24 800 —
twice the campaign size. `pending` is also a gauge published as a counter and
therefore decreases 14 times.

Why it matters: the exercise asks for a failure ratio. Ratios derived from this
family are meaningless, and the "outcomes partition the campaign" claim in
`SCENARIO.md` is false.

Fixed when: outcomes are disjoint stages (or explicitly cumulative stages with
names that say so) and sum to the campaign size.

### KI-02 · Rejection lines drop the recipient — **high**

The queued-as line names `kunde.00036@gmx.ch`; the 550 retry line prints
`to=<kunde@gmx.ch>`. `docs/answers.md` promises a student can match a rejected
message to its queue line; the data does not support it.

Fixed when: the retry line carries the same address that was queued, ideally with
the queue id as well.

### KI-14 · The helpdesk complains days before it is supposed to notice — **high**

`ticketSubject` switches to the mail-complaint set as soon as `LocalBlocked` is
true, which happens on Saturday. The first
`Postfach empfängt seit Samstag keine neuen Mails` ticket appears at story minute
976 (Saturday morning), while the brief, the postmortem and `SCENARIO.md` all say
staff noticed on Monday.

Why it matters: this is the incident's central teaching point — the machine knew
days before the humans did. The helpdesk log currently contradicts it.

Fixed when: mail-complaint subjects are gated on the `imap-degradation` phase (or
Saturday tickets use a subject that does not leak the mail problem).

### KI-01 · "Will retry" has no follow-through — **high**

`mail-relay` logs `send order_confirmation … failed: 452 … (will retry)` and
increments `outcome="rejected"`, but no retry attempt for that message is ever
emitted, and there is no terminal give-up.

Why it matters: the relay's failure looks like a dead end instead of a retry
loop, and the second victim of the incident (confirmations stop leaving) has no
resolution in the data.

Fixed when: a rejected transactional message produces at least one retry attempt
(or an explicit terminal failure), with its own counter and latency.

### KI-15 · The restart's relief cannot be observed — **high for teaching value**

Four story-minutes compress to about eleven wall seconds at `--window 45m`, i.e.
less than the 15 s metric interval. `docs/answers.md` says "`dovecot.imap.command.duration`
returns to baseline for ~4 story-minutes", but there is at most one sample in that
window, and the counter/queue signals never move.

Why it matters: the false-hope lesson is the most subtle part of the incident, and
at the documented default window it is invisible.

Fixed when: either the grace window is long enough to be sampled (e.g. 10+ story
minutes) or the answer key says the restart lesson needs `--window 90m`.

## Fidelity

### KI-13 · Documentation promises signals the emitter does not produce — **high**

`SCENARIO.md` names `newsletter.job.duration` and `delivery.build.failures`;
`docs/answers.md` asks for a queue-age alert and discusses burn rate. None of
these families exist, and `lib/expectations.py` encodes that as
`DOCUMENTED_WITHOUT_EMITTER`.

Why it matters: an exercise that asks a student to alert on a metric that is not
in the data is unfixable by the student.

Fixed when: either the families exist (`postfix.qmgr.queue_age_seconds` is the one
the exercise explicitly wants) or the documentation stops claiming them.

### KI-05 · Login failures have no attempt denominator — **medium**

`imap.login.failures` is `total IMAP commands × failure probability`. There is no
`imap.login.attempts`, so the counter can rise while the failure *rate* falls.

Fixed when: attempts and failures are both emitted, or the metric is renamed to
what it actually measures.

### KI-06 · Host metrics are not node_exporter-shaped — **medium**

`process_open_fds` is labelled by process name (node_exporter cannot do that),
`node_cpu_seconds_total` reports only `mode="user"` (no `cpu`, no `idle`), and
`node_filesystem_avail_bytes` has a single mountpoint. The series cannot be
joined with the cluster's real node_exporter without collisions.

Fixed when: the families follow the collector's shape, and the daily noise series
are present.

### KI-07 · Descriptor pressure falls as the queue grows — **medium**

`process_open_fds = 1024 − 300 × fullness`. Real exhaustion rises with queued
work. An SRE looking for the usual "too many open files" signature sees the
opposite.

Fixed when: open fds grow with queue depth and approach the limit during the
incident.

### KI-10 · Sibling HTTP families carry different dimensions — **medium**

`http.server.request.duration` has method/route/status/server; the count has only
route and status. A join on the extra labels silently drops series.

Fixed when: both families emit the same label set.

### KI-08 · Resource and scope realism is thin — **medium**

`service.version` exists only as a span attribute, there is no `telemetry.sdk.*`,
and the instrumentation scope is literally `shop-sim`. The restore phase claims
"healthy traces resume with a new `service.version`", which no metric can show.

Fixed when: version and SDK identity live on the resource, and the scope name is
plausible for the instrumented stack.

### KI-09 · The dataset names its own fault variant — **high (addressed)**

`shop_sim.variant` / `scenario` / `seed` were on every resource. The harness now
captures blind by default and `--simtags` restores the block for the classroom.

### KI-16 · The catalog service emits nothing — **medium**

`catalog` is in the cast and appears as an upstream label, but no signal carries
`service.name=catalog`. Either it is a service with its own golden signals or it
should not be in the list.

## Deliberate, not defects

These are listed so a future round does not "fix" them:

- `mail01` and `ticketing` emit no spans (no OTel instrumentation; the
  correlation gap is the lesson).
- `smtp.delivery.attempts_total{code="452"}` does not exist (452 is a local
  reject; the counter labels remote replies only).
- A reply code or outcome that never occurred has no series.
- Idle phases produce series gaps.
- One trace covers 12 400 messages, and its submissions are green.
- `300 out of 0` — an absent series is not a zero value.

## Suggested order for the next round

1. **KI-04, KI-11, KI-12** — correctness bugs that break queries and traces.
2. **KI-03, KI-02, KI-01** — make the mail story correlatable end to end.
3. **KI-14, KI-15** — restore the narrative the exercise depends on.
4. **KI-13, KI-05, KI-10, KI-08** — documentation and semantic-convention truth.
5. **KI-06, KI-07, KI-16** — realism polish.

After each group, `make eval-oracle` should show the corresponding check turning
from `fail` to `pass`; the check id is in `known_issues.yaml` (`oracle_check`).

## Second pass (black box)

Not yet run: no LLM endpoint was configured when this file was written. The
harness is ready for it:

```bash
cp eval/config.example.yaml eval/config.yaml   # set llm.base_url / model / api_key_env
make eval                                      # capture → oracle → investigator → judge
```

The investigator's findings and the judge's verdicts will land in
`eval/reports/<run-id>/findings.yaml`; the ones that are genuinely new get folded
into this file and into `known_issues.yaml`, the rest are marked `known` or
rejected.
