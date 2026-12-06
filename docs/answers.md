# Answer key — newsletter incident (facilitator copy)

Everything below refers to the **default variant `leak-to-field`** unless stated
otherwise. Numbers are from seed `20241201`, a 45 m compression window and
`--profile vm`; they are stable across runs of that configuration and shift
slightly with `--volume` and `--window`. Treat exact figures as "about", except
the ones the tests assert.

Timestamps depend on your run: with `--anchor now` the story ends at the moment
you loaded it. Use *relative* positions (durations between events), not absolute
clock times, when discussing with students.

---

## 1. When did mail delivery start failing?

**Expectation.** The first `550` rejection is in the `spam-loop` phase, minutes
after the campaign starts — on Saturday, **not** on Monday when the tickets
appear. The very first signal is neither: it is the queue metric
(`postfix.qmgr.messages_deferred`) rising during `campaign`.

Queries:

```promql
sum by (code, class) (rate(smtp_delivery_attempts_total[5m]))
sum(postfix_qmgr_messages_deferred)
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
postfix_qmgr_spool_used_bytes / 21474836480          # 1.0 = full
node_filesystem_avail_bytes{mountpoint="/var/spool"} # approaches 0
postfix_qmgr_messages_deferred{queue="deferred"}
```

```logql
{service_name="mail01"} |= "No space left on device"
{service_name="mail01"} |= "jobs@rudisauto.ch" |= "deferred"
```

**Expected numbers.** Spool reaches 20 GiB during `spam-loop` and never
recovers; ~6 600 messages stay deferred forever. The first
`No space left on device` line appears at the same moment.

**Teaching point.** Two symptoms, one resource. A student who queries only
`postfix.*` finds the cause; one who queries only IMAP finds the symptom.

---

## 3. What did the receiving side say, and was the reaction correct?

**Expectation.** `550 5.7.1 SPAM filter has blocked this source IP`, from
`gmx.ch` and `bluewin.ch`. A 5xx is **permanent**: the message must leave the
queue (bounce or drop). This MTA retries it forever, which is the actual defect.

```promql
smtp_delivery_attempts_total{class="permanent", code="550"}
smtp_delivery_result_total{outcome="delivered", remote_domain="gmx.ch"}  # empty
```

```logql
{service_name="mail01"} |= "status=deferred" |= "550"
```

**Expected numbers.** `result_total{outcome="delivered",remote_domain="gmx.ch"}`
never appears; `attempts_total{code="550"}` climbs monotonically.
`deferred 272` (greylisting) vs `delivered 5 626`.

**Compare with `--variant bounce-storm`:** same 550s, but `outcome="bounced"`
rises, the deferred queue ends at 0 and `inbound` volume spikes — the MTA does
the right thing and *still* causes an incident, which is the more subtle lesson.

---

## 4. Was the restart a fix?

**Expectation.** No. `mta-restart` gives roughly four minutes of relief:
`dovecot.imap.command.duration` returns to baseline and local mail flows. Then
the same deferred queue re-blocks the spool. The deferred counter never dropped.

```logql
{service_name="mail01"} |= "restart requested by operator"
{service_name="mail01"} |= "queue re-read"
```

```promql
postfix_qmgr_messages_deferred           # unchanged across the restart
dovecot_imap_command_duration            # p95 drops, then climbs again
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
{service_name="shop-api"} |= "FATAL"
```

Impact:

```promql
sum by (http_response_status_code) (rate(http_server_request_count[1m]))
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
trace carries `pq: syntax error at or near "WHERE"` as a log line with a
`trace_id`, so Tempo → Loki works for the panic.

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
{service_name="mail01"} |= "security@rudisauto.ch"     # the disclosure report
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

1. **Permanent rejection ratio** — catches the actual defect.
   ```promql
   sum(rate(smtp_delivery_attempts_total{class="permanent"}[15m]))
     /
   sum(rate(smtp_delivery_attempts_total[15m])) > 0.2
   ```
2. **Queue age / deferred growth** — the earliest symptom.
   ```promql
   sum(postfix_qmgr_messages_deferred) > 1000 and
   deriv(sum(postfix_qmgr_messages_deferred)[1h]) > 0
   ```
   (no queue-age metric exists — that is the missing signal, see stretch B)
3. **Spool fullness** — predicts the local-mail outage before it happens.
   ```promql
   postfix_qmgr_spool_used_bytes / 2147483648 > 0.9
   ```
4. **5xx ratio** — the one that would have saved six hours.
   ```promql
   sum(rate(http_server_request_count{http_response_status_code=~"5.."}[5m]))
     / sum(rate(http_server_request_count[5m])) > 0.05
   ```

Ask for the measured noise level: baseline 5xx is ~0.2 % of requests, so 5 % is a
safe threshold; `postfix_qmgr_messages_deferred` is 0 for days, so >1000 has
essentially no false positives.

---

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

**B. Queue age.** There is no age metric — only counts. With counts you cannot
distinguish "1 000 messages for a second" from "1 000 messages for two days".
The missing signal is the age of the oldest message (Postfix logs it per message
as `delay=`). Suggest deriving it from log timestamps, or asking for a
`postfix.qmgr.queue_age_seconds` gauge.

**C. Fastest distinguishing metric.** `smtp_delivery_attempts_total{code="550"}`
exists in every rejecting variant and is absent in `clean-run`; then check
`deferred` growth (present in `bounce-storm` but draining) and finally
`http_server_request_count{http_response_status_code="500"}` (only in
`db_delete_where` variants).

**D. Window size.** With `--window 90m` nothing changes in *content* — the same
events, trace ids and log lines — but each phase gets twice as many samples, so
short phases (`mta-restart` is ~1 m 22 s at 45 m) become readable. Students who
notice "my p95 looks blocky" are learning why scrape interval and event rate
have to match.

---

## Facilitator notes

- Reset before each class:
  ```bash
  kubectl -n otel-lab delete job shop-sim-load --ignore-not-found
  kubectl apply -f deploy/k3s/60-shop-sim-load-job.yaml
  ```
- Two students with the same variant and seed must see identical trace ids.
  If they do not, the collector is rewriting them (check for a `batch` processor
  with `resource` manipulation) — not a simulator bug.
- The trap that catches most groups: querying `postfix_qmgr_messages` (active
  queue, never large) instead of `postfix_qmgr_messages_deferred`.
