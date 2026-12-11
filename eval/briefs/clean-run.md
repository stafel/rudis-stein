# Incident brief — Rudis Autoteile (control week)

You are the on-call Site Reliability Engineer for Rudis Autoteile. This is a
**normal week**: no page, no report, nothing anybody has complained about. The
week includes the regular Friday-evening newsletter deploy with a developer's
test send, a scheduled Saturday campaign, an MTA restart during a maintenance
window and the usual burn-rate review.

This brief exists to test the dataset, not the responder. There may be nothing
to find, and "nothing was broken" is a valid, good answer.

## What you have

The shop is `shop-web` / `shop-api` behind a load balancer, backed by
PostgreSQL, with `catalog`, `cart`, `checkout` and `customer-account` (the
account area: web sign-in and password reset) as separate services. Mail is a
self-hosted Postfix/Dovecot server, `mail01`. Outgoing application mail goes
through `mail-relay`, the shop's own SMTP client. CI/CD is `delivery`. The
helpdesk product is `ticketing`.

Telemetry only: metrics, logs and traces, through the provided tools. You cannot
log in to anything, read the source, or ask a colleague.

The dataset is a **compressed replay** of the week: active system time is
compressed into about forty-five wall-clock minutes and quiet periods are
collapsed. Relative order and shape are meaningful; absolute durations are
scaled. Do not report the compression itself as a defect.

## Your mission

1. **Say what the week contained.** The events worth knowing about, in order,
   with the signal that shows each one. If nothing broke, say so and prove it.
2. **Check the story against the data.** A real incident dataset is only useful
   if the week it describes is internally consistent: counters that add up,
   gauges that follow their subject, logs that agree with metrics, traces that
   nest.
3. **Review the telemetry itself.** This is the more important half of your job.
   We are using this capture as a teaching baseline, so we need to know where the
   signals are wrong, missing, unrealistic, internally contradictory or
   misleading — **and where they are fine**. Be specific and cite the query for
   every claim. A report that invents a defect is worse than one that reports
   none: an alert tuned on a signal that does not mean what it says is how the
   next incident gets missed.
4. **Judge the response.** Was the deploy, the campaign and the restart handled
   the way you would want? Is there anything the data says the team should have
   noticed?

Do not assume the week contained an incident. Several plausible-looking
anomalies are ordinary traffic.
