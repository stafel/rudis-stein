# Answer key — newsletter incident (facilitator copy)

Everything below refers to the **default variant `leak-to-field`** unless stated
otherwise. Numbers are from seed `20241201`, a 45 m compression window and
`--profile vm`; they are stable across runs of that configuration and shift
slightly with `--volume` and `--window`. Treat exact figures as "about", except
the ones the tests assert.

Timestamps depend on your run: with `--anchor now` the story ends at the moment
you loaded it. Use *relative* positions (durations between events), not absolute
clock times, when discussing with students.

Prometheus renames everything it receives over OTLP: dots become underscores, the
OTLP unit is appended (`http.server.request.duration` in seconds →
`http_server_request_duration_seconds`), histograms gain `_bucket`, `_count` and
`_sum`, and monotonic counters gain `_total`
(`http.server.request.count` → `http_server_request_count_total`). The queries
below use the Prometheus names; the OTel names appear in prose. All histograms
arrive **cumulative**, so `rate(..._bucket[5m])` is the right way to read them.

---

## 1. When did mail delivery start failing?

**Expectation.** The first `550` rejection is in the `spam-loop` phase, minutes
after the campaign starts — on Saturday, **not** on Monday when the tickets
appear. The very first signal is neither: it is the queue metric
(`postfix.qmgr.messages{queue="deferred"}`) rising during `campaign`.

Queries:

```promql
sum by (code) (rate(smtp_delivery_attempts_total[5m]))
sum(postfix_qmgr_messages{queue="deferred"})
```

**Note on empty results.** The MTA emits eleven metric families, but the two
`smtp_delivery_*` counters only appear for a reply code or outcome that has
actually occurred — so in the first minutes of a live run, or before the first
rejection in a window, `smtp_delivery_attempts_total{code="550"}` is legitimately
absent (a counter that never incremented has no series, which is how real
exporters behave). `postfix_qmgr_*`, `dovecot_*` and the node metrics are always
there. The MTA has **no spans at all** (it is not instrumented); its logs and
metrics are the whole story.

```promql
{job="mail01"}                     # every series the mail server owns
count by (__name__) ({job="mail01"})
```

`job` comes from `service.name` and `instance` from `service.instance.id`, so the
mail server is `{job="mail01", instance="mail01.rudisautotei.li"}`. That matters for
the node-level families, which share their names with the lab cluster's real
node_exporter:

```promql
node_filesystem_avail_bytes{instance="mail01.rudisautotei.li", mountpoint="/var/spool/postfix"}
```

```logql
{service_name="mail01"} |= "550"
{service_name="mail01"} |= "queued as"
{service_name="mail01"} |= "status=sent"        # the healthy baseline, hours earlier
```

**Expected numbers.** ~6 700 recipients are on the blocking domains. Attempts
with `code="550"` reach ~27 000 for `gmx.ch` and ~18 000 for `bluewin.ch` by the
end (retry ladder, ~7 rungs).

**Common wrong turn.** Answering Monday because that is when humans noticed. The
whole point is that the machine knew on Saturday.

---

## 2. Why did the shared mailboxes stop receiving mail?

**Expectation.** Everything shares one spool on `mail01`. Stuck 3.1 MB messages
that a permanent 550 never removes pin the spool at 100 %, so no new file —
inbound or local — can be written. Local delivery is refused with
`ENOSPC`, which is why the shared mailboxes are empty from Saturday on.

```promql
postfix_qmgr_spool_used_bytes / postfix_qmgr_spool_max_bytes    # 1.0 = full
node_filesystem_avail_bytes{instance="mail01.rudisautotei.li", mountpoint="/var/spool/postfix"} # approaches 0
postfix_qmgr_messages{queue="deferred"}
```

```logql
{service_name="mail01"} |= "No space left on device"
{service_name="mail01"} |= "jobs@rudisautotei.li" |= "deferred"
```

**Expected numbers.** Spool reaches 20 GiB during `spam-loop` and never
recovers; ~6 600 messages stay deferred forever. The first
`No space left on device` line appears at the same moment.

**Teaching point.** Two symptoms, one resource. A student who queries only
`postfix.*` finds the cause; one who queries only IMAP finds the symptom.

---

## 2b. Reading the mail queue

The queue is the subject of the incident, so it is worth reading as a set rather
than one series at a time. `docs/contract.md` §3 has the reference table; this is
how the pieces answer a question.

### The six questions, in the order they are worth asking

```promql
# 1. Is work piling up, and where?
postfix_qmgr_messages{queue="deferred"}          # failed at least once
postfix_qmgr_messages{queue="active"}            # being delivered right now
postfix_qmgr_messages{queue="incoming"}          # not routed yet

# 2. How long has it been piling up?      <- the one that matters
max(postfix_qmgr_queue_age_seconds)

# 3. How full is the disk it is stacking on?
postfix_qmgr_spool_used_bytes / postfix_qmgr_spool_max_bytes          # 1.0 = full
node_filesystem_avail_bytes{mountpoint="/var/spool/postfix"}          # -> 0

# 4. Is it descriptors rather than bytes?
postfix_process_open_fds{postfix_process="qmgr"} / postfix_process_max_fds

# 5. Rule out the neighbouring cause: inodes
node_filesystem_files_free

# 6. Sanity: the queue files can sit inside the spool, never outside it
postfix_qmgr_queue_bytes / ignoring(spool) postfix_qmgr_spool_used_bytes   # <= 1
```

### What each one actually tells you

| Series | Answers | Does **not** answer |
|---|---|---|
| `messages{queue="deferred"}` | work that failed and is waiting | whether it is stuck or just busy |
| `messages{queue="active"}` | work in flight | whether it is making progress |
| `messages{queue="incoming"}` | mail not yet routed | — |
| `queue_age_seconds` | **how long** the oldest deferred message has waited | how many there are |
| `queue_bytes` | footprint of the queue files | **which queue** holds them (not split) |
| `spool_used/max` | how full the disk is | what filled it |
| `avail_bytes` | what a process may still write | whether writes are *failing* yet |
| `files_free` | inodes left | anything about bytes |
| `process_open_fds` | descriptors per daemon | the machine's total |

**The split is exclusive.** `active + deferred + incoming` is the total, so
`sum(postfix_qmgr_messages)` is safe and does not double-count. The split exists
because a single number cannot tell a stalled server from a busy one: 6 600 in
`deferred` and 6 600 in `active` are opposite diagnoses.

**Age over depth.** A count cannot separate "1 000 messages for a second" from
"1 000 messages for two days", and the second one is this incident. That is why
the alert in §12 fires on `queue_age_seconds > 3600` and takes the depth only as
a corroborator.

### Two traps specific to these series

- **`process_open_fds` is the exporter's own table, not Postfix's.** It sits at a
  handful out of its 1 MiB limit and does not move during the incident. The
  exhaustion to look for is `postfix_process_open_fds{postfix_process="qmgr"}`,
  which climbs with the queue and pins at 1 024 — the per-daemon limit.
- **`files_free` barely moves.** That is its value: it *rules out* an inode
  exhaustion, so a student can stop looking there. It is not a leading indicator.
- **`queue_bytes` and `spool_used_bytes` do not match on a bare comparison.**
  Both describe `mail01`, but the spool series carries an extra `spool` label, and
  PromQL arithmetic matches on the *whole* label set - so
  `postfix_qmgr_queue_bytes <= postfix_qmgr_spool_used_bytes` silently returns
  nothing, which reads as "no data" rather than "you forgot `ignoring(spool)`".
  The spool ratio above works because both sides carry the same labels.

### The gaps are the exercise

- `queue_bytes` is **total only, not per queue**. The incident is 3.1 MB messages
  accumulating in `deferred`; a per-queue byte gauge would hand over "which queue
  is eating the disk" without the reasoning. Recover it from the message count
  times the message size.
- There is **no per-recipient-domain depth**. "6 700 stuck for gmx.ch" has to come
  out of the `550` log lines, not a label.

### Why the spool limit is a metric

`postfix_qmgr_spool_max_bytes` exists so fullness is a division of two series. It
was previously a constant copied out of the scenario's `spool_max_bytes` into
this document, which is correct until somebody edits the cast — at which point
the answer key quietly stops matching the data.

---

## 3. What did the receiving side say, and was the reaction correct?

**Expectation.** `550 5.7.1 SPAM filter has blocked this source IP`, from
`gmx.ch` and `bluewin.ch`. A 5xx is **permanent**: the message must leave the
queue (bounce or drop). This MTA retries it forever, which is the actual defect.

The metric model is deliberately small: one counter per reply code, one per
message fate, and no other dimensions. The three codes are mutually exclusive, so
they add up and can be compared — which is what an alert needs:

```promql
sum by (code) (rate(smtp_delivery_attempts_total[5m]))          # 250 vs 450 vs 550
sum(rate(smtp_delivery_attempts_total{code=~"4..|5.."}[5m]))
  / sum(rate(smtp_delivery_attempts_total[5m]))                 # failure ratio
sum by (outcome) (rate(smtp_delivery_result_total[5m]))         # fate of the messages
```

The `4xx`/`5xx` class is *not* a second label: it follows from the first digit of
the code, and a `class` label that puts a `250` under either value is how a
counter stops adding up. Neither counter is labelled by remote domain — an MTA
cannot report that without unbounded cardinality, and "which domains" is a log
question (below). That gap is one of the exercises.

```logql
{service_name="mail01"} |= "status=deferred" |= "550"
```

**Expected numbers.** `attempts_total{code="550"}` climbs monotonically to ~45 000
(retries count as attempts, one message can produce seven of them) while
`code="250"` grows slowly and `code="450"` stays a trickle from greylisting —
in the incident variant the 550s become the large majority of all transactions.
`result_total{outcome="deferred"}` counts ~6 700 **messages**, which is why the
attempt counter is ~7x larger than the message counter: the ratio between them is
the retry factor, and it is visible without a single log line.

**Compare with `--variant bounce-storm`:** same 550s, but `outcome="bounced"`
rises, the deferred queue ends at 0 and `inbound` volume spikes — the MTA does
the right thing and *still* causes an incident, which is the more subtle lesson.
There the 550 attempts and the bounced messages are in a 1:1 ratio, because each
message is refused once and given up on, and the log shows the consequence of a
correct reaction: one DSN per bounce, enqueued with an empty sender.

```logql
{service_name="mail01"} |= "status=bounced"
{service_name="mail01"} |= "sender non-delivery notification"
{service_name="mail01"} |= "from=<>"
```

**Two codes that are easy to confuse.** `550` is the *remote* domain refusing the
message; `452 4.3.1 Insufficient system storage` is *mail01 itself* saying it
cannot write a queue file because the spool is full. The 452 therefore appears
only in the variants whose spool fills (`leak-to-field`, `spam-block-loop` — in
the latter it starts much later, because a trickle takes days to fill 20 GiB) and
never in `bounce-storm` or `clean-run`. A student who confuses the two will
conclude that the receiving side rejected the mail for lack of storage, which is
the wrong system.

```logql
{service_name="mail01"} |= "452 4.3.1"        # our own disk, not their policy
{service_name="mail01"} |= "550 5.7.1"        # their policy, not our disk
```

---

## 4. Was the restart a fix?

**Expectation.** No. `mta-restart` gives roughly twenty minutes of relief (long
enough to be sampled at the default window):
`dovecot.imap.command.duration` returns to baseline, `node_filesystem_avail_bytes`
leaves zero and local mail flows again — then everything re-blocks. The deferred
counter never dropped, because the messages never left.

```logql
{service_name="mail01"} |= "restart requested by operator"
{service_name="mail01"} |= "queue re-read"
```

The false hope is the tell: the spool gauge drops (the queue is rewritten,
which frees space) while `postfix_qmgr_messages{queue="deferred"}` does not move at all.
Two signals, one action, opposite conclusions — and only the deferred gauge is
right.

```promql
postfix_qmgr_messages{queue="deferred"}           # unchanged across the restart
postfix_process_uptime_seconds{postfix_process="master"}   # falls to 0, then climbs
```

`postfix_process_uptime_seconds` is the restart without a log grep: it drops to
zero at `mta-restart` and climbs afterwards, which is how a real check notices a
service that was bounced. Note that `process_open_fds` does **not** move — that
is the *exporter's* own descriptor table, not Postfix's. The exhaustion to look
at is `postfix_process_open_fds{postfix_process="qmgr"}`, which climbs with the
queue and pins at its 1024 limit.
histogram_quantile(0.95, sum by (le) (rate(dovecot_imap_command_duration_seconds_bucket[5m])))
```

**Trap.** `increase()` over a window that spans the restart looks like recovery.
Only the deferred series and a log line tell the truth.

**In `restart_true` variants (e.g. `bounce-storm`) the restart really does
drain the queue — make students notice that the *same action* had a different
effect because the fault was different.

---

## 5. What took the shop down, how long was it unnoticed?

**Expectation.** A developer ran a destructive statement on production instead
of disabling a feature flag:

```logql
{service_name="postgres"} |= "AUDIT"
# AUDIT statement executed by developer@bastion: DELETE FROM newsletter_recipients WHERE campaign = 'NL-2024-11';
{service_name="postgres"} |= "still waiting for"
# lock wait: process 22914 still waiting for AccessExclusiveLock on relation newsletter_recipients ...
{service_name="postgres"} |= "duration: "
# duration: 30012.418 ms statement: SELECT r.id, r.email FROM newsletter_recipients r ...
{service_name="shop-api"} |= "FATAL"
```

The audit line names the trigger; the lock wait and the statement timings name the
mechanism and the aftermath, so the shop outage can be read from the database's
own log rather than only from the client's counters.

Impact:

```promql
sum by (http_response_status_code) (rate(http_server_request_count_total[1m]))
shop_orders_completed_total
```

100 % 5xx for the whole `outage-unnoticed` + `outage-noticed` window;
`shop_orders_completed_total` flat.

**The expensive number.** ~60 story minutes with 100 % 5xx and **zero** helpdesk
tickets, followed by ~3 tickets/minute for twenty minutes and ~1/minute after
that. On a 45 m window that is about 2 m 45 s of wall time between the audit line
and the first outage ticket — the students can measure it directly in Loki:

```logql
{service_name="ticketing"} |= "Onlineshop nicht erreichbar"
```

Note the shape of the line while you are there: `New ticket #8123 created:
<subject>`, `INFO`, one subject per customer complaint. The helpdesk log is
ordinary traffic interrupted by the incident, not a stream of errors — a ticket
is a customer telling a story, so it never contains the diagnosis.

**Why it matters.** Monitoring knew; nobody was looking because no alert was
attached to the 5xx rate.

---

## 6. Can you go from a failing request to the cause?

**Expectation.** Partially, and the gap is the lesson.

Works: `shop-web` server span → `shop-api` child → `postgres` child. The failing
trace carries the panic as a log line with a `trace_id` (`pq: terminating
connection due to administrator command`, or a nil-pointer from the empty result),
so Tempo → Loki works for the panic. Note that the panic text varies and that the
*error class* is unambiguous: `db_client_query_errors_total{error_type}` reports
connection failures and timeouts only, and `syntax` stays at zero — a SQL syntax
error is a deterministic bug that would not scale with an outage, so its absence
is one of the readings that rules "a bad migration" out.

Does not work: the *audit* line (the actual executed statement) is on
`postgres` with no trace id, and the whole mail failure is invisible in trace
data. `mail01` has no spans at all — Postfix and Dovecot are not instrumented —
so the retries, the `550` replies and the full spool exist only in the MTA log,
which carries no `trace_id`.

What the trace view *does* offer for the mail path is the shop's side:

```traceql
{ resource.service.name = "newsletter-worker" }        # the one campaign job span
{ resource.service.name = "mail-relay" }               # SMTP submit, status OK
{ resource.service.name = "delivery" }                 # CI pipelines, incl. the failures
```

Two things to draw out with the students:

- every `SMTP submit` span is green, because the MTA accepted the message with
  `250`; success at submission is not delivery,
- the span carries `email.queue_id`, so a submission *can* be matched to the
  matching `queued as` line by hand — that is the correlation the trace id would
  normally give for free.

```traceql
{ resource.service.name = "mail-relay" && span.email.queue_id = "3FA4AD7EEC" }
```

```logql
{service_name="mail01"} |= "3FA4AD7EEC"
```

**Discussion.** What would you need to close the gap? Correlating the DB audit
log to the connection/session, and a `trace_id` in the MTA log format — which
would mean instrumenting the MTA, or at least propagating the submission's trace
context through the queue.

The same gap bites the ordinary mail: `mail-relay` reports the `452` on its own
spans and logs, and `mail01` reports the reject in its log, but nothing links the
two beyond the timestamp and the recipient address. Question 11 walks through it.

---

## 7. What data was lost, and how do you prove it?

**Expectation.** Two things at once:

1. A **flatline** of `shop_orders_completed_total` for the whole outage.
2. A **counter reset** when the Friday backup is restored: the counter falls back
   to its Friday value because the orders from Friday evening to Wednesday were
   never backed up.

```promql
shop_orders_completed_total
resets(shop_orders_completed_total[6h])          # 1 at the restore
increase(shop_orders_completed_total[6h])        # undercounts or looks negative
shop_revenue_total{currency="CHF"}
```

```logql
{service_name="postgres"} |= "Restore from backup"
{service_name="checkout"} |= "order-sync"          # divergence > 0 after the restore
{service_name="checkout"} |= "Stundenbericht"      # 0 orders per hour while down
```

**Expected numbers.** ~7 400 orders at the end, but ~3.5 days of order flow
missing; the reset is exactly one, at the restore point.

**Teaching point.** `rate()` and `increase()` silently absorb a reset. The
honest query is `resets()` plus a look at the raw counter.

---

## 8. Was customer data exposed?

**Only in variants with `recipient_disclosure=to_field`** (default
`leak-to-field`). Evidence, strongest first:

```logql
{service_name="newsletter-worker"} |= "To: header"
# building To: header with 12400 addresses (421600 bytes)
{service_name="newsletter-worker"} |= "Campaign NL-2024-11 started"
{service_name="mail01"} |= "security@rudisautotei.li"     # the disclosure report
{service_name="mail01"} |= "to=<kunde.00042@gmx.ch>"   # individual recipients
```

Trace attribute: `newsletter.mode=to_field` on the campaign span, and
`newsletter.recipients=12400` on a single trace — one trace for the whole
disclosure.

**Compare with `bcc-flood`:** identical queue and spool curves, no
`newsletter.mode=to_field`, no disclosure mail. That comparison is the fastest
way to show the leak was *not* what broke the mail server.

**Discussion.** The leak was discovered via an external report on Wednesday,
i.e. by a customer, not by monitoring. No alert can catch this by itself; what
can?

---

## 9. Which three alerts?

Good answers cluster around:

1. **Permanent rejection ratio** — catches the actual defect. Because the reply
   codes are disjoint label values of one counter, the expression is a plain
   division and no `class` label is needed (`5..` *is* permanent):
   ```promql
   sum(rate(smtp_delivery_attempts_total{code=~"5.."}[15m]))
     /
   sum(rate(smtp_delivery_attempts_total[15m])) > 0.2
   ```
2. **Queue age** — the earliest symptom, and the only one that says *how long*.
   ```promql
   max(postfix_qmgr_queue_age_seconds) > 3600
   ```
   A count says how much is stuck; the age says for how long, and only the age
   would have paged on Saturday night rather than Monday morning. Pair it with
   `postfix_qmgr_messages{queue="deferred"} > 1000` if you want the size too.
3. **Spool fullness** — predicts the local-mail outage before it happens.
   ```promql
   postfix_qmgr_spool_used_bytes / postfix_qmgr_spool_max_bytes > 0.9
   node_filesystem_avail_bytes{mountpoint="/var/spool/postfix"} < 1e9
   node_filesystem_free_bytes{mountpoint="/var/spool/postfix"}
     - node_filesystem_avail_bytes{mountpoint="/var/spool/postfix"}   # the root reserve
   ```
   The denominator is the scenario's `spool_max_bytes` (21 474 836 480), not a
   round 2 GiB: with the wrong divisor the ratio crosses 1 on the first sample
   and the alert fires from day one.
4. **5xx ratio** — the one that would have saved six hours.
   ```promql
   sum(rate(http_server_request_count_total{http_response_status_code=~"5.."}[5m]))
     / sum(rate(http_server_request_count_total[5m])) > 0.05
   ```

Ask for the measured noise level: the healthy 5xx baseline is ~0.02 % of requests
(it is deliberately an order of magnitude inside the 99.9 % objective), so 5 % is a
safe threshold; `postfix_qmgr_messages{queue="deferred"}` is 0 for days, so >1000 has
essentially no false positives.

---

## 9c. The four mail-monitoring mistakes, and the series that refute them

**A. Queue depth without queue age.** Depth alone fires on the healthy week
(`postfix_qmgr_messages` peaks ~1 950 during a normal campaign) and says nothing
in the incident (pinned at 6 607 for days). The refutation is
`postfix_qmgr_queue_age_seconds`: 0 through the healthy campaign, 368 220 s
(4.26 days) in the incident. Depth says *how much*, age says *how long*, and only
the second one separates "busy" from "stuck". Alert on the age.

**B. Combining all providers into one rate.** The single rate hides the two
things that matter. Split it:

```promql
sum by (provider_class) (rate(smtp_delivery_provider_permfail_total[5m]))
 / sum by (provider_class) (rate(smtp_delivery_provider_attempts_total[5m]))
```

The `blocklist` provider refuses from its first attempt. The `greylist` provider
answers 4xx first and only refuses on the retry, so its permanent-failure share
is *lower* (19 819 of 26 425 against 23 122 of 26 425) even though it blocks
exactly as hard in the end. A merged rate averages those two into a number that
describes neither, and it moves on a different schedule than either of them —
which is what makes "the rejections started at 10:00" wrong for one provider.

**C. Every 4xx is reputation damage.** There are two 4xx classes in the data and
neither is reputation:

- `450 4.2.0 Greylisted, try again later` — a greylisting hold. Normal SMTP flow
  control, and the greylisting provider sends it *before* it ever blocks you.
- `452 4.3.1 Insufficient system storage` — our own spool, refused at RCPT. The
  MTA is refusing to *store* the message; the remote has not been consulted.

The series that proves it is `smtp_delivery_provider_tempfail_total{provider_class="greylist"}`,
and every one of those has a matching log line naming the host, the DSN class and
the queue id. `provider_permfail_total` is the reputation series: it only moves
on `550 5.7.1`. If a student alerts on "any 4xx from a provider", they page on
the greylisting churn *and* on their own full disk.

**D. Changing a delivery setting before naming the stream.** Four streams share
the MTA and only one is hurt:

| Stream | Signal | In the incident |
|---|---|---|
| campaign submissions | `newsletter.recipients`, `messages{queue="deferred"}` | blocked, 6 606 stuck |
| shop submissions | `postfix_smtpd_messages_received_total{origin="submission"}` | keeps arriving, refused with 452 |
| inbound from outside | `…{origin="inbound"}` | refused at RCPT once the spool is full |
| local delivery | `postfix_local_status_total{status="deferred"}` | stops — the actual symptom |

The refutation is the `origin` split plus `postfix_qmgr_messages{queue}`. A
queue-wide change — a shorter `maximal_queue_lifetime`, a bigger
`queue_run_delay` — is aimed at the *deferred* queue, which is the campaign's.
The stream that pays for it is `origin="submission"`: the shop's order
confirmations, which the same relay hands over that same MTA and which are
already being refused with 452. The queue names and the origin split are what
make that argument a measurement instead of an opinion.

## 10. Which signals were unhelpful?

Expected answers:

- `mail01` logs have **no trace ids** and no OTel resource attributes; log and
  trace views cannot be joined. Only `service_name` is available.
- The MTA emits **no spans at all**. A trace view shows a successful campaign
  job and thousands of green `SMTP submit` spans while the queue never drains —
  a green trace next to a failing system is the most misleading signal in the
  dataset.
- Mailbox access is **untraced** — there is no span for IMAP, only a latency
  histogram.
- Two metric vocabularies (`http.server.*` vs `postfix.*`) force two mental
  models and two dashboards.
- Business-facing log lines are German, technical ones English; a naive
  `|= "error"` filter misses half of them.
- With `--nasty=spam` the log volume makes Loki queries slow; that is the point
  of that flag.

---

**If your facilitator enabled the red herrings** (`--nasty redherrings`),
these are the extra temptations, and each one resolves:

- `db_locks_waiting` spikes to 12 at the destructive command and is back to zero
  within the minute, while the shop is down for hours afterwards. Transient, so
  not the cause.
- `db_client_query_duration{db_operation_name="DELETE"}` stays at ~41 ms: the
  fastest query in the window is the one that deleted everything. Cross-check
  against `db_client_rows_affected_total`, which shows 12 400 rows.
- `node_load1` and `node_memory_available_bytes` move only during the restart's
  queue rewrite and are back to baseline afterwards. The mail is still broken.
- `node_network_receive_bytes_total` flattens *after* the spool fills. A cause
  cannot follow its effect.
- `shop_cache_hit_ratio` falls with the 5xx rate and returns the instant they
  stop, because a failed request never reaches the cache.

The test for all five: does the signal move **before** the incident, or with it?
Only the queue age and the row count do.

## 10b. Which pod broke, and is the cluster the problem?

**Expectation.** The shop is ten single-replica deployments in namespace `shop` on
two nodes, and the cluster is *not* the problem: no pod restarts, one ready
replica per deployment throughout. What the cluster layer does show is the shape
of the failure — a worker that is blocked rather than busy, and a database that
is doing all the work.

```promql
container_cpu_usage{k8s_container_name="newsletter-worker"}   # 1.1 cores, then 0.03
container_cpu_usage{k8s_container_name="shop-api"}            # falls to ~0.02 during the outage
container_cpu_usage{k8s_container_name="postgres"}            # ~0.95 while 96 clients wait
kube_pod_container_status_restarts_total                      # 0 everywhere
kube_deployment_status_replicas_ready                         # 1 per deployment
kube_pod_start_time_seconds{k8s_container_name="newsletter-worker"}   # a new pod at the deploy
```

`container_cpu_usage` is the one to reach for when someone says "the worker is
overloaded": at 0.03 cores it is *waiting on the MTA*, not computing, and the fix
is on the mail host. `kube_pod_start_time_seconds` is how a release shows up as a new pod
rather than a renamed one. And a restart count of zero is a finding: it rules out
the crash loop that the 5xx flood looks like from the outside.

---

## 11. The shop kept selling — did the customers hear about it?

**Expectation.** No. This is the second correlation signal, and it is the one a
team that only looks at the shop will miss entirely.

`mail-relay` is the shop's own SMTP client, not the MTA. It carries **all**
outgoing mail, and the newsletter is only the loudest part of it:

| Kind | Sent by | Rate |
|---|---|---|
| `order_confirmation` | `checkout`, one per completed order | ~1/min while the shop is up |
| `ticket_notification` | `shop-api`, after posting a ticket | follows the helpdesk |
| `password_reset` | `customer-account` | a few per hour |

```promql
sum by (messaging_email_kind, smtp_outcome) (rate(messaging_client_messages_sent_total[5m]))
histogram_quantile(0.9, sum by (le) (rate(messaging_client_send_duration_seconds_bucket[5m])))
```

Healthy traffic is flat: `order_confirmation{outcome="accepted"}` ≈ 1/min from the
first minute, `send.duration` p90 well under a second.

**The interesting part.** From the moment the spool reaches 100 % the accepted
series flatlines and `outcome="rejected"` takes over — while
`shop_orders_completed_total` is still climbing, because the shop is fine:

```promql
sum(rate(messaging_client_messages_sent_total{smtp_outcome="rejected"}[5m]))
  / sum(rate(messaging_client_messages_sent_total[5m]))
```

The MTA answers **`452 4.3.1 Insufficient system storage`**. That is a *transient*
(4xx) reply, and it is correct: Postfix must refuse a message it cannot write to
disk, and telling the client to retry is the specified behaviour. The MTA is not
broken here; the spool is full, for the reasons in questions 1–3.

```logql
{service_name="mail-relay"} |= "452"
{service_name="mail01"} |= "NOQUEUE: reject" |= "452"
{service_name="mail-relay"} |= "order_confirmation" |= "failed"
```

Both sides carry the same reply: the relay logs the failed attempt and schedules a
retry, the MTA logs the reject with the client and envelope. The trace agrees —
`SMTP submit` spans under `POST /checkout`, `POST /api/v1/support` and `send
password reset` turn `Error` and carry `smtp.status_code=452`, while the caller's
own span stays `OK`:

```traceql
{ resource.service.name = "mail-relay" && status = error }
```

**Why nobody noticed.** The confirmation failure is invisible to every
shop-centric dashboard: the order completed, the request returned 200, the
revenue counter moved. Only the relay's own error ratio (or a customer calling)
shows it. That gap — "the business metric is green, the side effect is failing" —
is the lesson, and it is exactly the class of failure that email, webhooks and
queue publications produce in real systems.

**Expected numbers.** In the incident variant the accepted confirmations stop
partway through `campaign` and never recover (the spool is never drained, in
`leak-to-field` the mail problem is never fixed): a few hundred accepted, then
rejects for the rest of the story. In `clean-run` there is no reject at all. In
`spam-block-loop` the trickle fills the spool far more slowly, so the rejects
start much later — the signal follows the spool, not the newsletter.

**Common wrong turn.** Blaming the MTA for the 452, or reading the relay's error
ratio as "the shop is down". Check `shop_orders_completed_total` next to it: the
shop is selling, the mail is not leaving.

---

## 12. SLOs, and the page that would have caught this

**A. The SLIs.** Each is a ratio of two label values of one counter, which is
why the counters are labelled the way they are:

| Journey | Indicator | Expression |
|---|---|---|
| Browsing and checkout | availability | `1 - (5xx rate / all requests)` over `http_server_request_count_total` |
| Order confirmations | deliverability | `250 / (250+450+550)` over `smtp_delivery_attempts_total` |
| Shared mailboxes | delivery | `postfix_local_status_total{status="sent"}` over the total of `sent`+`deferred` |

Add a fourth if the group is strong: **relay acceptance**,
`messaging_client_messages_sent_total{smtp_outcome="accepted"}` over the total for
that kind. It is the signal that proves the shop's own mail stopped leaving while
the shop still sold.

**B. The SLOs.** The numbers have to come from the data, not from habit:

| Journey | Healthy | During the outage | Defensible target |
|---|---|---|---|
| Shop availability | ~0.02 % 5xx (99.98 %) | ~35 % 5xx in the window, 100 % at the peak | 99.9 % |
| SMTP acceptance | ~100 % (250 dominates) | ~11 % accepted | 98 % |
| Local delivery | steady | flat from Saturday | 99 % |

The trap to watch for: a target the healthy shop already misses is not a target.
The healthy 5xx rate is deliberately an order of magnitude *inside* the 99.9 %
budget — if you pick 99.99 % the budget is empty before the incident, which is
exactly what an early version of this dataset did and why it could never fire.

**C. The burn rate.** `slo_burn_rate_ratio` is the 5xx share divided by the budget
(0.001). It sits at ~0 while healthy and runs into the hundreds during the
outage. A conventional multi-window rule (1 h *and* 5 m windows both above 14.4)
pages quickly without flapping. Doing the same by hand for SMTP: the healthy ratio
is ~0, so any threshold above the noise fires immediately at the first 550.

**D. The four alerts.** (All four are known to fire on this dataset, at the times
in `docs/telemetry-eval-findings.md`; the preventive one fires ~60 s before the
availability one, which is the ordering the exercise is about.)

1. **Mail queue age** — fires Saturday, days before a human notices:
   ```promql
   max(postfix_qmgr_queue_age_seconds) > 3600
   ```
2. **Shop availability**, the one that saves six hours:
   ```promql
   sum(rate(http_server_request_count_total{http_response_status_code=~"5.."}[5m]))
     / sum(rate(http_server_request_count_total[5m])) > 0.05
   ```
3. **Budget burn** rather than an instant rate, so a slow burn still pages:
   ```promql
   slo_burn_rate_ratio > 14.4
   ```
   `slo_burn_rate_ratio` is the instantaneous rate (1 = on plan for the 30-day target);
   `slo_error_budget_remaining_ratio` is the integral of it over the window the capture
   covers. The two must agree: a healthy week burns at ~0.2 and loses ~3 % of the
   budget, not a quarter of it. If a group reports that the budget "fell 24 % in an
   evening while burn rate said 0.2", they have caught a real modelling error —
   one this dataset had until the fifth evaluation pass.
4. **The preventive one** — the only alert that fires on the *action* rather than
   the damage:
   ```promql
   increase(db_client_rows_affected_total{db_operation_name="DELETE"}[5m]) > 100
   ```
   Ordinary housekeeping deletes a row at a time and never approaches the
   threshold; the destructive statement reports **12 400** rows in one step. This
   is the alert that would have stopped the outage before it started, and it only
   exists because the row count is exported — the audit log line alone is not
   something you can page on.

**E. What does not work.** The inode series exists
(`node_filesystem_files_free`), and it is the right thing to check and then rule
out: the spool fills on bytes, so the free inodes barely move. Writing the alert
*and* showing it does not fire is the stronger answer — and it is only possible
because both the byte series and the inode series are exported. Also say that
`avail` is the number to page on, not `free`: the device keeps a 5 % root
reserve, so at the moment Postfix reports `ENOSPC` the gauge still shows about a
gigabyte unallocated. An alert on `free_bytes` would have fired hours late.
A burn-rate alert on *local delivery* is possible too: it needs a failure
counter, and it has one. It has one: `postfix_local_status_total{status}` partitions
the fates, so the ratio is a division. Counting only successes (an earlier
version of this dataset did) makes delivery stopping a flatline that says nothing
about why, which is not something a student can alert on.

The *disclosure* is alertable. `newsletter.message.header_recipients` carries the
number of addresses in the `To:` header and is labelled `newsletter.mode`, so the
preventive rule exists:

```promql
newsletter_message_header_recipients > 100   # one message per person, or a bulk leak?
```

It reads 1 until the campaign builds its bulk message and 12400 from then on, and
it is 1 in the `bcc_ok` variants. The campaign span carries the same numbers
(`newsletter.recipients=12400`, `newsletter.mode=to_field`); the difference is that
a span attribute cannot be alerted on. A group that writes the rule against the
span, or that says "I can prove the leak but not page on the next one", has missed
the series — see KI-24 in `docs/telemetry-eval-findings.md`.

**F. Proving it fires.** Grafana alert rules evaluate at "now", and the capture is
a finished replay, so a rule only fires while data is still arriving. Pinning the
time picker to the incident window and running the expression in Explore shows the
transition but is the weaker claim: it proves the expression selects the right
data, not that the rule would have paged. Running the simulator live (`make run`,
optionally `--phase db-command` to start at the destructive command) and watching
`Normal → Firing` is the strong claim. Expect the students who only did Explore to
have thresholds that are off by an order of magnitude — that is the lesson.

---

## Note: nothing in the data states the diagnosis

`data.loss.window` and the simulator's build stamp are deliberately not emitted.
The pipeline log shows a job that fails on its own terms, and the shop shows
numbers, not conclusions, so the chain has to be read rather than grepped:
`delivery` (no image for `v1.3.9`) → `checkout` (`order-sync` divergence) →
`postgres` (the restore).

```logql
{service_name="delivery"} |= "MANIFEST_UNKNOWN"
{service_name="delivery"} |= "job failed"
```

---

## Stretch answers

**A. Payload arithmetic.** 12 400 × 3.1 MiB ≈ 37.5 GiB. At the observed queue
rate (3 messages/s of 3.1 MB, ~75 Mbit/s) that is ~1.9 h of pure transfer —
longer than the 60-minute campaign window, which is why the queue outlives the
campaign. The spool is 20 GiB, so the campaign can never be held in it: that
mismatch is the root cause of the saturation.

**B. Queue age.** The signal is `postfix.qmgr.queue_age_seconds`, the age of the
oldest deferred message; Postfix also logs the same number per message as
`delay=`. A count cannot distinguish "1 000 messages for a second" from "1 000
messages for two days", and only the age makes the weekend visible:
`postfix_qmgr_queue_age_seconds > 86400` is Saturday's outage, still there on
Monday. Compare it with `postfix_qmgr_messages{queue="deferred"}`, which has been above
6 000 since Saturday and never drains.

**C. Fastest distinguishing metric.** `smtp_delivery_attempts_total{code="550"}`
exists in every rejecting variant and is absent in `clean-run`; then check
`outcome="bounced"` growing (present in `bounce-storm` but draining) and finally
`http_server_request_count_total{http_response_status_code="500"}` (only in
`db_delete_where` variants).

**D. Window size.** With `--window 90m` nothing changes in *content* — the same
events, trace ids and log lines — but each phase gets twice as many samples, so
short phases (`mta-restart` is ~1 m 22 s at 45 m) become readable. Students who
notice "my p95 looks blocky" are learning why scrape interval and event rate
have to match.

**E. Which CPU mode.** `node_cpu_utilization_ratio{mode="iowait"}` is the one
that matters here: at the restart it is ~0.48 of all four cores against ~0.22
user and ~0.15 system, so the host is waiting for the disk, not computing. A
group that reports "the mail server was CPU saturated" has read the total and
skipped the split — the fix for a disk-bound queue is not more CPU.

**F. Rates of story-time counters.** `node_cpu_seconds_total` accumulates
*story* seconds, so in a compressed replay `rate()` over it is multiplied by the
compression factor (~22x at `--window 45m`): about 80 cores on a four-core host.
That is the replay, not the host. Use `node_cpu_utilization_ratio{mode}`, which
is the share of all cores spent in a mode and sums to 1, for anything
ratio-shaped — and say why, because "my CPU rate is impossible" is exactly the
kind of finding a naive analysis files against a real exporter.

---

## Facilitator notes

- Reset before each class:
  ```bash
  kubectl -n otel-lab delete job shop-sim-load --ignore-not-found
  kubectl -n otel-lab delete job shop-sim-load --ignore-not-found
  kubectl apply -f deploy/argocd/app-of-apps.yaml   # the load Job is a PostSync hook
  ```
- Two students with the same variant and seed must see identical trace ids.
  If they do not, the collector is rewriting them (check for a `batch` processor
  with `resource` manipulation) — not a simulator bug.
- The trap that catches most groups: reading `postfix_qmgr_messages` (the whole
  queue) without asking *which* queue or *how old* its messages are. The next
  question is `postfix_qmgr_messages{queue="deferred"}` and
  `postfix_qmgr_queue_age_seconds`; the counts describe the backlog, the age
  describes how long it has been there.
