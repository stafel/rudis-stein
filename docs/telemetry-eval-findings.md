# Telemetry evaluation — findings for the next round

Status: **three passes complete, `leak-to-field`, seed 20241201.**
Source: the deterministic oracle over the raw OTLP capture, a code read of the
emitters, and three black-box investigator runs — [second
pass](#second-pass-black-box) and [third pass](#third-pass-2026-12-08-every-known-issue-closed-and-the-first-usable-judge).

KI-01…KI-23 are all **fixed**; the oracle reports 50/50. KI-24…KI-27 are the
open items the last two runs produced, with their evidence, and are the starting
point for the next round.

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
| (second pass) high | 2 | the queue metric reads empty, and the disk accounting contradicts itself |
| (second pass) medium | 3 | the API tier is un-locatable, signal order, counters that vanish |

All twenty-three are closed except KI-08.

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

## The order they were fixed in

1. **KI-04, KI-11, KI-12** — correctness bugs that break queries and traces.
2. **KI-03, KI-02, KI-01** — make the mail story correlatable end to end.
3. **KI-14, KI-15** — restore the narrative the exercise depends on.
4. **KI-13, KI-05, KI-10, KI-08** — documentation and semantic-convention truth.
5. **KI-06, KI-07, KI-16** — realism polish.

After each group, `make eval-oracle` turns the corresponding check from `fail` to
`pass`; the check id is in `known_issues.yaml` (`oracle_check`). The fix log below
records what actually closed each one.

## Second pass (black box)

Run on `leak-to-field` with `mistral-large-latest` as investigator and judge,
`--window 15m`, `--profile small`, seed `20241201` (`eval/reports/20261207T183216Z-leak-to-field`).
The investigator used 34 tool calls and 133 k tokens and stopped with
`budget_answer`, so the verdict exists but the investigation was cut short.

Its value was not the diagnosis - the oracle had already verified the mechanism -
but the five things a competent reader got *stuck* on. They are the defects the
first pass could not see, because they are only defects from the seat of somebody
who has to answer a question with the data.

| New | What the investigator could not do | Promoted to |
|---|---|---|
| F-001, F-006 | Read the queue depth: `postfix.qmgr.messages` said 0 while 6 600 messages were stuck | KI-19 |
| F-002, F-007 | Reconcile `queue_bytes` (21.5 GB) with a 20 GiB spool that reports full | KI-20 |
| F-008, F-009 | Locate the shop outage: `shop-api` had only an outbound client histogram | KI-21 |
| F-011 | Order the two signals: the deferred queue was never above zero before the first 550 | KI-22 |
| F-012 | Tell "no traffic" from "no data": a counter disappeared when its traffic paused | KI-23 |

The rest of its open findings were duplicates of each other (the same queue
observation filed four times) or already-known issues worded differently, which is
what the alias list in `known_issues.yaml` exists for.

Two things the second pass also exposed, which are harness findings rather than
dataset ones:

- **The judge could not score anything when the investigator answered `{}`.** Runs
  without an answer produce `0/5` on every axis; the fix is the answer reserve,
  which is now on by default.
- **A run can be `budget_answer` and still be thin.** 34 tool calls is not enough
  to walk the whole capture; the report says so in its header, and the judge's
  score is only meaningful next to `stop_reason`.

## Fix log

Everything above is closed except KI-08. The oracle now reports **0 unexpected
failures over 46 checks**: the only warn left is KI-08 itself (`service.version`
lives on spans, not on the resource, so a deploy cannot be joined to a metric
change), and `O-scope-name` skips because the warehouse cannot see instrument
scopes. Grouped by the commit that closed it, oldest
first, because that is also the order the checks turned green:

1. **Counters** (KI-04): `node_cpu_seconds_total` and `dovecot.imap.login.failures`
   are integrated over their own increments instead of recomputed from a rate;
   `newsletter.recipients{outcome=pending}` became the gauge `newsletter.campaign.pending`.
2. **Duplicates** (KI-11): `http.client.request.duration` emits the status code it
   groups by.
3. **Span nesting** (KI-12): a child's end is derived from its clamped parent.
4. **Newsletter outcomes** (KI-03): `delivered`/`blocked`/`bounced` are terminal
   fates counted where they are decided, so they add up to the campaign; `sent`
   (a superset) is gone.
5. **Rejection correlation** (KI-02): the 550 line names the recipient and the
   queue id of the message it rejected, and the retry ladder keeps both.
6. **Detection gap** (KI-14): mail-complaint tickets are gated on the Monday IMAP
   degradation, not on the mailbox state.
7. **Relay retries** (KI-01, KI-18): a refused message is retried with backoff,
   succeeds when the MTA can store it again, or ends in a terminal failure; the
   send-duration histogram is labelled by `smtp.outcome`.
8. **Disk accounting** (KI-20): admission is bounded by the real spool, so
   `queue_bytes <= spool_used <= spool_max` and `avail = spool_max - spool_used`.
9. **Queue headline and age** (KI-19): `postfix.qmgr.messages` is the whole queue,
   and `postfix.qmgr.queue_age_seconds` says how long it has been stuck.
10. **Mail coverage** (KI-05, KI-22): inbound/delivered counters and login attempts
    alongside failures.
11. **Shop coverage** (KI-16, KI-21): every HTTP tier exports the semconv pair.
12. **Descriptors** (KI-07): usage rises toward the limit as the queue fills.
13. **Host shape** (KI-06): per-cpu/per-mode CPU, every filesystem, no per-process label.
14. **Label symmetry** (KI-10): count and duration share their dimensions.
15. **Deferred populations** (KI-17): the counter is labelled by queue, so the gauge
    and the counter can be compared.
16. **Promised families** (KI-13): `newsletter.job.duration`, `delivery.build.failures`,
    `delivery.pipeline.duration` and `slo.error_budget.remaining` exist.
17. **Restart relief** (KI-15): twenty story-minutes, long enough to be sampled.
18. **Counter continuity** (KI-23): a series keeps reporting after its last event.

KI-08 (resource and scope realism) stays open: `service.version` is still a span
attribute, there is no `telemetry.sdk.*`, and the instrumentation scope is still
`shop-sim`. It is the one remaining item where the data does not look like it came
from an instrumented service.

## Third pass (2026-12-08): every known issue closed, and the first usable judge

Status at the start of this round: **24 known issues, all `fixed`; 50/50 oracle
checks green.** KI-08 was the last one open, and it is now closed.

### What changed before the two runs

| Commit | Change |
|---|---|
| `f39bf24` | **KI-08 closed.** `service.version` per service on the resource, `telemetry.sdk.{name,language,version}`, and nine realistic instrumentation scopes (`otelhttp`, `otelsql`, `postfix_exporter`, `log/slog`, …) instead of one `shop-sim`. The newsletter worker is released `v1.3.9 → v1.4.0` at the deploy, at one scrape, with a new instance id — a release is a new pod, so a deploy is now joinable to a metric change. |
| `fffe7c7` | **Judge.** 180 s → 900 s, output cap → 24k, and a compact retry with an excerpt when the first verdict times out or parses as nothing. |
| `8f5b5b1` | `postfix.local.status_total{status="sent"\|"deferred"}` — delivery fates, so the delivery SLI is a division rather than a flatline. |
| `5f28be0` | ENOSPC lines name the file (`/var/spool/postfix/A3/1F2B/…`) and carry `filesystem.path`, so the log→gauge join is a lookup instead of a guess. |
| `b42d62b` | `customer` logs its logins and password resets; it was a phantom that only appeared as a span parent. |
| `c35d8f4` | `grafana-data` named volume (compose) and a PVC (k3s), so student dashboards and alert rules survive a recreate. |
| `88f82fb` | Judge retry/cap follow-up, and `eval/config.redherrings.yaml` for the hostile variant. |

### The two runs

Same variant, seed, window (45 m) and profile (vm); only the red-herring trap
differs. Both produced a **judge verdict on the first attempt**, which is what
the timeout work was for.

| | Clean (`20261207T230005Z`) | Red herrings (`20261207T230839Z`) |
|---|---|---|
| Capture | default flags | `--nasty redherrings` |
| Tool calls / tokens | 46 / 315 k | 57 / 334 k |
| Judge attempts | 1 | 1 |
| Open / rejected / intentional | 9 / 3 / 3 | 5 / 5 / 3 |
| Scores (timeline, root cause, impact, detection gap, remediation, critique) | 4, 2, 3, 4, 3, 2 | 3, 3, 3, 4, 2, 2 |

The scores moved 2→3 on root cause and 3→2 on remediation; with one sample each
that is inside run-to-run variance and **should not be read as the red herrings
improving reasoning**. The robust signals are the rejection pattern and the cost.

### What the red herrings actually did

They worked, and the evidence is specific rather than impressionistic:

- the investigator queried `db.locks.waiting` directly and wove `db.locks.waiting
  0→1` into its causal timeline for the shop outage, next to the real signal
  (`db.client.connections.waiting 5→96`);
- `agent_error` verdicts rose from **1 to 4** — the judge rejected claims the
  investigator had the evidence to disprove;
- tool calls rose 24 % for the same story.

The most instructive rejection, and the reason the trap is worth keeping:

> `[agent_error] Gap: no per-message recipient-count or header-size metric — the
> To:-header leak exists only as one log line`
> — *"O-campaign-trace passed: the campaign span carries
> `newsletter.recipients=12400` and `newsletter.mode=to_field`. The investigator
> queried logs only and missed the trace attributes."*

**That corrects an earlier claim in this file.** I listed "no metric for the
disclosure" as a real gap in two previous rounds. The data does carry it — on the
campaign span. It is not alertable, which is a different and narrower point, now
recorded as KI-24 below.

### Genuinely open after this round

Carried forward as `status: open` in `known_issues.yaml` so a later round does not
re-file them from scratch.

| Id | Finding | Evidence | Proposed fix |
|---|---|---|---|
| **KI-24** | The newsletter disclosure is not alertable: `newsletter.mode=to_field` and `newsletter.recipients=12400` exist **only** as span attributes. Verified: 0 metric series carry either string. | `select count(*) from metric_points where labels like '%to_field%'` → 0; the campaign span has both | A metric the preventive rule can fire on: `newsletter.header.recipients` gauge (or `mode` as a label on `newsletter.recipients`). Without it, "refuse a campaign with more than N addresses in `To:`" is unimplementable, which is the *prevent* half of the exercise |
| **KI-25** | postgres emits **two log lines** in the entire story (both WARN: the audit line and the restore). No statement log, no lock holder, no slow-query line. | `select count(*) from logs where service='postgres'` → 2 | A handful of `duration: … statement:` lines at the outage onset, and a lock-wait line at the DELETE. Note the judge ruled one variant of this `agent_error` — the audit line *is* the trigger — so this is about the aftermath, not attribution |
| **KI-26** | `process_open_fds` is quantised and ramps too neatly: 180 → 240 → 1020 across 180 samples, **17 distinct values**, then pinned. Reads as scripted. | `count(distinct value)` → 17 | Add jitter and a sawtooth (a delivery closes descriptors), keeping the direction — the direction is right and must not regress |
| **KI-27** | The compressed replay's own artefacts are re-reported as defects **every run**: the `queue_age_seconds` 12× jumps and the collapsed-phase sample gaps. The brief says not to; two runs said so anyway. | clean F-006, hostile F-005/F-008 | Not a dataset change. The fix is harness-side: entries in `known_issues.yaml` (done, below) so the findings are marked `known` instead of consuming attention |

Two items the judge ruled against, recorded so they are not "fixed" by accident:

- **`bounced` never increments while logs say 550** — *intentional* (hostile judge).
  In `leak-to-field` the MTA retries a permanent 5xx instead of bouncing; that
  retry **is** the incident. `result_total{outcome="bounced"} = 0` is correct here.
- **A 550 counted as `deferred` understates permanent failure** — same verdict. It
  is what Postfix does when it retries, and the log embeds the 550 text.

One item open for a decision rather than a fix: healthy sporadic 500s are logged at
`severity=ERROR`, so "first ERROR 500" in the logs predates the real outage by ~25
wall minutes. The judge called it realistic and a `false_positive`; the opposing
argument is that it makes log-derived onset wrong. Either change the healthy 500s
to `WARN`, or keep them and treat "metrics mark the onset, logs do not" as a
deliberate lesson.

### Additions to "Deliberate, not defects"

- Compression artefacts (the `queue_age` jumps, the sample gaps) are the replay,
  **never** a defect. Relative order is meaningful; absolute durations are scaled.
- `mail01`, `ticketing`, `cart` and `catalog` each emit a subset of the signals.
  The asymmetry is the lesson (KI-21 gave every tier metrics; not every tier logs
  or traces).
- `process_open_fds` climbing during the incident is intended; only its smoothness
  is questionable (KI-26).

## What to do next

- **KI-24 first.** It is the only one that blocks an exercise: the preventive
  alert for the disclosure cannot be written against span attributes.
- Then KI-26 (realism, cheap) and KI-25 (postgres aftermath).
- **Cross-variant false-positive test**, still not done and now the biggest gap in
  the harness: run the same investigator against `clean-run` and expect *no*
  findings. A dataset that only looks good against the incident it was built for
  is not yet trustworthy.
- Re-run both captures after the next round of fixes and compare against the table
  above. The number to watch is `agent_error`: it is the count of claims the
  investigator had the evidence to disprove, and it is the most direct measure of
  whether the dataset rewards careful reading.
