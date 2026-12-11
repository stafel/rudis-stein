# shop-sim — design

A **telemetry-only** simulator for the email/newsletter incident described in
`postmortem.md`. It fabricates OpenTelemetry signals (metrics, traces, logs) that
look exactly like the ones a small self-built online shop plus its mail server
would emit during that incident, and pushes them over OTLP to a collector the
students control.

It is a **teaching device**, not an emulator: there is no HTTP listener, no SMTP
client, no database, no mailbox. Nothing that could be probed exists. Only
signals exist.

---

## 1. Goals and non-goals

### Goals

- Produce a **coherent, causally closed** incident: metrics agree with logs,
  traces agree with metrics, and the story is discoverable from the data alone
  (nobody gets a narrative handout with the timestamps in it).
- **Deterministic**: same seed + same variant ⇒ byte-identical signal set,
  independent of run mode, speed, wall-clock anchor, parallelism or how many
  times it is run.
- **Three time regimes** from one binary: real time (live in class), N× speed
  up, and "as instant as it gets" bulk load for pre-staging a student VM.
- **Two vocabulary worlds** on purpose: the shop speaks OTel semantic
  conventions, the mail server speaks Postfix/Dovecot-style metric names and
  uncorrelated log lines. Correlating them is part of the exercise.
- Cheapest possible footprint so it fits on a small VM: single static binary,
  ~15 MB distroless image, runs as a k3s `Job` (bulk load) or `Deployment`
  (live), or under `docker-compose` for a local smoke test.

### Non-goals

- No load generation against real services, no protocol conformance, no
  exploitable SMTP/IMAP behaviour.
- No perfect fidelity to a real Postfix. Where realism and pedagogy conflict,
  the simulator picks the version students can *reason about*.
- Not a chaos-engineering tool for production clusters. Every manifest here is
  namespaced to the lab and explicitly annotated as synthetic.
- No Grafana dashboards are shipped (students build them). Only the collector,
  backends and an optional smoke-test stack are provided.

---

## 2. Where the data goes

```
                     ┌───────────────────────────── VM / k3s namespace: otel-lab
 shop-sim ──OTLP/gRPC│   otel-collector  ──┬──► Prometheus (metrics, 15s)
 (Job or Deployment) │   :4317             ├──► Loki     (logs)
                     │   memory_limiter,   └──► Tempo    (traces)
                     │   batch, retry
                     └─────────────────────────────┬──► Grafana :3000
                                                   └── datasources pre-wired
```

- Transport: **OTLP/gRPC** (`:4317`, or `:443` behind a TLS proxy), with
  **OTLP/HTTP** (`:4318`, or an ingress path) as the fallback for endpoints that
  do not expose gRPC. gRPC is attempted first because every standard collector
  enables it and it keeps the instant-load path fast; a run that finds an
  HTTP-only endpoint replays the batch over OTLP/HTTP and prints the switch.
- `--otlp` accepts `host:port`, `http://host:port`, `https://host:port` and
  `grpc(s)://host:port`. The scheme picks TLS, and a scheme-less endpoint on 443
  is TLS, since that is the registered HTTPS port. `--otlp-protocol auto|grpc|http`
  pins the transport, `--otlp-tls` forces TLS elsewhere, `--otlp-ca` supplies a
  private CA bundle and `--otlp-skip-verify` disables verification for lab
  collectors. A path is kept as the OTLP/HTTP prefix; connection failures carry
  the fix (TLS, CA, transport) in the error instead of a bare deadline.
- The simulator sends **already-batched, already-timestamped** requests. It does
  not rely on the collector to fix ordering or timing, because instant load
  depends on full control over sample timestamps (`§5`).
- The collector is expected to be **the students' own**; the lab stack in
  `deploy/` is the reference implementation and the smoke-test target.

---

## 3. Architecture

```
scenario YAML (embedded, overridable)
        │
        ▼
┌──────────────────┐   variant resolution    ┌─────────────────┐
│ scenario.Load    │────────────────────────►│ effective axes  │
└──────────────────┘   (--variant | --set |  └─────────────────┘
                        --randomize-variant)
        │
        ▼
┌──────────────────┐
│ timeline.Build   │   story phases → segments, idle collapse,
└──────────────────┘   story↔wall mapping
        │
        ▼
┌──────────────────┐   virtual clock ticks (story time)
│ sim engine       │───┬─► world state: queue depth, spool bytes,
└──────────────────┘   │   delivery outcomes, error rate, DB pool …
        │              │
        │              └─► derived: are we disk-full? are 550s retried?
        │                  is the shop down? → these are *computed*,
        │                  never scripted per-signal
        ▼
┌──────────────────┐
│ emitters         │ metrics (incl. histograms) │ traces │ logs
└──────────────────┘
        │
        ▼
┌──────────────────┐
│ otlp.Client      │ batch, split, retry, throttle (--speed max backpressure)
└──────────────────┘
```

Key rule: **the world state is integrated, the signals are derived from it.**
Queue depth is not a hardcoded ramp, it is `∫(arrivals − departures) dt`, and
deferral counters are incremented by the same retry loop that produces the MTA
log lines. This is what stops a student from finding a contradiction (e.g. a
queue that shrinks while the deferral rate rises) and losing trust in the data.

Background traffic (browsing, carts, orders) runs on its own generator so
dashboards are never empty and the outage phase has a visible cliff rather than
"the only series stopped".

---

## 4. Determinism

Determinism is a hard requirement: the facilitator's answer key contains literal
trace IDs and log lines, and two students must be able to compare screens.

Rules:

1. **No shared RNG stream.** Every random decision is
   `hash(seed, entity_id, purpose, index)` (splitmix64 over FNV-1a of the UTF-8
   parts). Adding a draw for one recipient cannot shift another's outcome.
2. **No wall clock in generation.** All timestamps derive from the story
   timeline. `time.Now()` is used only to place the anchor (`--anchor now`) and
   to pace emission.
3. **No map iteration in emission order.** Label sets are sorted; services and
   series are emitted in declared order.
4. **No dependence on pacing.** Two runs with the same configuration produce
   byte-identical streams, including ordering, and that is asserted by a digest
   test over metrics, logs and spans. Across *different* compression windows the
   guarantee is deliberately weaker, and it is worth stating precisely: the event
   stream (logs, spans, trace ids) is identical, the metric series set and the
   final cumulative value of every counter are identical, but per-sample
   aggregation windows differ because tick boundaries fall elsewhere. Sample
   granularity is a property of the run, not of the incident.
5. **Variant selection is deterministic too.** `--randomize-variant` picks axes
   with draws derived from the seed, so the same seed reproduces the same random
   variant. `shop-sim variants --randomize --seed 7` prints the pick without
   emitting.

Per-entity identity (trace IDs, span IDs, per-recipient DSN outcomes) is
generated from `(seed, entity)` so that a recipient's fate — accepted, deferred,
`550` — is fixed for the whole scenario, even though it is retried fifty times.

---

## 5. Time model

### 5.1 Story time

The scenario declares phases in **story time**, starting at story offset 0
(virtually "Friday 18:00"). Durations are story minutes/hours, e.g. the outage
is 180 story-minutes even though it was 6 real hours — the story is already
compressed in the data (the postmortem's six hours are not useful to plot; the
*shape* is).

Two segment kinds:

- `active` — signals are emitted for the whole span.
- `idle` — nights and weekends. Signals stop; **world state keeps advancing**
  analytically (queues grow, spool fills, counters drift), so the first active
  segment after a gap starts from a believable state. This is what makes
  "no new mail since Saturday" true in the data rather than merely asserted in
  a log line.

Idle segments collapse to zero wall time by default (`--keep-idle` restores
them). Their story time still advances, so they appear in logs as a jump and in
metrics as a genuine **series gap** — staleness is a teaching target, not an
accident.

### 5.2 Wall mapping

One timeline, three pacing modes:

| Mode | Flag | Wall duration of an active segment | Use |
|---|---|---|---|
| Real time | `--speed 1` | story duration | live demo in class |
| Speed up | `--speed N` | story duration ÷ N | 16 h of story in ~20 min at N=50 |
| Instant | `--speed max` | as fast as the collector accepts | pre-staging a VM |
| Compressed | `--window W` (implies max throughput) | share of `W` | instant load with human-readable graphs |

`wall(story_t)` = anchor + (active story elapsed before `story_t`) ÷ scale,
where `scale = N` for real time/speed-up and `scale = activeStory / W` for
compressed mode.

**Why compressed mode exists.** Loki and Tempo accept backdated data happily —
five days of logs can be dumped in seconds. Prometheus does not: appending
samples older than the head's 2-hour block window fails with
`out of bounds`. So in compressed mode the *entire* active story is mapped onto
the last `--window` (default **45m**, `--window 90m` for more resolution) and
written in chronological order, so each sample lands inside Prometheus's
acceptance horizon and students still see ramps, cliffs and gaps on a 15s
scrape interval at 1m/5m resolution.

| Window | Samples/series at 15s | Prometheus 2.x safe | Notes |
|---|---|---|---|
| 30m | 120 | yes | cramped, short phases are 3–4 points |
| 45m | 180 | yes | **default** |
| 90m | 360 | yes | better resolution, recommended in class |
| ≥2h | 480+ | no | needs Mimir or `out_of_order_time_window` |

For Mimir/long-retention setups, `--anchor historical` keeps the true
Fri→Wed wall-clock timestamps (idle gaps included) instead. Documented, opt-in,
and the one thing that can silently lose metric samples if a student picks it
with plain Prometheus.

**Event timestamps are clamped to the tick that emits them.** A story minute is a
wall minute at 1x, but the tick that first crosses it is only 15 seconds in, so
an event scattered at random inside the whole minute would be timestamped up to
45 seconds *after* the moment it is sent. Every derived timestamp therefore goes
through `atMost`/`granSpan`, which clamp to the story instant the tick reached:
the newest record of a tick is never ahead of the wall clock. Producer spans are
the one deliberate exception — a batch job span is reported when the job starts
and carries the duration the job will take, because in the incident the job never
completes and would otherwise never be reported at all.

### 5.3 Emission pacing

- Real time / speed-up: a scheduler walks **wall-spaced** ticks of one metric
  interval (default 15 s), sleeps until `wall(tick)`, emits, repeats. The story
  time covered by one tick is `interval × scale`, so at `--speed 50` a tick
  covers 12.5 story-minutes and the run lasts `987 min / 50 ≈ 20 min`. Samples
  always arrive at a realistic 15 s spacing, whatever the speed.
- Events are generated on a fixed story-time grid (one-second buckets for
  requests, one-minute buckets for mail and tickets) that is independent of tick
  spacing, which is why the event stream does not change with the window.
- Instant: no sleeping at all; the same ticks are turned into requests as fast
  as the collector accepts them, strictly in chronological order per signal
  family, one request at a time. Ordering beats parallelism here: Prometheus
  rejects out-of-order samples, so a 45 m load is 541 sequential requests taking
  about 1.6 s, which is fast enough and cannot corrupt the timeline.
- `--skip-idle` (default on) / `--keep-idle`, `--from`, `--to`, `--phase <id>`
  select a sub-range of story time for targeted demos.

---

## 6. Scenario and variants

### 6.1 Schema

One YAML per incident (`scenarios/*.yaml`, embedded in the binary with `go:embed`
and overridable by path). It holds:

- `metadata` (name, description, seed),
- the cast (`shop`, `mail`, `cast` — domains, subscriber count, service names),
- `phases` (story timeline, kind active/idle, duration, story label),
- `volume` (baseline req/s, metric interval, span sampling),
- `variants` — named presets over fault axes.

**Scenario files carry timings; variants carry faults only.** A variant may not
change a phase duration, a service name or a metric name. Consequence: the
facilitator's timeline, the exercise sheet and the answer key stay valid across
all variants, and a class can split into groups with different variants and
still compare dashboards.

### 6.2 Axes

| Axis | Values | What it controls |
|---|---|---|
| `recipient_disclosure` | `to_field`, `bcc_ok`, `bcc_missing_to_empty` | 12 400 addresses in `To:`, a single 3.1 MB message, vs. correct `Bcc:`. Drives privacy-leak evidence and message size/`DATA` duration. |
| `mta_fault` | `retry_on_550`, `bounce_after_5xx`, `none` | Whether a permanent `550 SPAM filter has blocked this source IP` is honoured or retried forever. |
| `queue_driver` | `newsletter_flood`, `reputation_only` | Whether the queue is fed by the 12 400-recipient campaign or only by a normal trickle of mail against a blocked source IP. |
| `recovery` | `restart_false_hope`, `restart_true` | Whether the Wednesday MTA restart clears the queue (then re-ramps) or actually fixes it. |
| `operator_action` | `db_delete_where`, `feature_flag_disable`, `none` | The Monday/Wednesday "quick fix": a destructive `DELETE` (shop down), a safe flag flip (shop stays up), or nothing. |

The composed axes are exactly what produces the local-delivery starvation:
`550` + retry ⇒ permanent failure never removes the message ⇒ spool grows ⇒
`ENOSPC` ⇒ *all* delivery, local included, defers ⇒ the special-topic mailboxes
receive nothing since Saturday. Nothing about "internal mail stops" is scripted.

### 6.3 Presets

`leak-to-field` (default, = the postmortem), `bcc-flood`, `spam-block-loop`,
`bounce-storm`, plus `--set axis=value` for a custom point in the space and
`--randomize-variant` for a fold drawn deterministically from the seed.

---

## 7. Signal inventory

Services (all `service.name` values): `shop-web`, `shop-api`, `catalog`,
`cart`, `checkout`, `customer-account` (the account area: web sign-in and
password reset), `newsletter-worker`, `mail-relay` (the shop's
SMTP client path), `mail01` (MTA + IMAP, untraced), `postgres`, `delivery` (CI),
`ticketing` (helpdesk).

| Family | Shape | Deliberate characteristics |
|---|---|---|
| HTTP server (shop) | `http.server.request.duration` histogram + `http.server.request.count` + `http.server.active_requests` | OTel semconv, `http.route`, `http.response.status_code`; 100% 5xx during outage; exported by every HTTP tier (`shop-web`, `shop-api`, `catalog`, `cart`) so a responder can locate the break; concurrency separates "queueing behind its own work" from "waiting on a dependency" |
| Business | `shop.orders.completed`, `shop.revenue.total`, `shop.cart.abandoned` | go to zero at the outage; data-loss window visible after restore |
| SLO | `slo.error_budget.remaining`, `slo.burn_rate` | the 99.9 % availability budget over 30 days, measured as the 5xx share of a trailing window; ~1 while healthy, 0 once the outage spends it. `burn_rate` is the same share divided by the budget: 1 is on plan, the outage runs it into the hundreds, and that is the number a paging rule compares against a threshold. Both are present so an alert can be written without deriving them |
| DB | `db.client.connections.usage{state}`, `connections.max`, `connections.waiting`, query duration histogram, `rows_affected_total{db.operation.name}`, `query.errors_total{error.type}` | pool exhaustion is *derived* from error+retry rate, not scripted; the row counts are what make a destructive statement alertable, and the waiting queue is the leading indicator that rises before utilisation pins. The engine's own log carries the aftermath too: the `AccessExclusiveLock` the `DELETE` waits on, the cancelled slow query with its duration, the connection storm and the client resets. Attribution was never the gap - the audit line is the trigger - but a bulk `DELETE` that leaves every connection resetting has to leave something in the database log |
| Helpdesk | `ticketing.tickets.created_total{helpdesk}` | the human-detection signal: the ramp is when staff noticed, days after the machines did |
| Mail queue (MTA) | `postfix.qmgr.messages` (total, plus `queue=active\|deferred\|incoming`), `postfix.qmgr.messages{queue="deferred"}`, `postfix.qmgr.queue_bytes`, `postfix.qmgr.queue_age_seconds` | Postfix-style names, no OTel semconv; the unlabelled `messages` is the whole queue (`postqueue -p`), the `queue`-labelled siblings are `mailq`'s own split and partition it, `deferred` a subset, and the age is what distinguishes a slow queue from a stuck one. Without the split, "the queue is 6 600" cannot become "is it stuck or is it moving", and a single number cannot show that the campaign's deferred backlog is what starves the shop's submissions |
| Mail delivery | `smtp.delivery.attempts_total{code="250\|450\|550"}`, `smtp.delivery.result_total{outcome,queue}`, `smtp.delivery.provider_{attempts,permfail,tempfail}_total{provider.class}` | one counter per reply code (mutually exclusive, so they add up), one per message fate; the `queue` label keeps the population the deferred gauge counts (`queue="deferred"`) apart from greylisting (`queue="incoming"`); the 550 share climbing is the smoking gun. **`provider.class` is a closed three-value enum** (`blocklist`, `greylist`, `open`) and deliberately not a domain label, which would have unbounded cardinality. It exists because the two blocking providers are *different kinds of receiver*: `gmx.ch` refuses this sender's IP on the first attempt, `bluewin.ch` greylists first (`450 4.2.0`) and only refuses on the retry. Merging them is the mistake the split exists to make possible - a hard block and a greylisting hold are the same aggregate rate and completely different pages, and the greylisting one is not reputation damage at all |
| Newsletter | `newsletter.recipients{outcome}`, `newsletter.campaign.pending`, `newsletter.message.submit.duration`, `newsletter.message.header_recipients{newsletter.mode}` | terminal fates (`delivered`/`blocked`/`bounced`) partition the campaign, `pending` is the gauge that says how much is left, and `header_recipients` is the addressing as a series: 1 for one message per person, the whole campaign when everybody is in the `To:` header. The span carries the same fact, but a span attribute cannot be alerted on, and refusing a campaign addressed to more than N recipients is the preventive half of the privacy exercise |
| Ordinary mail (relay) | `messaging.client.messages.sent{email.kind, smtp.outcome}`, `messaging.client.send.duration{email.kind}` | order confirmations, resets and ticket acknowledgements give the relay a flat baseline; `outcome="rejected"` appears only when the spool is full |
| IMAP | `dovecot.imap.command.duration{command="FETCH"}`, `dovecot.imap.login.attempts`, `imap.login.failures` | latency cliff Monday; failures are a share of attempts, one attempt per mailbox session |
| Mail inbound | `postfix.smtpd.messages_received_total{origin=all\|submission\|inbound}`, `postfix.local.status_total{status}` | the headline symptom: mail keeps arriving, nothing reaches a mailbox; `sent` over the total is the delivery SLI, and the `deferred` half says why it stopped. The `origin` split separates the two acceptance streams - the shop's relay on 587 and the outside world on 25 - and they partition the total, so "who did this settings change hurt" is answerable |
| Host | `node_filesystem_{avail,free,size}_bytes`, `node_filesystem_files{,_free}`, `node_cpu_seconds_total` (4 cores × 8 modes: user, nice, system, idle, iowait, irq, softirq, steal), `node_cpu_utilization_ratio`, `process_open_fds` | the disk-full story at the OS level. The spool is a dedicated volume mounted at `/var/spool/postfix`, so the `ENOSPC` line's `filesystem.path` and the gauge's `mountpoint` are the *same string* - the log-to-metric join is a lookup, not a guess. `avail` is the unprivileged view and drops to zero; `free` keeps the 5 % ext4 root reserve, which is why a full disk still reports a gigabyte unallocated and why the alert belongs on `avail`. The inode pair exists so "is it inodes?" can be answered and ruled out. `size` is the denominator of the fullness ratio, which is otherwise only quotable from the cast. The counter accumulates *story* seconds, so its slope is multiplied by the compression factor; the ratio gauge is the share of all cores per mode and sums to 1, so it reads the same at 1x and at 22x. Per-core series differ by a stable bias and a per-scrape wobble, because one aggregate value divided by the CPU count produces four identical curves that no host reports |
| Process | `postfix.process.open_fds`, `postfix.process.max_fds`, `postfix.process.uptime_seconds` | labelled by daemon (`master`, `qmgr`, `local`), because `node_exporter` can only report its own table: qmgr climbs with the queue and pins at 1024, master stays boring, and the age falls to zero at the restart, so "the service was restarted" needs no log grep |
| Cluster | `k8s.cluster.name`, `k8s.namespace.name`, `k8s.pod.name`, `k8s.node.name`, `k8s.deployment.name`, `k8s.container.name` (resource); `container.cpu.usage`, `container.memory.working_set`; `kube.pod.start_time`, `kube.pod.container.status.restarts_total`, `kube.deployment.status.replicas_ready` | the shop is ten single-replica deployments in namespace `shop` on two nodes, so the `kubectl` line in the deploy log describes something that exists. `service.instance.id` *is* the pod name, which is what an operator greps for; a release replaces the pod, so `kube.pod.start_time` moves with it. The container series are the useful ones: the newsletter worker's CPU collapses to ~0.03 cores once the spool blocks it (stuck, not busy), shop-api collapses because a panicking handler does no work, and postgres rises because it holds the connection storm. `restarts_total` is zero everywhere on purpose: the outage was a destructive statement, never a crash loop. `mail01` is a host and `ticketing` is a bought SaaS, so neither has a pod |
| Resource | `service.name`, `service.version`, `service.instance.id`, `telemetry.sdk.{name,language,version}` | the identity every signal inherits; a version here (not on a span) is what makes a deploy joinable to a metric change, and a release produces a new instance id because it is a new pod |
| Scope | one per emitting library (`otelhttp`, `otelsql`, `postfix_exporter`, `log/slog`, …) | the scope names the library that created the instrument, so "which middleware measured this" has an answer |
| Traces | HTTP server span → client span → DB span; `newsletter-worker` batch job span with `mail-relay` SMTP client spans under it; `delivery` pipeline traces (successful deploy, failed rebuild, failed rollback) | one trace carries `newsletter.recipients=12400` and `newsletter.mode`; every submission is `OK` because the MTA answered 250, so the trace proves the messages left and never arrived |
| Logs | access logs, app errors, MTA logs (`UPPER_SNAKE` Postfix-like, **no trace_id**), helpdesk tickets, CAB mail, CI output, relay send failures | logs explain what metrics only hint at |

### Opt-in traps

`--nasty` adds deliberate defects and, used carefully, deliberate *temptations*.
They are off by default: a capture that always carried them would teach the wrong
shape of dataset.

| Trap | What it adds | Why it is opt-in |
|---|---|---|
| `cardinality` | one series per request id | a cardinality bomb costs a real cluster real money |
| `spam` | chatty middleware DEBUG lines | volume, not meaning |
| `uncorrelated` | logs with the trace id stripped | breaks the join that makes the lesson possible |
| `noisy-events` | duplicate lifecycle records | same |
| `redherrings` | `db.locks.*`, `node_load1`, `node_memory_available_bytes`, `node_network_receive_bytes_total`, `shop.cache.hit_ratio`, and a `DELETE` latency series | changes what signals *exist*, so leaving it on would imply those signals are part of the dataset |

Every red herring correlates with the incident and fails to explain it, and each
is resolvable from the data that is always present:

| Red herring | The wrong conclusion | How it is ruled out |
|---|---|---|
| `db.locks.waiting` / `waited_total` | "a long transaction, kill the session" | it spikes with the `DELETE` and is zero again within the minute; the shop is down for hours after |
| `db.client.query.duration{db.operation.name="DELETE"}` | "the delete took 41 ms, it was harmless" | `db.client.rows_affected_total{db.operation.name="DELETE"}` shows 12 400 rows in that statement |
| `node_load1`, `node_memory_available_bytes` | "the mail VM is undersized, scale it up" | the spike belongs to the restart's queue rewrite and is gone afterwards; `messages_deferred` never moves |
| `node_network_receive_bytes_total` | "a network problem" | it flattens *after* the spool fills, not before: a consequence in the wrong order to be a cause |
| `shop.cache.hit_ratio` | "a cache eviction caused the 5xx" | it falls with the 5xx and returns the instant they stop - an effect that follows its cause instead of leading it |

Log text is written as the system would write it, not as the postmortem would:

| Service | What it says | What it never says |
|---|---|---|
| `mail01` | everyday `postfix/smtpd`/`postfix/local`/`dovecot` traffic from the first minute, then the 550 retries (or, when the 550 is honoured, `status=bounced` plus one `postfix/bounce` DSN per message), the `452` rejects once the spool is full, and `ENOSPC` — all in the same terse vendor style | why the queue is stuck |
| `ticketing` | `New ticket #8123 created: <subject>`, assignments and closes, one subject per customer complaint | that the subject is a symptom of something |
| `customer-account` | `customer-account: login succeeded user=… duration=…ms`, `customer-account: login failed reason=bad_credentials …`, `customer-account: password reset requested …` | anything about the mail it triggers |
| `cart`, `catalog` | no application log — metrics and traces only (the instrumentation exists, the logging does not) | — |
| `checkout` | an hourly `Stundenbericht` (orders, revenue, abandoned carts) and an `order-sync` line comparing its sequence with the ERP | that data was lost |
| `mail-relay` | `send order_confirmation to <…> failed: 452 4.3.1 Insufficient system storage (will retry)` and nothing on success | that the spool is the reason, or that the MTA is at fault |
| `delivery` | pipeline stages with real tooling output (`[job:build]`, `[job:deploy]`, `MANIFEST_UNKNOWN`, `exit status 128`) | that the artifact is gone, or that rollback is impossible |

Answer-revealing metadata is not emitted at all: no `data.loss.window` attribute
and no build stamp of the simulator in the resource. The identity attributes
(`shop_sim.synthetic`, scenario, variant, seed, `service.instance.id`) stay,
because telling synthetic data from real data is a lab requirement rather than a
hint.

`service.instance.id` is not decoration: the collector's Prometheus exporter maps
it onto the `instance` label and owns that name, so a *datapoint* attribute
called `instance` is silently dropped. The mail server's node-exporter-style
series (`node_filesystem_avail_bytes`, `node_cpu_seconds_total`,
`process_open_fds`) share their names with the cluster's real node_exporter, and
without the resource attribute they would be indistinguishable inside a `sum()`.
The `process_*` families are the exporter's *own* table - a handful of
descriptors out of a 1 MiB limit - because that is all the collector can read.
Postfix's descriptors, and its process age, come from a per-daemon exporter in
`postfix.process.*`, which is the only honest way to say which process is
exhausted.
The id is the mail host for `mail01` and `<service>-<hash>` for the pods, derived
from the seed so it stays reproducible.

Intentional asymmetries, each one an exercise: MTA logs have no `trace_id` and
no OTel resource attributes (so a trace-based jump to logs fails); MTA metric
names use dots where Postfix uses underscores; the MTA and Dovecot emit **no
spans at all**, so nothing in a trace view shows a retry, a `550` or a full
spool; the campaign job emits exactly **one** trace for 12 400 recipients, and
that trace is green.

### 7.1 What the backend actually receives

The engine emits one histogram per scrape, which is the natural shape for a
simulator, but **Prometheus only accepts cumulative histograms**: a delta
histogram is refused with `invalid temporality and type combination` and takes
the whole batch down with it. The conversion therefore lives in the OTLP client
(`histogramPoint`), which folds each series into a running bucket total and
re-exports it as `AGGREGATION_TEMPORALITY_CUMULATIVE` with the series' first
timestamp as its start. Two consequences worth knowing:

- the counters were already cumulative, so every metric family now has a stable
  start time and accumulates for the life of the run;
- units become part of the Prometheus name (`…_duration_seconds`), histograms
  grow `_bucket`/`_count`/`_sum`, and monotonic counters grow `_total`. Metric
  units are chosen with that in mind: `shop.revenue.total` has *no* unit, so it
  lands as `shop_revenue_total{currency="CHF"}` rather than
  `shop_revenue_CHF_total`.

**A count is exported as a whole number, and anything derived from it has to
agree.** `wholeCounts` floors every family whose unit is a bare `{count}` before
export, because six and a half orders is not a thing; money is exempt and keeps
its cents. That exemption is why `shop.revenue.total` and `shop.orders.completed`
are not simply proportional: revenue accrues per *whole* order
(`averageOrderValue` = 94.50 CHF), so the ratio of the two counters is the average
order value at every tick. Accruing revenue from the unrounded order rate made
that ratio drift from 103.95 to 94.62 as the counter grew, which silently
answers "what does an order cost?" with whatever the denominator happens to be.

### 7.2 What a mail metric may and may not label

The delivery counters are the part of the dataset that most easily turns into a
fake-looking metric, and the rules they follow are the ones a real MTA exporter
follows:

- **One counter per reply code, and the values are disjoint.**
  `smtp.delivery.attempts_total{code="250|450|550"}` — every SMTP transaction
  ends in exactly one of them, so the three add up to the transaction count, and
  a failure ratio is `sum(rate(…{code=~"4..|5.."})) / sum(rate(…))`. An earlier
  version put a `class="permanent|transient"` label next to `code`, which made a
  `250` appear under *both* classes: the counter then double counted and could
  not be added up at all.
- **No derivable labels.** The `4xx`/`5xx` class is the first digit of the code;
  repeating it invites the two labels to disagree.
- **No remote domain.** An MTA cannot report a counter per recipient domain
  without unbounded cardinality (a real mail server sees thousands of domains),
  and no Postfix exporter does it. Which domains refused the mail is a question
  for the log, which is exactly the correlation gap the lab teaches: metrics say
  *how bad*, logs say *who*.
- **Absent, not zero.** A code or outcome that never occurred has no series, as
  with any real counter. A fabricated zero for every combination would triple the
  series count and imply the exporter knows about events that never happened.
- **Derived totals are not split.** `result_total` reports the integrator's own
  delivered/deferred/bounced totals. The previous version multiplied a total by
  invented proportions (0.82/0.18, 0.6/0.4) to produce per-domain series, which
  no longer reconciled with the logs — the one property the exercise depends on.

Two counters, two questions: `attempts_total` counts **transactions** (a retried
message counts again), `result_total` counts **messages** (once per fate). Their
ratio is the retry factor, visible without reading a single log line.

Two reply codes are easy to confuse, and the distinction is the point of the
`leak-to-field` versus `bounce-storm` comparison:

- **`550 5.7.1`** comes from the *remote* domain: a policy rejection of this
  message. It is permanent, so the message must leave the queue.
- **`452 4.3.1 Insufficient system storage`** comes from *mail01 itself*: the
  queue filesystem is below `queue_minfree`, so no queue file can be written. It
  is transient by definition, which is why the relay retries instead of failing —
  and why it appears only in the variants whose spool actually fills.


Why the mail server is untraced, and what is traced instead: Postfix and Dovecot
have no OpenTelemetry instrumentation, and inventing spans for them would remove
the correlation gap the incident is built on. The shop's side of the same
transaction is instrumented, because an application does trace its own SMTP
call:

| Span | Service | What it shows |
|---|---|---|
| `newsletter campaign` (producer) | `newsletter-worker` | the batch job, `newsletter.recipients=12400`, `newsletter.mode`, message size; it stays open as long as the worker is handing messages over |
| `SMTP submit` (client) | `mail-relay` | one submission per message (sampled at `span_sampling`), parented to the job, **status OK** — the MTA answered 250; `email.queue_id` matches the `queued as` line in the MTA log |
| `POST /checkout`, `POST /api/v1/support`, `send password reset` | `checkout`, `shop-api`, `customer-account` | the ordinary request that sends a confirmation, ticket acknowledgement or reset; the request itself is `OK` |
| `SMTP submit` under those | `mail-relay` | the same submission span, but **`Error` with `smtp.status_code=452`** once the spool is full: the second correlation signal |
| `newsletter test send` | `newsletter-worker` | the developer's own test message, one recipient |
| `pipeline #1184` + stage jobs | `delivery` | build, push, roll out — all green |
| `pipeline #1189`, `#1190` | `delivery` | the failed rebuild from the old tag and the failed rollback, both `Error` with the tool's message |

`mail-relay` is a shared service, not a newsletter component: order
confirmations (~1/min), ticket acknowledgements and password resets flow through
it all week from three different callers. Without that baseline the campaign
spike would be the only mail in the dataset and a student could not tell whether
12 400 messages was a lot.

The lesson is the gap between the two sides: traces say the shop submitted the
campaign successfully, metrics say the queue never drains, and only the MTA log —
with no trace id — says why. The relay's own error ratio is what reveals the
*second* victim: the shop keeps selling, and the confirmations stop leaving.

---

## 8. Nasty signals (opt-in)

Off by default because they can hurt a shared cluster. `--nasty` enables all,
`--nasty=cardinality,spam` a subset.

| Flag value | Effect | Lesson |
|---|---|---|
| `cardinality` | an extra `shop.request.info` series per request, labelled with `request_id` (16 k → 90 k data points on a 45 m load) | runaway series count, cost |
| `spam` | half of all requests additionally log a DEBUG line (≈+110 k lines on a 45 m load) | Loki cost, filtering strategy |
| `uncorrelated` | strips the trace id from every application error log | why correlation matters |
| `noisy-events` | removes the deploy, restart, audit and campaign marker lines | how hard it is without markers |

---

## 9. Volume

Measured on a full story at `--volume 1.0` (seed 20241201). "Prometheus samples"
is roughly six times the OTLP data point count, because each histogram is stored
as one series per bucket. The second column decides whether a 4 GB VM survives,
the first decides how long the load takes:

| Signal | Approx | Dominated by |
|---|---|---|
| OTLP metric data points (upper bound) | 28 k (instant 45 m) … 616 k (live 1x) | 996 Prometheus samples per scrape, 180 vs 3 948 scrapes |
| log lines | 290 k | MTA retry lines (~180/min of active story), access logs, and the `452` rejects once the spool is full |
| spans | 205 k | background traffic, campaign fan-out, ordinary mail |

`--volume f` scales traffic rates and per-recipient fan-out (not the story, not
the timings). `--volume 0.1` is the setting for a laptop; the default profiles
are `--profile vm` (1.0) and `--profile small` (0.2). `plan` prints the exact
per-signal estimate for the configured run before anything is sent.

---

## 10. CLI surface

```
shop-sim run      [--variant=|--set a=b --set c=d|--randomize-variant] [--seed N]
                  [--speed 1|N|max | --window 45m] [--anchor now|historical]
                  [--otlp host:4317 | --otlp https://host[:443]] [--otlp-protocol auto|grpc|http]
                  [--otlp-tls] [--otlp-ca ca.pem] [--otlp-skip-verify]
                  [--from|--to|--phase] [--keep-idle]
                  [--volume F] [--nasty=...] [--workers N] [--dry-run]
shop-sim load     # same flags, defaults to --speed max --window 45m
shop-sim plan     # timeline table + volume estimate + resolved axes, sends nothing
shop-sim variants # list presets and axes; --randomize shows the seed's pick
shop-sim serve    # run + control endpoint
shop-sim version
```

`serve` adds a small HTTP control API so the facilitator can stop the story at a
tick boundary during class, without restarting:

```
GET  /status                     phase, story time, ticks, sent counts, failed batches
POST /control/pause              stop at the next tick boundary
POST /control/resume             continue
GET  /healthz
```

Pausing only happens between ticks and changes nothing about the content, so a
paused-and-resumed run is identical to an uninterrupted one. Changing the speed
mid-run and jumping to a phase are deliberately **not** implemented: both would
re-anchor the mapping and silently change what the already-emitted data means.
Restart the run instead.

---

## 11. Deployment

### Image and release artefacts

Static `CGO_ENABLED=0` binary into `gcr.io/distroless/static-debian12:nonroot`
(or `scratch` + CA bundle), `ENTRYPOINT ["/shop-sim"]`, `USER 65532`, ~15 MB
target. The architecture is a build argument, not a second Dockerfile:
`FROM --platform=$BUILDPLATFORM` keeps the compile native and `$TARGETARCH`
selects the output, so a multi-platform build never runs `go test` under qemu.
`RUN_TESTS=false` skips the in-build test run when CI already ran it.

Artefacts are addressed by the repository they live in, so nothing has to be
registered separately:

| Artefact | Address |
|---|---|
| image (amd64 + arm64 manifest list) | `ghcr.io/stafel/rudis-stein:<version>` |
| binaries (linux/darwin × amd64/arm64) | `github.com/stafel/rudis-stein/releases/download/v<version>/` |

`release.yml` runs on a `v*` tag: the test gate first, then the image and the
four binaries, then the GitHub release with `SHA256SUMS`. Building is never on
the student's path — `deploy/` only pulls. A local build reuses the published
tag (`make image`), so compose and k3s resolve the same reference offline.

### Cluster deployment: one chart, one namespace, one apply

The lab is `charts/otel-lab`, a Helm chart with five vendored subcharts
(prometheus, loki, tempo, grafana, opentelemetry-collector) plus templates for
the alert sink, the dashboards and shop-sim. It installs into the single
namespace `otel-lab`, and `deploy/argocd/app-of-apps.yaml` is one Argo CD
Application that points at it:

```bash
kubectl apply -f deploy/argocd/app-of-apps.yaml      # the one command
helm upgrade --install otel-lab charts/otel-lab -n otel-lab --create-namespace
```

`docs/deployment.md` records why this replaced the previous five-Application
app-of-apps, and why a plain-manifest + OpenTelemetry-Operator deployment (the
`grafana_standalone` shape) was rejected: a ~20k-line CRD and cluster-scoped
RBAC are more to explain than to gain, and the chart renders **zero**
cluster-scoped objects.

Ordering is handled by convergence rather than by sync waves: every collector
exporter has `sending_queue` + `retry_on_failure`, and the incident load is a
post-install/PostSync hook, so "backends before collector before Grafana" is no
longer something a controller has to enforce.

`shop-sim` is two objects with different lifetimes:

- `Job/shop-sim-load` — `restartPolicy: Never`, `--window 45m`, `backoffLimit: 0`
  because a deterministic run either succeeds or tells you why it didn't. It is
  a hook, so an automated sync re-creates it instead of colliding with it.
- `Deployment/shop-sim` — `serve` at 50x with the control API on `:8081`.

Both carry `app.kubernetes.io/part-of: otel-lab` and a
`shop-sim.dev/synthetic: "true"` annotation so nobody mistakes the data for real
traffic.

### Local smoke test

`deploy/compose/docker-compose.yml` (works with `podman compose` or
`docker compose`) with the same five components, no PVs, for validating a change
in the emitter before touching a cluster.

---

## 12. Repository layout

```
cmd/shop-sim/            CLI entrypoint, subcommand wiring
internal/scenario/       schema, embedded YAML, validation, variant resolution
internal/timeline/       phases → segments, idle collapse, story↔wall mapping
internal/clock/          pacing modes
internal/rng/            hash-based deterministic draws
internal/sim/            world state, narrative engine, queues, phases
internal/emit/           metrics, traces, logs construction
internal/otlp/           gRPC client, batching, flow control
internal/model/          cast, service and metric name registries
scenarios/               incident YAML (embedded)

charts/otel-lab/         the whole lab as one chart
  values.yaml            every component's configuration, commented
  dashboards/*.json      the four course dashboards, as plain JSON
  charts/*.tgz           vendored subcharts (hermetic install)
  templates/             alert sink, dashboards, shop-sim, helpers
deploy/argocd/           the one Application + the bootstrap script
deploy/compose/          laptop stack, no Kubernetes

scripts/                 verify.sh, check-arch.py, check-public-image.py,
                         smoke-test.sh
docs/                    contract, deployment, exercises + answer key
.github/workflows/       ci.yml (gate) and release.yml (image + binaries)
Containerfile
```

---

## 13. Risks and how they are handled

| Risk | Handling |
|---|---|
| Prometheus rejects backdated samples in instant mode | compressed window (§5.2), chronological writes, `plan` warns when `--window ≥ 2h` |
| Prometheus rejects the whole batch over a temporality mistake | histograms are accumulated in the client and exported cumulative (§7.1); a test walks every histogram family |
| A live run looks backdated because the backend shows UTC and the CLI shows local time | the run header prints the first sample in both zones; §5.2 documents the two other reasons (leftover window data, `--anchor historical`) |
| A live run emits records timestamped ahead of the wall clock | every event timestamp is clamped to the tick instant (§5.2); producer spans are the documented exception |
| Collector overwhelmed on instant load, samples dropped silently | bounded in-flight batches, `Export` errors surface as a non-zero exit and a `/status` counter; `--speed max` prints points/s |
| Determinism broken by a stray `time.Now()` or map range | digest test across speeds; emission order from slices only |
| Data too large for a student VM | `--volume`, `--profile small`, `plan` volume estimate |
| Students treat generated data as real | `synthetic: "true"` resource attributes + annotation, and a `deployment.environment.name: otel-lab` everywhere |
| Variant drift making the answer key wrong | variants are restricted to fault axes, validated against the schema |
| Story leaks its own answers (e.g. a log saying "queue is full because of retries") | MTA logs stay terse and vendor-like; no explanatory lines, no `data.loss.window`, no simulator build stamp; the shop reports numbers, the pipeline reports failed jobs |
| A log stream that starts at the first fault | the MTA emits everyday traffic (`smtpd`, `local`, `dovecot`) in every active phase, so the incident has a baseline; the campaign only leaves the worker once the `campaign` phase starts |
| Traces that look healthy while everything is broken | the campaign job and its submissions are green by design; the answer key points at the contradiction instead of hiding it |
| A shop that looks healthy while its side effects fail | `mail-relay` carries the ordinary mail and reports its own failures (`452` refuses, `outcome="rejected"`), so "orders are fine" and "confirmations stopped" can be seen side by side |

---

## 14. Open questions (none blocking)

- Whether to ship an optional `Grafana` dashboard as a *facilitator* reference
  (not for students) — deferred until after the emitter works.
- ~~`arm64` image variant~~ — resolved: the Containerfile cross-compiles from the
  builder arch and `make image-multi` / `make image-push` produce a
  `linux/amd64` + `linux/arm64` manifest list, so Debian, 64-bit Raspberry Pi and
  Apple-Silicon Macs share one artifact (§11).
