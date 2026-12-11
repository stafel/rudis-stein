# Telemetry evaluation — findings for the next round

Status: **four passes complete.** `leak-to-field` (the incident) and `clean-run`
(the control week), seed 20241201, `--window 45m`, `vm` profile.
Source: the deterministic oracle over the raw OTLP capture, a code read of the
emitters, and the black-box investigator runs — [second
pass](#second-pass-black-box), [third
pass](#third-pass-2026-12-08-every-known-issue-closed-and-the-first-usable-judge)
and [fourth pass](#fourth-pass-2026-12-09-the-control-week-and-the-550-heads-up).

KI-01…KI-26 and KI-30…KI-46 are **fixed**; the oracle reports **64/64 on
`leak-to-field`, `clean-run` and `bounce-storm`**, at `--window 45m` and
`--window 15m`. KI-27 (the compressed
replay's artefacts), KI-28 (the 550 retry is the fault, not a defect) and KI-29
(healthy 500s at `ERROR`) are deliberate and stay in `known_issues.yaml` so a
later round classifies them instead of re-filing them.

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
| (third pass) medium | 3 | the disclosure is not alertable, the database log is silent, a gauge reads as a formula |
| (fourth pass) high | 1 | the control week contained the incident's failed pipelines |
| (fourth pass) medium | 1 | every relay Message-ID borrowed the campaign id |
| (fifth pass) high | 4 | the CPU counter ran on eighty cores, a cluster layer that did not exist, and a control week whose spool and queue never moved |
| (fifth pass) medium | 3 | descriptors attributed to the wrong process, an incomplete filesystem family, an incomplete CPU mode set |
| (fifth pass, black box) high | 4 | an empty deferred queue through 148 deferrals, error counters with no history, a budget that contradicted its own burn rate, and a judge verdict thrown away |
| (fifth pass, black box) medium | 4 | frozen sibling filesystems, an off-by-one in the campaign fates, a histogram named for the wrong thing, a double-wrapped `rate()` |

KI-01…KI-26 and KI-30/KI-46 are closed. KI-27, KI-28 and KI-29 are open on purpose:
they are deliberate traits, recorded so the next round *classifies* them instead of
rediscovering them (see [the fourth pass](#fourth-pass-2026-12-09-the-control-week-and-the-550-heads-up)).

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

## Fourth pass (2026-12-09): the control week, and the 550 heads-up

The three open items from the third pass (KI-24, KI-25, KI-26) are fixed, the
550-retry question is settled as deliberate, and the harness can now run the
**control variant** — which immediately found two defects in a dataset that had
passed 50/50 oracle checks for two rounds.

### What changed before the runs

| Item | Change |
|---|---|
| **KI-24** | `newsletter.message.header_recipients{newsletter.mode}`: a gauge carrying the addresses in the `To:` header. 1 before the campaign (the developer's test send), 12 400 from the campaign on in `to_field`, 1 throughout in `bcc_ok`. Guarded by `O-disclosure-is-alertable` in both directions |
| **KI-25** | postgres now logs the aftermath: the `AccessExclusiveLock` the `DELETE` waits on, the cancelled slow query (`duration: 30012.418 ms statement: …`), `96 clients waiting for a backend slot` and `could not receive data from client: Connection reset by peer`. Guarded by `O-postgres-aftermath` |
| **KI-26** | `process_open_fds` gets deterministic per-scrape jitter and a delivery-batch sawtooth on top of the unchanged trend: **92 distinct values** in 180 samples instead of 17. `O-fd-pressure-direction` now also fails a series with too few distinct values to be a measurement |
| **KI-28** | The 550-retry item is recorded as **deliberate** — see below |
| **KI-29** | Healthy sporadic 500s stay at `ERROR` — see below |

### The heads-up: a 550 that is retried is the fault, not a defect

Every run so far filed "550 logged as `deferred`, `bounced` never increments" as
a defect, and the judge ruled it `intentional` twice — but a *second copy* of the
same finding stayed `open`, so it reached the work list anyway. Three things
changed:

1. `KI-28` records it, with the reason, in `known_issues.yaml`.
2. Two titles that are the same defect now collapse into one row, and when two
   copies carry opposite verdicts the recorded decision wins
   (`STATUS_PRECEDENCE` in `lib/findings.py`). Verdicts are applied **before**
   the merge for that reason.
3. The judge is shown each known issue's *reason*, not just its title, and the
   prompt says a deliberate design choice is `intentional` or `known` — never
   `valid_bug`.

The effect is visible in the final runs: the retry loop is now described as the
mechanism that filled the spool (`diagnosis_verdict.missing`), not filed as a
telemetry defect.

### KI-29: healthy 500s stay at `ERROR`

The decision item from the third pass is closed in favour of keeping the data as
it is. An unhandled 500 is logged at `ERROR` by every web framework, and a shop on
a dependency that occasionally times out has a few in a healthy hour. Downgrading
them to `WARN` would make the log stream a reliable outage detector, which is a
*less* useful dataset: the lesson is that the first `ERROR` line dates nothing and
the status-code rate marks the onset. `O-baseline-500s` keeps both sides honest —
the baseline must produce errors, and the outage must stay an order of magnitude
denser per story minute.

### The harness had to learn about variants

The control run is worthless if the oracle judges it against the incident. Twelve
checks failed on `clean-run` for the absence of the very fault the variant says is
not there. Three mechanisms now carry the contract:

- `APPLIES_WHEN` (in `lib/oracle.py`): a fault-shaped check is **skipped with its
  reason** when the axes say the fault is absent, so a skip reads as "not
  applicable: `mta_fault=none`" rather than as a pass.
- `VARIANT_ABSENT_{LOG_MARKERS,METRICS,SPANS}` (in `lib/expectations.py`): a
  signal that only exists while something is broken is dropped from the inventory
  the oracle demands. A contract test asserts every absent entry really exists in
  the documented list, so a typo cannot silently disable a check.
- `eval/briefs/<variant>.md`: the control run gets a neutral brief. The incident
  brief would tell the investigator to hunt for an outage the capture does not
  contain, and the brief is what it is told *before* it looks.

### What the control week found

Two real defects, both found by a black-box run rather than by reading the code.

| Id | Defect | How it showed up |
|---|---|---|
| **KI-30** | The control week contained the incident's failed rebuild and rollback: `pipeline #1189` (`ambiguous argument 'v1.3.9'`), `pipeline #1190` (`MANIFEST_UNKNOWN`) and `delivery.build.failures = 2`. The phases exist in every variant, so the *events* were emitted unconditionally | An investigator reported "a failing deploy stage with no failure log", and the capture was checked directly |
| **KI-31** | Every relay `Message-ID` was built from the newsletter campaign id: order confirmations carried `NL-2024-11.<hex>@www.rudisautoteile.ch`, so a grep for the campaign returned the whole relay log and the campaign appeared to start four minutes early | The investigator noticed the id before the campaign and called it a namespace collision |
| **log/span duration** | The test send logged `in 4.2s` while its span lasted one story minute | The investigator compared the two and reported a contradiction |

All three are fixed and guarded (`O-control-week-is-quiet`,
`O-message-id-namespace`, `O-duration-scale`). The last one had no issue id: it was
one hardcoded string, fixed in the same round.

### The two runs

Same seed, window, profile and model; only the variant and the brief differ. Both
are `budget_answer`, both produced a verdict (the control run needed
`eval/rejudge.py` after the provider answered 503 twice), and both pass all 56
oracle checks.

| | `leak-to-field` | `clean-run` |
|---|---|---|
| Capture | `20261209T…-leak-to-field-final2` | `20261209T…-clean-run-final2` |
| Tool calls / tokens | 51 / 312 k | 65 / 303 k |
| Scores (timeline, root cause, impact, detection gap, remediation, critique) | 4, 2, 2, 4, 2, 2 | 4, 5, 5, 4, 2, 2 |
| Open / known / rejected-or-intentional / unreviewed | **1** / 1 / 3 / 3 | **0** / 0 / 9 / 1 |

**The control run is the number that matters**: zero confirmed defects on a capture
with no incident, after twelve false alarms on the first attempt. Its one
unreviewed item (no `trace_id` on any log line) is the documented correlation gap,
and four of its five rejected items are `agent_error` — claims it had the evidence
to disprove.

**The incident run is unchanged in the place that matters**: it still gets the shop
outage wrong (pool exhaustion instead of the `DELETE`), which is an investigator
error the answer key already explains, and its telemetry critique is now
`known`/`intentional`/`false_positive` except one arguable item (the `syntax` error
class). What disappeared from the work list is the noise: the 550-retry item, the
compression artefacts, the untraced MTA and the FD smoothness are classified, not
re-filed.

The `remediation` axis stays at 2/5 in both runs, for opposite reasons: the
incident run misses the restart false-hope, the control run says (correctly) that
there was nothing to remediate. That is the axis with the least headroom and the
one to watch on the next round.

### The harness bugs the runs exposed

These were not dataset defects, and they mattered as much as the defect list:

- **A result cut mid-JSON hides whole series.** `query_metric` was truncated at a
  character budget, so the third series in an answer simply was not in the text;
  an investigator concluded the `/var/spool` filesystem "has no series" while it
  was behind 45 points of `/`. Answers now lead with `series_overview` (labels,
  first/min/max/last per series), lose resolution before they lose series, and say
  what was trimmed.
- **A selector on a label that does not exist returns zero lines forever.**
  `{service_name="mail01", body=~"restart"}` matched nothing, and the
  investigator reported "the MTA restart left no trace" — the line was there, the
  label does not exist (the body is filtered with `|=`/`|~`). The warehouse now
  raises a query error that names the selectable labels.
- **An ignored finding is not an `open` one.** A finding the judge never mentions
  is now `unreviewed` and reported separately, instead of counting as confirmed
  work.
- **Confirmations are not findings.** The reviewer is asked to keep "checked and
  sound" in its own list, and a title that reads as an all-clear is dropped rather
  than filed as a defect.
- **A failed judge is not nine defects.** When the judge returned HTTP 503 twice
  in the control run, every finding stayed `open` — i.e. "confirmed work" — with
  no verdict and no scores. The run now says so in the header and marks the
  findings `unreviewed`, and `eval/rejudge.py <run-dir>` re-runs only the judge for
  a finished run, because by then the capture, the oracle and the whole
  investigation are already paid for.
- **A log duration and its span have to agree once scaled.** The test send logged
  `in 4.2s` while its span lasted one story minute (2.7 s wall, or 60 s at 1x) —
  two different numbers for one event. The log now quotes the story duration and
  the span carries that same story duration scaled, so the pair is consistent
  under the compression the brief documents. `O-duration-scale` checks the ratio.

### Additions to "Deliberate, not defects"

- A permanent 550 that the MTA retries instead of bouncing (KI-28) — this is the
  incident.
- Healthy sporadic 500s at `ERROR` (KI-29).
- The compressed replay's rescaled durations and collapsed phases (KI-27).
- Compression artefacts are matched by **regex** now
  (`patterns:` in `known_issues.yaml`): the titles of that defect are mostly
  numbers, and the alias list never kept up.

## Fifth pass (2026-12-10): the machine and cluster layer

The first four rounds were driven by black-box runs: an investigator got stuck,
so a signal was missing or contradictory. This round started from the other
direction - reading the emitters against what a real `node_exporter`, a real
process exporter and a real cluster report - and found seven defects that four
rounds of oracle-green captures could not see, because every check compared a
series with itself.

Two of them are the ones a competent SRE spots in the first minute with the data
in front of them: a CPU counter that implies **eighty cores on a four-core host**
(42 800 at a collapsed gap), and a control week that pushed **12 755 messages
through a spool whose gauge never changed from 18 432 bytes**.

| Id | Defect | What it looked like | Guard |
|---|---|---|---|
| **KI-32** | CPU integrated in story seconds and broadcast to every core | `rate()` implies 80 cores; four identical curves | `O-cpu-slope` |
| **KI-33** | The exporter's process collector reported Postfix's descriptors; no process age | 1 024 descriptors for a process it cannot see; the restart was one log line | `O-node-exporter-shape`, `O-restart-is-observable` |
| **KI-34** | Filesystem family was `avail` only; the ENOSPC path named a different mountpoint | no fullness ratio, no inodes; `/var/spool/postfix` vs `/var/spool` | `O-spool-accounting`, `O-enospc-follows-spool` |
| **KI-35** | Four CPU modes, user time leading an I/O-bound incident | no `nice`/`irq`/`softirq`/`steal`; "CPU saturated" instead of "waiting on the disk" | `O-cpu-modes` |
| **KI-36** | Declared cardinality ignored the labels that multiply it | `plan` said 206 series for a scrape of 351 | `TestDeclaredCardinalityMatchesTheCapture` |
| **KI-37** | `kubectl` in the deploy log, no cluster telemetry | no `k8s.*`, no pod, no container CPU; a rollout claiming three replicas that did not exist | `O-cluster-identity` |
| **KI-38** | The control week's spool and queue never moved | 12 755 messages into a gauge pinned at 18 432 bytes | `O-spool-follows-mail`, `O-queue-drains-when-healthy` |

### What the two captures look like now

| | `leak-to-field` | `clean-run` |
|---|---|---|
| Oracle | **62/62 pass** | **62/62 pass** (20 skip: fault-shaped checks) |
| Metric points | 66 545 | 66 090 |
| CPU | 4 cores × 8 modes, iowait 144 s vs user 66 s at the busiest interval | same modes, iowait 52 s vs user 24 s |
| Spool | 20 GiB pinned, `avail` 0, `free` 1.08 GiB of reserve | 6 GiB peak of 20, back to baseline |
| Queue | 6 607 peak, never drains, age 4.3 days | 1 950 peak, drains to 0, age 0 |
| Descriptors | qmgr 119 → 971 of 1024, 93 distinct values | qmgr stays low |
| Restart | uptime resets once, at story minute 6587 | same |
| Cluster | 10 pods on 2 nodes, 2 newsletter-worker pods | same |

The `--window 15m` runs pass too, which is the specific thing KI-32 was about:
the counter is now measured against the story clock, so the check does not depend
on the compression.

### What is still thin

Nothing in the dataset contradicts itself any more, and the oracle is green on
every variant it can describe. What is left is scope, not correctness:

- **The `bounce-storm` and `spam-block-loop` presets are not gated by the
  contract.** The oracle reports seven or eight failures on `bounce-storm`
  (missing `status=deferred`, a queue that never grows, an invisible rejected
  series), all of them pre-existing and all of them "this check describes the
  retry variant". `APPLIES_WHEN` and `VARIANT_ABSENT_*` cover `clean-run`; the
  other two presets need the same treatment before they can be compared.
- **The cluster layer has one node per pod and one replica per deployment.** That
  is honest for a shop this size, but it means a rolling update, a node drain and
  a replica that is not ready cannot be shown. A `node_down` axis would be the
  natural next exercise.
- **The model-backed half of the harness was not run this round** (no API key in
  this environment). The oracle and the Go contract tests are the whole verdict
  here; the investigator and judge have not seen the new families yet. Expect the
  telemetry critique to move, because two of its recurring findings (flat queue
  gauges, impossible CPU slope) are now not just fixed but *checkable*, and one
  previous `agent_error` (the control week's flat spool) was the dataset's fault
  after all - KI-38 says so explicitly.

## Fifth pass, second half (2026-12-10): what the two black-box runs found

The machine and cluster work above was verified by the oracle first and by two
full model-backed runs second. Those runs are the point of this section: **six of
the eight defects below were invisible to 62 green oracle checks** and were found
by an investigator reading the data, and **two of them the judge initially
overruled** because the check that should have settled the question was skipping.

### The two runs

Same seed, window (`45m`), profile (`vm`) and model; only the variant differs.
Both produced a verdict on the first judge attempt and both report **0 open
findings**.

| | `leak-to-field` | `clean-run` |
|---|---|---|
| Oracle | **64/64 pass** | **64/64 pass** |
| Tool calls / tokens | 43 / 302 k | 58 / 300 k |
| Scores (timeline, root cause, impact, detection gap, remediation, critique) | 3, 2, 3, 4, 2, 3 | 4, 5, 5, 4, 3, 2 |
| Open / known / rejected / unreviewed | **0** / 1 / 4 / 2 | **0** / 2 / 4 / 2 |

The four unreviewed items in both runs are confirmations rather than defects -
including the queue age at 4.26 days, which the investigator independently derived
from the compression factor. That is the intended reading of the number.

### What they found

| Id | Defect | How it surfaced |
|---|---|---|
| **KI-39** | `postfix.qmgr.messages{queue="deferred"}` read 0 through a week that deferred 148 messages: greylisting was a rate, never a stock | The investigator filed it; the judge overruled it citing `O-deferred-matches-result`, **which was skipping** because one of the two series was empty. The check was disabled by the exact shape of the defect it existed to catch |
| **KI-40** | `db.client.query.errors_total{error.type="syntax"}` appeared six story minutes into the outage already holding 2 160 errors - KI-23's shape, left in place for the row and error families | "runs at 132/min from the very first datapoint, before any incident" |
| **KI-41** | `/` and `/var/log` frozen at exact powers of two for 180 samples on a host that wrote 45 000 log lines | "avail_bytes is bit-identical at every sample" |
| **KI-42** | The error budget divided the *instantaneous* error ratio by the budget as if it had held for 30 days, so a healthy week lost 24 % while `slo.burn_rate` read 0.2 | Filed as an open finding on the control week, with the arithmetic |
| **KI-43** | A completed campaign reported `pending = 1` forever: float drift floored to 12 399, and in `bounce-storm` the DSNs the rejection created leaked into `delivered` | "Campaign never completes: pending stuck at 1" |
| **KI-44** | `newsletter.campaign.duration` observed one SMTP submission, so its p50 was 4.2 s against a 189 s campaign | "an on-call reading this would think the campaign took 4 seconds" |
| **KI-45** | The report discarded a judge that answered with the axes flat instead of under `scores`: a real verdict silently became "nothing was classified" | `completion_tokens` of exactly 24 000 and an empty Scores table |
| **KI-46** | `rate()` queries came back named `rate(rate(x[5m]))` | "the query engine double-wrapped my rate() expression" |

### What that says about the harness

The pattern repeats KI-17's lesson one level up. A check that compares a series
with itself passes on a dataset where nothing moves, and a check that skips on an
empty series is *silently* absent exactly when the data is most broken. Three
guards were tightened in this round, and each is paired with a negative test that
proves it fires on the old data:

- `O-deferred-matches-result` no longer skips: it fails a capture that deferred
  messages and reports an empty queue.
- `O-counter-appears-with-history` fails an enumerated family that only appears
  once it has fired.
- `O-slo-budget-matches-burn` fails a budget and a burn rate that disagree by an
  order of magnitude.

### What is still thin

- **`bounce-storm` and `spam-block-loop` needed the contract relaxed to pass.**
  Five checks described `retry_on_550` and were being run against every variant;
  `APPLIES_WHEN` and `VARIANT_ABSENT_LOG_MARKERS` now cover `bounce_after_5xx` as
  well. That is a real narrowing of what the oracle asserts on those presets -
  correct, but it means the bounce variant is checked less thoroughly than the
  incident, and `spam-block-loop` still has no run at all.
- **The judge's per-finding verdicts are still lost to truncation.** KI-45 makes
  the *scores* survive a flat answer, but a 24 000-token cap that truncates the
  verdict list leaves `finding_verdicts` empty, and the run reports every finding
  as `unreviewed`. The scores are now visible, which is what made this diagnosable
  at all, but the verdict list needs the same treatment.
- **The cluster layer is present and unused.** Both investigators listed
  `kube-state-metrics` and one queried `container.cpu.usage` and
  `postfix.process.uptime_seconds`, but no run reasoned about pods, nodes or
  container memory. `describe_dataset` now names the three signal layers, which is
  the cheapest available nudge; whether it works is the next run's question.
- **No black-box run is green on `remediation`.** 2/5 and 3/5 in this pair; it is
  the axis with the least headroom, as the fourth pass said.

## Sixth pass (2026-12-10): golden signals and the four mail-monitoring mistakes

This round was driven by a question rather than a defect: **can a student train
the four golden signals on this estate, and do the four classic mail-monitoring
mistakes actually show up as mistakes?** The answer is now yes for both, with two
exceptions noted below.

### Golden signals, per service

| Service | Latency | Errors | Traffic | Saturation |
|---|---|---|---|---|
| `shop-web`, `shop-api`, `cart`, `catalog`, `checkout`, `customer-account` | histogram by route+status | status label on the counter | `request.count` | `active_requests` + container |
| `mail01` | IMAP histogram | `attempts_total{code}`, `local.status_total` | `received_total{origin}`, attempts | queue (by name) + age, spool, FDs, CPU |
| `postgres` | query histogram | `errors_total{error_type}` | rows, connections | pool usage/max/waiting |
| `mail-relay` | `send.duration{kind,outcome}` | same label set | `messages.sent{kind}` | container |
| `newsletter-worker` | job + submit duration | `recipients{outcome}` | `campaign.pending` | container |
| `delivery` | pipeline duration | `build.failures` | — | container |
| `customer-account` | sign-in + reset | `login.failures` **with** `login.attempts` | `login.attempts`, `password_reset.requested` | container |
| `ticketing` | — | — | tickets/min | — |

`O-golden-signals-per-tier` fails a tier in the request path that answers no
requests `measurably`, and `O-failure-has-a-denominator` fails a failure counter
with nothing to be a rate of. `checkout` and `customer-account` were added this
round for exactly that reason: both carried business meaning (`shop.orders.completed`
is the data-loss proof; sign-in is the customer-side face of the mail outage) and
neither exported a single golden signal of its own.

### The four mistakes, and what refutes them

| Mistake | Refuted by |
|---|---|
| Alert on queue depth without queue age | depth fires on the healthy week (peak ~1 950) and says nothing in the incident (pinned 6 607); age is 0 vs 368 220 s |
| Combine all providers into one rate | `provider.class` split: the `blocklist` provider refuses from its first attempt, the `greylist` one answers `450 4.2.0` first, so their permanent-failure shares differ (23 122 vs 19 819 of 26 425) and their onsets differ |
| Treat every 4xx as reputation damage | two 4xx classes, neither reputation: `450 4.2.0 Greylisted` and `452 4.3.1 Insufficient system storage` (our own disk). `provider_tempfail_total` is separate from `provider_permfail_total`, and every tempfail has a log line naming host, DSN class and queue id |
| Change a setting before naming the stream | `received_total{origin=submission\|inbound}` and `messages{queue=active\|deferred\|incoming}`; the campaign's deferred backlog and the shop's submissions are two streams on one MTA |

### What the passes cost, and what they found

Seven commits, seven oracle checks added, and one flaw the *investigator* caught
that the oracle could not: the first version of the queue split emitted an
unlabelled total **next to** its own labelled parts, so `sum(postfix_qmgr_messages)`
reported a number no queue ever held and doubled during the incident it was
watched for. That is KI-03's overlap pattern, reintroduced. The fix removes the
total and the now-redundant `postfix.qmgr.messages_deferred` — `messages{queue}`
is the only series, `sum by ()` over it is the headline, and `O-queue-split-partitions`
asserts the parts partition rather than exceed it.

Two smaller things the black-box runs surfaced, both now fixed:

- **The brief described a failure mode the data does not have.** It said the shop
  "stopped responding / pages time out"; the shop fails *fast* (500s in 60–200 ms)
  on an exhausted pool. An investigator correctly flagged the contradiction, so
  the brief now says only "customers see an error page", which is what a helpdesk
  would actually relay.
- **`feature_flag_disable` is a correct remediation**, so demanding the failed
  pipeline, the rollback and the destructive-statement markers on that variant
  reported a well-handled week as missing data. `spam-block-loop` now passes
  from one source of truth (`_CLEAN_OPERATOR_ACTIONS`) rather than two hand-kept
  copies of the same list.

### Still thin

- **`ticketing` has one metric and no severity.** A critical data-protection
  ticket is only a log line, so "was it urgent" is unqueryable. It is the last
  service with no golden signals at all, and the case for adding them is weaker
  than for `checkout` was — the helpdesk is a bought product and its API exposes
  what it exposes.
- **`delivery` has no traffic signal.** Pipeline count is derivable from the
  duration histogram's sample count, which is not a thing anyone does.
- **There is no reputation signal anywhere.** "Are we on a blocklist" is
  deliberately unanswerable, which is a lesson in itself but worth saying out
  loud in the exercise rather than leaving a student to conclude the data is
  missing.

## What to do next

- **Run the pair again on the next round of fixes.** Both captures are cheap; the
  number to watch is `agent_error` (claims the investigator had the evidence to
  disprove) on the incident run, and the *absence* of confirmed findings on the
  control run.
- **The control run's unreviewed item is the correlation gap, again.** `trace_id`
  is null on every log line, which is deliberate for `mail01`/`ticketing` but not
  for the tiers that *are* traced; a log→trace join for `shop-web`/`shop-api` is
  worth having, and there is a passing check to write for it.
- **The maintenance restart's only trace is one `master: restart requested` line**
  — no restart counter, no process uptime. A `process_uptime_seconds` gauge would
  make "the service restarted" observable without a log grep, and it is the one
  planned action of the control week that the data barely records.
- **The helpdesk log has 626 lines that no check reads.** Its subjects are the
  human-detection signal; the oracle only counts `ticketing.tickets.created_total`.
- **Add a second incident variant to the comparison** (`bounce-storm` is the
  natural one: same queue, correct protocol handling). The variant machinery is
  data-driven now, so this is a brief plus an `APPLIES_WHEN` review.
