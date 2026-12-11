# SCENARIO — "the newsletter Friday" (rudisautoteile.ch)

The single incident every preset of this simulator tells, and what the data must
show. Source of truth: `postmortem.md`. Everything below is the *story*; the
YAML `scenarios/newsletter-leak.yaml` is the machine-readable version of the same
facts (timings and cast there, fault axes in the presets).

The story is German-Swiss corporate reality: log messages from the shop and CI are
English (like the code), business-facing lines — helpdesk tickets, CAB mail,
security report — are German. Students must handle both.

---

## 1. Cast

| Element | Value |
|---|---|
| Company / shop | Rudis Autoteile, `www.rudisautoteile.ch` (shop), `shop-api` behind it |
| Mail infra | `mail01.rudisautoteile.ch` — Postfix-style MTA (`mail01`) + Dovecot-style IMAP, **untraced**: no spans, only metrics and log lines without `trace_id` |
| Shop SMTP path | `mail-relay` (the app's instrumented SMTP client wrapper) → `mail01`; the submissions are traced, the deliveries are not |
| Ordinary mail | `mail-relay` sends order confirmations (`checkout`, one per order), ticket acknowledgements (`shop-api`) and password resets (`customer-account`): ~1.3 messages per active story minute, all week |
| Shop services | `shop-web` (the storefront), `shop-api` (the order API behind it), `cart`, `checkout`, `catalog` (product data), `customer-account` (account area: web login and password reset). Each is a single-replica deployment in namespace `shop`, and each exports the HTTP golden signals — except `customer-account`, whose sign-in page is the one place a *shopper* interacts with the shop by name |
| Newsletter | feature "Kunden-Newsletter", `newsletter-worker` batch job, deployed Friday evening as `v1.4.0` |
| Recipients | **12 400** verified customers, 6 external domains + own domain |
| Message | single message, **3.1 MB** (inline images), all recipients in `To:` (in the default preset) |
| Blocking targets | `gmx.ch` and `bluewin.ch` answer `550 5.7.1 SPAM filter has blocked this source IP` for **6 700** recipients (54 %) |
| Local mailboxes | `security@`, `newsletter@`, `jobs@`, `hrdienst@` ("Spezialthemen-Postfächer") |
| Backup | last successful backup **Friday, before the deploy** |
| Deployment pipeline | `delivery` — no artifact history, one developer, no rollback |

Numbers are chosen so the arithmetic survives a curious student:

- one 3.1 MB message × 12 400 recipients ≈ **38.4 GB** of outbound `DATA` on a
  mail host with a **20 GB** spool ⇒ the spool fills up with one campaign;
- 6 700 permanently failing recipients that are never removed keep ≈ **21.8 GB**
  pinned, more than the 20 GiB spool can hold, so the spool sits at 100 % and
  even *local* delivery — which shares the spool — fails from Saturday on.

---

## 2. Story timeline

`T0` = story offset 0. Idle segments are collapsed to zero wall time by default
(`--keep-idle` to restore them) but **still advance world state**.

| # | Phase id | Kind | Story start | Duration | Story label | What happens |
|---|---|---|---|---|---|---|
| 1 | `pre-deploy` | active | 0 | 90 m | Fri 18:00–19:30 | Healthy shop, healthy mail, ~3 req/s, few mails |
| 2 | `deploy` | active | 90 | 10 m | Fri 19:30–19:40 | `newsletter-worker v1.4.0` deployed; dev sends himself one newsletter (1 recipient, 3.1 MB) — works |
| 3 | `gap-fri-night` | **idle** | 100 | 800 m | → Sat 09:00 | nothing emitted; no state change of interest |
| 4 | `campaign` | active | 900 | 60 m | Sat 09:00–10:00 | campaign `NL-2024-11` to 12 400 recipients, one SMTP transaction each, `To:`-header with all addresses |
| 5 | `spam-loop` | active | 960 | 180 m | Sat 10:00–13:00 | `550` answers on 6 700 recipients; retried anyway with backoff; spool 12 % → 100 %; queue never drains |
| 6 | `gap-weekend` | **idle** | 1140 | 2580 m | → Mon 08:00 | spool reaches 100 %, first `ENOSPC`, local delivery starts deferring; users notice nothing yet |
| 7 | `imap-degradation` | active | 3720 | 150 m | Mon 08:00–10:30 | IMAP `FETCH` p95 ×20, login failures, helpdesk tickets ramp, no new mail in special-topic mailboxes |
| 8 | `gap-monday` | **idle** | 3870 | 2670 m | → Wed 07:00 | incident still open; queues/tickets unchanged |
| 9 | `cab-detection` | active | 6540 | 45 m | Wed 07:00–07:45 | `security@` receives the Monday-evening disclosure report (sent by a customer), CAB meets, privacy incident declared |
| 10 | `mta-restart` | active | 6585 | 30 m | Wed 07:45–08:15 | `mail01` restarted: metric **gap**, queue resets to 0, deliveries flow again, 4 m later the spool refills from the still-queued flood |
| 11 | `db-command` | active | 6615 | 2 m | Wed 08:15–08:17 | developer runs `DELETE FROM newsletter_recipients …` on production → `shop-api` panics, `shop-web` 5xx |
| 12 | `outage-unnoticed` | active | 6617 | 60 m | Wed 08:17–09:17 | 100 % 5xx, orders 0, **no tickets yet** (monitoring alone flags it) |
| 13 | `outage-noticed` | active | 6677 | 120 m | Wed 09:17–11:17 | helpdesk flood, on-call wakes up, `delivery` build of old artifact fails (no history) |
| 14 | `artifact-rescue` | active | 6797 | 60 m | Wed 11:17–12:17 | attempts to rebuild/roll back: pipeline errors, missing artifact, no tag |
| 15 | `restore` | active | 6857 | 120 m | Wed 12:17–14:17 | Friday backup restored; shop returns; orders from Fri 19:40 → Wed 12:17 are gone |
| 16 | `recovery-tail` | active | 6977 | 60 m | Wed 14:17–15:17 | healthy again, burn-rate charts, data-loss discovery |

**Totals** — story 7 037 min (≈ 4.9 days), of which **987 min (16 h 27 m) are
active** and 6 050 min idle. Idle collapse is what makes the story watchable.

### Wall-clock mapping

| Mode | Formula | Full story takes |
|---|---|---|
| `--speed 1` | 1 story-min = 1 wall-min | 16 h 27 m |
| `--speed 50` | 1 story-min = 1.2 wall-s | **19 m 44 s** (recommended live) |
| `--speed max` | flow-controlled | seconds to minutes, throughput bound |
| `--window 45m` | 987 story-min → 45 wall-min (1 wall-min ≈ 21.9 story-min) | 45 m of data, 180 scrapes at 15 s |
| `--window 90m` | 1 wall-min ≈ 11 story-min | 90 m of data, 360 scrapes — better resolution |

At `--window 45m` the shortest phases are thin: `mta-restart` (30 story-min)
covers ≈ 1 m 22 s of wall time ≈ **5 scrape points**. That is enough to see the
gap and the reset, not enough to see a trend — use `--window 90m` when the
restart is the lesson. This is the single documented limitation of compressed
mode.

---

## 3. Variant axes and presets

Axis values are enumerated in `DESIGN.md §6.2`. Presets:

| Preset | disclosure | mta_fault | queue_driver | recovery | operator_action | One-line pitch |
|---|---|---|---|---|---|---|
| **`leak-to-field`** (default) | `to_field` | `retry_on_550` | `newsletter_flood` | `restart_false_hope` | `db_delete_where` | The postmortem, unchanged |
| `bcc-flood` | `bcc_ok` | `retry_on_550` | `newsletter_flood` | `restart_false_hope` | `db_delete_where` | Same technical failure without the privacy incident |
| `spam-block-loop` | `bcc_ok` | `retry_on_550` | `reputation_only` | `restart_false_hope` | `feature_flag_disable` | No campaign at all: reputation alone, and the "fix" is done correctly |
| `bounce-storm` | `bcc_ok` | `bounce_after_5xx` | `newsletter_flood` | `restart_true` | `db_delete_where` | MTA behaves correctly; the mail server still drowns in 6 700 bounces |
| `clean-run` | `bcc_ok` | `none` | `newsletter_flood` | `restart_true` | `none` | Control group: the same week, nothing breaks |

`--set mta_fault=bounce_after_5xx --set recovery=restart_true` composes any
point in the space; `--randomize-variant` draws one deterministically from the
seed.

### 3.1 What each variant must produce

**Timings never change between variants** — only fault semantics. Any deviation
there is a bug, and the digest test catches it.

| Variant | Distinctive metric evidence | Distinctive log/trace evidence |
|---|---|---|
| `leak-to-field` | `newsletter.recipients=12400` on one trace; `smtp.delivery.attempts_total{code="550"}` reaches ~45 000 while `code="250"` grows slowly, so the 550 share of transactions becomes the majority; `result_total{outcome="deferred"}` counts ~6 700 messages; spool → 100 %; relay `accepted` flatlines and `rejected` takes over | campaign span carries `newsletter.mode=to_field`; IMAP `FETCH` p95 ×20; `SMTP submit` under `POST /checkout` turns `Error` with `452`; `security@` message log line at `cab-detection` |
| `bcc-flood` | identical queue/spool curves, **no** `newsletter.mode=to_field`, and 12 400 separate `to=<kunde.…>` lines instead of one `To:` header | no disclosure ticket; everything else identical to default |
| `spam-block-loop` | queue low but **never zero**, `attempts_total{code="550"}` climbing on a base of ~3 msg/min instead of a campaign burst; the spool crosses 100 % far more slowly (it takes days of trickle, not one campaign) | no campaign span at all; `feature_flag_disable` audit line instead of a `DELETE`; **shop stays up** (no 5xx cliff) |
| `bounce-storm` | `attempts_total{code="550"}` rises but `result_total{outcome="bounced"}` rises in a 1:1 ratio (one attempt per message, no retry ladder); **no `code="452"` at all** because the spool never fills; the deferred queue ends at **0** and the spool returns to baseline instead of staying pinned; a second wave of inbound DSNs spikes the queue again | `status=bounced (host … said: 550 5.7.1 …)`, then `postfix/bounce[…]: <id>: sender non-delivery notification: <dsn>` and `postfix/qmgr[…]: <dsn>: from=<>, size=…, nrcpt=1 (queue active)` — one DSN per bounced message; restart genuinely fixes it, `recovery` shows a clean return to baseline |
| `clean-run` | all baseline; campaign drains normally; no `550` series at all; spool never fills; no counter reset; **no `smtp.outcome="rejected"` series at all**; the queue does build a transient backlog (~2 000 messages, spool ~6 GiB of 20) and is back to zero within the hour, which is what a healthy batch looks like and what makes "stuck" measurable; one container restart count of zero everywhere | no incidents; useful as "what a working dashboard looks like" before the real run |

Two comparison exercises depend on this: bcc-flood vs default (same failure, no
leak) and bounce-storm vs default (correct MTA handling, different failure
mode). Keep both sets of data around — they are cheap.

---

## 4. Signal expectations per phase

Format: **metrics** / **traces** / **logs**. `▲` = rising, `▼` = falling,
`=` = steady.

| Phase | Metrics | Traces | Logs |
|---|---|---|---|
| `pre-deploy` | `http.server.request.duration` p95 ≈ 120 ms `=`; orders ≈ 1/min; queue ≈ 0 for `postfix.qmgr.messages` (whole queue) and `postfix.qmgr.queue_age_seconds`; spool 12 % `=`; `messaging.client.messages.sent{email.kind="order_confirmation",smtp.outcome="accepted"}` ≈ 1/min, no `rejected` series | browse → cart → checkout traces, all OK; ordinary mail as `POST /checkout` + `SMTP submit` traces through `mail-relay` | access logs, occasional `INFO`; `mail01` everyday traffic (`postfix/smtpd` accept, `postfix/local … status=sent`, `postfix/qmgr … size=4980 … queue active` for shop mail, `dovecot … Logged out`) — the baseline every later anomaly is compared with |
| `deploy` | new series appear: `newsletter.job.duration`, `newsletter.recipients`, `newsletter.campaign.pending`, `newsletter.message.header_recipients` (= 1 after the developer's test send); deploy counter +1 | `delivery` pipeline trace (`pipeline #1184` with `build image`, `push image`, `roll out` children, all OK); `newsletter test send` span with one `SMTP submit` child | pipeline trace `[job:build]`, `[job:push]`, `[job:deploy] … rolled out`, `job:cleanup artifacts expire_in=1 week, registry retention=30d`, then `Test send to self: OK (1 recipient in 4.2s)` |
| `campaign` | `newsletter.message.header_recipients` steps 1 → 12 400 in the `to_field` variant (stays at 1 when the recipients are in `Bcc`), which is the series a preventive rule fires on; `newsletter.campaign.pending` 12 400 → ~170 ▼ (the spool blocks the worker before the last recipients are handed over) while the terminal outcomes (`newsletter.recipients{outcome=delivered}` ≈5 600, `{outcome=blocked}` ≈6 600) ▲ and the four fates partition the campaign; queue rises until the spool caps it at ~6 600; spool 12 % → 100 % ▲; `smtp.delivery.attempts_total{code="250"}` follows deliveries | **one** `newsletter campaign` job span with `newsletter.recipients=12400` and `newsletter.mode`, and the sampled `SMTP submit` client spans under it — all `OK`; ~66 k sampled request traces from background traffic | one `queued as` line per recipient with `to=<kunde.…@domain>`, **one 421 KB `To:` header** in the default variant |
| `spam-loop` | `attempts_total{code="550"}` ▲ to ~45 000 by the end while `code="250"` stalls; `result_total{outcome="deferred"}` → ~6 600; `postfix.qmgr.messages` and `{queue="deferred"}` → ~6 600 and flat, `queue_age_seconds` ▲ without bound (an alert fires on the age, not the count); spool → 100 %; **`messaging.client.messages.sent{smtp.outcome="rejected"}` appears** once the spool is full and `accepted` flatlines | the retries inside `mail01` are untraced and the campaign job span closes once the worker is blocked; the shop's own submissions start turning `Error` with `smtp.status_code=452` | `550 5.7.1 SPAM filter has blocked this source IP`, then `status=deferred (host gmx.ch said: 550 …)`; `NOQUEUE: reject … 452 4.3.1 Insufficient system storage` and `mail-relay` `send order_confirmation … failed: 452 …`; no explanation, no trace ids |
| `gap-weekend` (idle) | no samples — **staleness gap**; last value still queryable | no spans | no logs from shop; a single `postfix` line at resume shows the damage |
| `imap-degradation` | `dovecot.imap.command.duration{command="FETCH"}` p95 180 ms → 4.2 s ▲; `imap.login.failures` ▲ while `imap.login.attempts` stays flat, so the failure *rate* rises; **`ticketing.tickets.created_total` starts ramping — this is when the humans notice**; `node_filesystem_avail_bytes` ↓ toward 0; `special mailbox new mail = 0` since Sat; relay `rejected` dominant while the shop still sells (`shop.orders.completed` ▲) | IMAP is **untraced** — no spans, only metrics + logs; `SMTP submit` under `POST /checkout` stays `Error` with `452` | `writing message: No space left on device`, `New ticket #… created: E-Mail-Client reagiert nicht`, `Postfach empfängt seit Samstag keine neuen Mails` (a trickle of tickets, not a flood) |
| `gap-monday` (idle) | gap | — | — |
| `cab-detection` | error-budget burn ▲; queue still full; spool 100 % | none related to mail | `Mail von externer Adresse an security@: Newsletter-Verteiler offengelegt`, CAB protocol line, incident declared |
| `mta-restart` | `dovecot.imap.command.duration` p95 back to baseline for ~20 story-minutes, `node_filesystem_avail_bytes` briefly above 0 (the queue is rewritten, so the filesystem has room again), then everything re-blocks; **`messages_deferred` never drops** — the messages were never gone | none | `restart requested by operator`, `queue re-read, 8 deferred messages active`, then accept and `status=sent` lines again for twenty minutes, then the `452`/`550` lines return |
| `db-command` | **`db.client.rows_affected_total{db.operation.name="DELETE"}` +12 400 rows in one step** (ordinary deletes stay at a row or two, so a threshold pages on this and nothing else); `db.locks.waiting` spikes and clears within the minute; `http.server.request.count{status=500}` 0 → 100 % ▲ in <1 m; `shop.orders.completed` → 0; `db.client.connections.usage{state="used"}` → max | first failing traces: `shop-web` 500 with a `shop-api` child in `error`; thereafter **every** request traces, all of them failing — the database still answers, it just answers with errors, which is a better lesson than a process that vanishes | developer command line (audit log), the `AccessExclusiveLock` the statement waits on, `FATAL: terminating connection due to administrator command`, panic stack traces, `502` at the edge |
| `outage-unnoticed` | 100 % 5xx `=`; orders 0; `ticketing.tickets.created_total` flat (nobody has noticed) | all failing | access logs 500s, repeated panics, **no business logs**; `postgres` reports the aftermath itself — the cancelled slow query with `duration: 30012.418 ms`, `96 clients waiting for a backend slot`, `could not receive data from client: Connection reset by peer` |
| `outage-noticed` | ticket rate ▲ sharply; burn rate alarm fires; `delivery` job failures ▲ | `pipeline #1189` trace: `rebuild from tag` child fails, root `Error` | `New ticket #… created: Onlineshop nicht erreichbar`, on-call page, `[job:rebuild] … fatal: ambiguous argument 'v1.3.9'` + `ERROR: job failed: exit status 128` |
| `artifact-rescue` | deploy attempts 0 successes; `delivery.build.failures` ▲ | `pipeline #1190` trace: `pull old image` child fails with `MANIFEST_UNKNOWN`, root `Error` | `[job:rollback] … MANIFEST_UNKNOWN: manifest unknown`, `ERROR: job failed: exit status 1` |
| `restore` | 5xx → 0 in one step at the restore point; queue empty; spool ~12 % | healthy traces resume with a new `service.version` | `Restore from backup 2024-11-29 (Friday) started/finished`, `Stundenbericht: 0 Bestellungen, 0.00 CHF Umsatz`, then `order-sync: local_seq=… erp_seq=… divergence=…` (WARN) |
| `recovery-tail` | orders resume but `shop.orders.completed` shows a **counter reset**; revenue gap | healthy | `order-sync … divergence` shrinks only by new orders, `Stundenbericht` returns to ~66 orders/hour, postmortem meeting invite |

Counter resets, staleness gaps, missing traces for a working component, and
uncorrelated logs are all intentional. They are the reason this is not just a
"make a dashboard go red" toy.

---

## 5. Student checklist (what a good investigation finds)

Hand out without the answers (`docs/exercises.md`); the facilitator version with
timestamps, trace IDs and queries is `docs/answers.md`.

1. **When did the mail server start failing, and what was the first signal?**
   (Answer shape: `spam-loop`, first `550`, not the Monday helpdesk tickets.)
2. **Why did local delivery stop while the outbound queue was the problem?**
   (Shared spool, not separate queues.)
3. **Which domains rejected the mail, with which code, and what did the MTA do
   with a permanent 5xx?** (`retry_on_550` ⇒ semantics violation: permanent
   errors must remove the message.)
4. **Was the Wednesday restart a fix?** (No: series gap + queue reset + refill.)
5. **What caused the shop outage, and how long was it undetected?** (Destructive
   `DELETE`; ~60 min with zero tickets.)
6. **Can you correlate a shop error to the failing database statement?** (Trace
   `pq: terminating connection due to administrator command` → but no link to the
   audit log: correlation gap. `db_client_query_errors_total{error_type="syntax"}`
   stays at 0, which is how a wrong "bad migration" theory is ruled out.)
7. **What data was lost and how do you prove it from telemetry?**
   (Counter reset + orders gap Fri 19:40 → Wed 12:17.)
8. **Was customer data exposed, when, and how do you know?** (Only in
   `leak-to-field`/`to_field`: header size, `newsletter.mode`, disclosure mail.)
9. **Which alerts would have shortened this by hours?** (Queue age, permanent-
   error ratio, `5xx` rate, disk usage — all derivable from emitted series.)
10. **Which signals were useless and why?** (Uncorrelated MTA logs, no IMAP
    traces, vendor-style metric names.)
11. **The shop kept selling — did the customers hear about it?** (No: relay
    `outcome="rejected"` climbs, spans carry `452 4.3.1 Insufficient system
    storage`; a transient reply, so the MTA is right and the spool is the cause.)

---

## 6. Deliberate traps (facilitator notes)

| Trap | Where | Intended friction |
|---|---|---|
| Two metric vocabularies | `postfix.*`/`dovecot.*` vs `http.server.*` | no single query answers "is mail healthy" |
| Untraced mailbox delivery | entire `mail01` | you cannot trace a mailbox; you must infer from metrics + logs |
| Correlated-looking but unrelated 500s | `db-command` → panic | the *cause* is in an audit log, not in a span |
| A green trace for a broken system | `newsletter campaign` + `SMTP submit` spans | every campaign submission is `OK` (the MTA said `250`); only logs and metrics tell the truth |
| A healthy business metric next to a failing side effect | `shop.orders.completed` vs `messaging.client.messages.sent{smtp.outcome="rejected"}` | the shop sells, the confirmations never leave; every shop-only dashboard stays green |
| Silent restart | `mta-restart` | `increase()` over the gap looks like recovery, `rate()` hides it |
| Idle gaps | all `idle` phases | naive `avg_over_time` over the whole window is misleading |
| One trace for 12 400 sends | `campaign` | trace volume ≠ user impact |
| Bounce backscatter | `bounce-storm` | fixing the MTA creates a *new* inbound flood |
