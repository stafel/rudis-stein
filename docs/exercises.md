# Exercises — the newsletter incident

You are the on-call engineer for Rüdis Auto AG. The shop is `shop-web` /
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

## 10. Which signals were actively unhelpful?

Find at least two places where the telemetry made your life harder rather than
easier, and say what you would change upstream.

## 11. The shop kept selling — did the customers hear about it?

`mail-relay` is the shop's own SMTP client, and it is not only used for the
newsletter. Describe its normal traffic, then decide whether it stayed healthy.
If order confirmations failed, when did that start, what did the mail server
answer, and why is that answer *not* a bug in the MTA? Which of your dashboards
would have shown it?

---

## Stretch

- **A.** The campaign was one message of 3.1 MB to 12 400 recipients. Compute how
  much payload the mail host had to move, and how long that takes at the queue
  rate you observed. Does the storage numbers fit?
- **B.** Write the alert that fires on *queue age* rather than queue size, and
  argue why it is better. (Hint: you cannot, directly — say what is missing.)
- **C.** Compare your variant's dashboard with a group that has a different one.
  Which single metric distinguishes them fastest?
- **D.** Re-run with `--window 90m` (or ask your facilitator to). Which of your
  findings change? Why would an investigator prefer the longer window?
