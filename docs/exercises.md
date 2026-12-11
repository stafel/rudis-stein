# Exercises — the newsletter incident

You are the on-call engineer for Rudis Autoteile. The shop is `shop-web` /
`shop-api`, the mail server is `mail01`, and the only thing you have is
telemetry. Nobody will give you a timeline: build it from the data.

All data is synthetic (`shop_sim.synthetic=true` on every resource). Your
fault variant was assigned by the facilitator; the story timings are the same in
every variant, the *faults* are not. Say which variant you were given.

Work in Grafana Explore with the Prometheus, Loki and Tempo data sources that are
already wired up. Write down every answer with the query you used — a finding
without a query is an opinion.

Tip: the shop speaks OTel semantic conventions (`http.server.request.duration`),
the mail server speaks Postfix/Dovecot names (`postfix.qmgr.spool_used_bytes`).
Prometheus rewrites both: dots become underscores, the unit becomes a suffix
(`…_duration` + `s` → `…_duration_seconds`), histograms grow `_bucket`, `_count`
and `_sum`, and counters grow `_total`
(`http.server.request.count` → `http_server_request_count_total`).

---

## 1. When did mail delivery start failing?

Establish the first failing moment. Separate "the campaign started" from "the
first rejection arrived". Which signal was first: logs, metrics, or a ticket?

## 2. Why did the shared mailboxes stop receiving mail, when the problem was outbound?

The special-topic mailboxes (`security@`, `newsletter@`, `jobs@`, `hrdienst@`)
got no new mail for days. The outbound queue was the thing that was full. Explain
the mechanism and prove it with two metrics and one log line.

## 3. What did the receiving side say, and what did the mail server do with it?

Name the reply code and the two remote domains involved — the metric tells you
*how many* rejections there were, the log tells you *which* domains and *why*.
Then decide: was the mail server's reaction to that reply correct? Quantify the
consequence, and compare the number of attempts with the number of messages.

## 4. Was the Wednesday morning restart a fix?

You have a restart somewhere in the data. Say what changed, what did not change,
and how long the improvement lasted. What does the queue look like afterwards?

## 5. What took the shop down, and how long did it go unnoticed?

Find the exact statement that broke production. Then measure the gap between
"the shop stopped answering" and "the helpdesk started receiving tickets".
This gap is the most expensive number in the incident — explain why.

## 6. Can you go from a failing request to the cause?

Take one failing `GET /` and follow it. Where does the trail stop working, and
what would you have needed to continue?

## 7. What data was lost, and how do you prove it?

Compare the order counter before and after the recovery. Two things happened
that a naive `rate()` query will hide — find both.

## 8. Was customer data exposed?

Only answer this if your variant shows it. Which evidence would you hand to a
data protection officer: a metric, a trace attribute, or a log line? Was the
disclosure the same thing as the outage?

## 9. Which three alerts would have turned a six-hour outage into a twenty-minute one?

For each alert: the exact expression, the threshold you would pick, and the
noise level you measured on the healthy parts of the story.

## 9b. Was the cluster the problem?

The shop runs as single-replica deployments in namespace `shop`. Using
`container_cpu_usage`, `kube_pod_container_status_restarts_total` and
`kube_deployment_status_replicas_ready`, decide whether the shop's own pods were
healthy during the outage. Two of the three pods in the causal chain behave in
opposite directions — which ones, and what does that tell you about where the fix
belongs? A restart count of zero is an answer, not a missing signal: say why.

## 9c. Four ways to get mail monitoring wrong

Each of these is a *plausible* move that the data can refute. For every one:
make the move, show what the data did, and name the series that proves you
wrong.

1. **Alert on queue depth without queue age.** Write the depth alert. Then find
   the healthy week it fires in, and the incident window where depth alone
   cannot tell you whether the queue is moving or stuck.
2. **Combine every provider into one rejection rate.** Compute the single rate,
   then split it. Which provider is refusing you, and are all of them refusing
   you for the same reason? What does the merged rate hide about *when* the
   failures started?
3. **Treat every 4xx as reputation damage.** There is at least one 4xx in the
   data that has nothing to do with your reputation. Find its DSN class, the
   host that sent it, and what it means. Then check the `provider.class` split:
   does the greylisting provider's permanent-failure share match the hard
   blocker's?
4. **Change a delivery setting before naming the affected stream.** Before you
   touch anything, work out *who* is actually hurt: the campaign, the shop's
   order confirmations, password resets, local delivery, or inbound mail. Then
   show why a queue-wide change (a shorter `maximal_queue_lifetime`, say) would
   have hit the stream you did not mean to touch.

## 10. Which signals were actively unhelpful?

Find at least two places where the telemetry made your life harder rather than
easier, and say what you would change upstream.

## 11. The shop kept selling — did the customers hear about it?

`mail-relay` is the shop's own SMTP client, and it is not only used for the
newsletter. Describe its normal traffic, then decide whether it stayed healthy.
If order confirmations failed, when did that start, what did the mail server
answer, and why is that answer *not* a bug in the MTA? Which of your dashboards
would have shown it?

## 12. Define the SLOs, and the page that would have caught this

This is the deliverable of the whole exercise: not a diagnosis, but the
instrumentation and the alerting that would have made the diagnosis unnecessary.

**A. The SLIs.** For each of the three user journeys, name the indicator, the
metric pair it is computed from, and the healthy value you measured earlier in
the story:

| Journey | Indicator | You need |
|---|---|---|
| Browsing and checkout | availability | a success ratio over the request counter |
| Order confirmations | deliverability | accepted vs attempted SMTP transactions |
| Shared mailboxes | mail delivery | something that says a message reached a mailbox |

**B. The SLOs.** Pick a target for each and justify the number against the data:
what share of requests failed in the *healthy* hour, and what share during the
outage? A target that the healthy shop already misses is not a target.

**C. The burn rate.** `slo.error_budget.remaining` and `slo.burn_rate` are already
exported for shop availability. Check them against the data: what is the budget
before the outage, what is it after, and at what point would a multi-window
burn-rate rule have paged you? Then do the same by hand for one of the other two
journeys.

**D. The alerts.** Create them in Grafana (Alerting → Alert rules → New alert
rule), on the Prometheus data source. Write at least four, and for each one give
the expression, the threshold, the `for:` duration, and the noise level you
measured on the healthy part of the story:

1. one on the mail queue that would have fired on **Saturday**, days before a
   human noticed;
2. one on the shop's availability that fires within minutes of the outage;
3. one on the availability *budget* rather than on an instant error rate;
4. **one preventive alert** that fires on the *action* that killed the shop,
   before the shop is down. Name the metric you used and explain why ordinary
   traffic does not trip it.

**E. The ones that do not work.** Two obvious alert ideas do not survive this
data: an inode alert, and a burn-rate alert on a journey that has no request
counter. Say which, and what you would need upstream.

**F. Prove it fires.** Grafana alert rules evaluate at "now". The capture is a
finished replay, so a rule will only fire while data is still arriving. Two ways
to prove one works:

- pin the time picker to the incident window and run the rule's expression in
  **Explore**; it has to show the transition from healthy to firing;
- or run the simulator live (`make run`, optionally `--phase` to start near the
  incident) and watch the rule go from `Normal` to `Firing`.

Say which method you used, and why a rule that only fires in Explore is a weaker
claim.

---

## Stretch

- **A.** The campaign was 12 400 submissions of 3.1 MB each, and in the default
  variant every one of them carried the same 12 400-address `To:` header. Compute
  how much payload the mail host had to move, and how long that takes at the queue
  rate you observed. Do the storage numbers fit? (Careful: the header is per
  submission, so the disclosure multiplies the wire cost as well as the privacy
  cost.)
- **B.** Write the alert that fires on *queue age* rather than queue size, and
  argue why it is better. Then find the moment the age jumps by days in a single
  step and explain why it is not a defect in the metric. (Hint: look at the
  phases between Saturday and Monday.)
- **C.** Compare your variant's dashboard with a group that has a different one.
  Which single metric distinguishes them fastest?
- **D.** Re-run with `--window 90m` (or ask your facilitator to). Which of your
  findings change? Why would an investigator prefer the longer window?
