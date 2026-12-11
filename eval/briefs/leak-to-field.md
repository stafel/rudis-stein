# Incident brief — Rudis Autoteile

You are the on-call Site Reliability Engineer for Rudis Autoteile. It is Wednesday
morning and the following has been reported to you. This is everything you know
before you look at any telemetry.

## What people say

- **Mail.** Since **Saturday** the shared mailboxes (`security@`, `newsletter@`,
  `jobs@`, `hrdienst@`) have received no new mail. Staff only noticed on
  **Monday morning**, when mail clients became slow and some logins failed.
  Helpdesk tickets about mail have been trickling in since then.
- **Privacy.** This morning an external customer wrote to `security@` claiming
  that a newsletter sent by the shop exposed the email addresses of all
  recipients. Nobody inside the company reported this before.
- **Shop.** Also this morning the online shop stopped working: customers see
  an error page and cannot complete an order. Nobody has described it more
  precisely than "it's broken", and the first helpdesk tickets about the shop
  arrived roughly an hour after it broke.
- **Release engineering.** An attempt to redeploy the previous release failed.
  The team is discussing a restore from backup.

## What you have

The shop is `shop-web` / `shop-api` behind a load balancer, backed by
PostgreSQL, with `catalog`, `cart`, `checkout` and `customer-account` (the
account area: web sign-in and password reset) as separate services. Mail is a
self-hosted Postfix/Dovecot server, `mail01`. Outgoing application mail goes
through `mail-relay`, the shop's own SMTP client. CI/CD is `delivery`. The
helpdesk product is `ticketing`.

Telemetry only: metrics, logs and traces, through the provided tools. You cannot
log in to anything, read the source, or ask a colleague.

The dataset is a **compressed replay** of the incident week: active system time
is compressed into about forty-five wall-clock minutes and quiet periods are
collapsed. Relative order and shape are meaningful; absolute durations are
scaled. Do not report the compression itself as a defect.

## Your mission

1. **Build the timeline from the data.** When did each failure actually begin?
   Separate "the machine knew" from "a human noticed", and quantify the gap.
2. **Find the root causes.** For each one, name the mechanism and the evidence.
   If a symptom is a consequence of something else, say what it is a consequence
   of.
3. **Assess the impact.** Which users, which data, which business processes, and
   for how long. If data was lost, prove it.
4. **Judge the response.** Which remediation attempts helped, which did not, and
   how could you tell from telemetry alone?
5. **Say what would have caught it earlier.** Concrete alerts or signals, with
   the threshold you would pick and the baseline noise you measured.
6. **Review the telemetry itself.** This is the second half of your job. We are
   using this incident as a teaching dataset and we need to know where the
   signals are wrong, missing, unrealistic, internally contradictory or
   misleading. Be specific and cite the query for every claim.
