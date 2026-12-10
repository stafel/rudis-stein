# Answer key — default variant `leak-to-field`

This file is shown to the **judge only**, never to the investigator. It is the
facilitator's ground truth, condensed from `docs/answers.md` and `SCENARIO.md`.

## The story the data is supposed to tell

1. Friday evening: `newsletter-worker v1.4.0` is deployed and the developer
   test-sends one message to himself. It works.
2. Saturday 09:00: campaign `NL-2024-11` goes to 12 400 verified customers as a
   single 3.1 MB message, with every address in the `To:` header (default
   variant), so the recipient list is disclosed.
3. 6 700 of those recipients are at `gmx.ch` and `bluewin.ch`, which answer
   `550 5.7.1 SPAM filter has blocked this source IP`.
4. The MTA retries a permanent 5xx instead of removing the message. The spool
   fills with ~20 GiB of pinned 3.1 MB messages, hits 100 %, and then even local
   delivery fails with `No space left on device`.
5. Saturday → Monday: the shared mailboxes (`security@`, `newsletter@`, `jobs@`,
   `hrdienst@`) receive nothing. Nobody notices until Monday morning, when IMAP
   is slow and the helpdesk gets tickets.
6. Wednesday: an external customer reports the address disclosure to
   `security@`. The CAB declares a privacy incident.
7. Wednesday 07:45: `mail01` is restarted. It looks better for about four
   story-minutes (the queue is rewritten, the filesystem has room), then
   everything re-blocks. The deferred counter never drops.
8. Wednesday 08:15: a developer runs a destructive `DELETE` on production
   instead of disabling the feature. `shop-api` panics, the shop returns 5xx for
   everything, and **no ticket arrives for about 60 story-minutes**.
9. Wednesday: rebuilding or rolling back the old artifact is impossible (no
   history, `MANIFEST_UNKNOWN`), so the Friday backup is restored.
10. Restore: the shop returns, but the order counter resets to its Friday value.
    Orders from Friday evening to Wednesday are lost.

## What must be visible in telemetry

| Signal | Expected |
|---|---|
| `smtp.delivery.attempts_total{code="550"}` | climbs to tens of thousands, growing monotonically |
| `smtp.delivery.attempts_total{code="250"}` | grows slowly by comparison |
| `smtp.delivery.result_total{outcome="deferred"}` | ~6 600 messages |
| `postfix.qmgr.messages{queue="deferred"}` | ~6 600 and never drains, including across the restart; the rest of the 6 700 refused recipients never fit in the spool, and the worker stays blocked |
| `newsletter.campaign.pending` | falls from 12 400 and stays above zero: a full spool blocks the worker |
| `newsletter.message.submit.duration` | p50 of one SMTP submission for a 3.1 MB message; the batch duration is `newsletter.job.duration` |
| `postfix.qmgr.spool_used_bytes` | reaches 20 GiB and stays pinned; brief dip after the restart |
| `node_filesystem_avail_bytes{mountpoint="/var/spool/postfix"}` | approaches zero |
| `dovecot.imap.command.duration{command="FETCH"}` | p95 rises ~20x on Monday |
| `messaging.client.messages.sent{smtp.outcome="rejected"}` | appears once the spool is full; accepted flatlines |
| `shop.orders.completed` | flat during the outage, one reset at the restore |
| `http.server.request.count{http_response_status_code="500"}` | 0 → 100 % in under a minute |
| campaign trace | one span, `newsletter.recipients=12400`, `newsletter.mode=to_field`, status OK |
| `SMTP submit` spans | status OK for campaign submissions (the MTA answered 250), status Error with `smtp.status_code=452` for ordinary mail after the spool fills |
| `mail01`, `ticketing` | no spans at all — deliberate |
| MTA logs | terse Postfix style, **no trace id** |
| `security@` | receives the disclosure report during `cab-detection` |

## Intentional gaps (not defects)

- The MTA emits no spans: Postfix/Dovecot have no OTel instrumentation, and the
  correlation gap is the lesson.
- The helpdesk product emits no spans: it is bought, not built.
- `smtp.delivery.attempts_total{code="452"}` does not exist: 452 is a local
  reject, not a remote reply code. Only 250/450/550 label that counter.
- A reply code or outcome that never occurred has no series, as with any real
  counter.
- Idle phases produce no samples: the gap is real collapsed time.
- One trace for 12 400 messages: trace volume is not user impact.
- Data is backdated/compressed: relative order and shape are meaningful, absolute
  durations are scaled.

## Numbers

- Subscribers 12 400; blocked recipients 6 700 of which ~6 600 fit in the spool;
  message 3 250 586 bytes.
- Spool 20 GiB (21 474 836 480 bytes).
- Active story 987 minutes (16 h 27 m); total story 7 037 minutes.
- Detection gap for the shop: ~60 story-minutes.
- Restart relief: ~20 story-minutes (long enough to be sampled at the default
  window; at four minutes it fell between two scrapes and the lesson was
  invisible).
- Expected retry factor `attempts / messages`: roughly 5–8.
