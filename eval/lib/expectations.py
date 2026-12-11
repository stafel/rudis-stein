"""What the documentation promises, and what the scenario says should happen.

These expectations are transcribed from ``SCENARIO.md``, ``DESIGN.md`` and
``docs/answers.md`` for the default variant ``leak-to-field``. They are the
oracle's source of truth, which is why they live in their own module: when the
simulator changes, this file is what has to be updated deliberately, and a
mismatch between this file and the emitted data is a finding rather than a test
failure someone can quietly delete.

Tests in ``eval/tests`` check that this list stays in step with the Go model
(``internal/model/metrics.go``), so a renamed metric cannot silently drop out of
the contract.
"""

from __future__ import annotations

SERVICES = [
    "shop-web", "shop-api", "catalog", "cart", "checkout", "customer-account",
    "newsletter-worker", "mail-relay", "mail01", "postgres", "delivery",
    "ticketing", "kube-state-metrics",
]

# Services that must never emit spans: Postfix/Dovecot have no OTel
# instrumentation, and the helpdesk is a bought product. This asymmetry is the
# lesson, not an omission.
UNTRACED_SERVICES = ["mail01", "ticketing", "kube-state-metrics"]

# Metric families the documentation names. ``documents`` is where a claim comes
# from, so a failure can point the author at the sentence that is now wrong.
DOCUMENTED_METRICS = {
    "http.server.request.duration": "DESIGN §7",
    "http.server.request.count": "DESIGN §7",
    "http.client.request.duration": "DESIGN §7",
    "db.client.query.duration": "DESIGN §7",
    "db.client.connections.usage": "SCENARIO §4",
    "db.client.connections.max": "DESIGN §7 (the denominator of the pool SLI)",
    "db.client.connections.waiting": "DESIGN §7 (leading indicator of pool saturation)",
    "db.client.rows_affected_total": "DESIGN §7 (the destructive-statement signal)",
    "db.client.query.errors_total": "DESIGN §7",
    "shop.orders.completed": "SCENARIO §4",
    "shop.revenue.total": "docs/answers §7",
    "shop.cart.abandoned": "DESIGN §7",
    "newsletter.recipients": "SCENARIO §4",
    "newsletter.message.header_recipients": "docs/answers §3 (the preventive alert: a rule cannot select a span attribute)",
    "newsletter.campaign.pending": "DESIGN §7 (a gauge: it falls to zero when a campaign ends)",
    "newsletter.job.duration": "SCENARIO §4 (deploy phase) promises it",
    "delivery.build.failures": "SCENARIO §4 (artifact-rescue) promises it",
    "delivery.pipeline.duration": "DESIGN §7",
    "slo.error_budget.remaining": "SCENARIO §4 (outage-noticed: the burn-rate alarm fires)",
    "slo.burn_rate": "SCENARIO §4 (burn rate alarm fires); the rate itself",
    "http.server.active_requests": "DESIGN §7 (saturation; latency alone cannot separate queueing from waiting)",
    "newsletter.message.submit.duration": "DESIGN §7 (per-recipient submission latency)",
    "messaging.client.messages.sent": "DESIGN §7",
    "ticketing.tickets.created_total": "DESIGN §7 (the human-detection signal)",
    "messaging.client.send.duration": "DESIGN §7",
    "postfix.qmgr.messages": "DESIGN §7 (by queue name; sum them for the headline)",
    "postfix.qmgr.queue_bytes": "DESIGN §7",
    "postfix.qmgr.spool_used_bytes": "SCENARIO §4, docs/contract §3",
    "postfix.qmgr.spool_max_bytes": "docs/contract §3 (the denominator of the fullness ratio)",
    "postfix.qmgr.queue_age_seconds": "docs/answers stretch B; SCENARIO §4 alerting",
    "smtp.delivery.attempts_total": "DESIGN §7.2",
    "smtp.delivery.result_total": "DESIGN §7.2",
    "smtp.delivery.provider_attempts_total": "DESIGN §7.2 (the denominator per provider class)",
    "smtp.delivery.provider_permfail_total": "DESIGN §7.2 (reputation rejections, 550)",
    "smtp.delivery.provider_tempfail_total": "DESIGN §7.2 (4xx that are not reputation)",
    "dovecot.imap.command.duration": "DESIGN §7",
    "dovecot.imap.login.attempts": "DESIGN §7 (the denominator failures are a rate of)",
    "dovecot.imap.login.failures": "DESIGN §7",
    "postfix.smtpd.messages_received_total": "DESIGN §7 (the headline symptom, measurable)",
    "postfix.local.status_total": "DESIGN §7 (the headline symptom, and the delivery SLI)",
    "node_filesystem_avail_bytes": "DESIGN §7",
    "node_filesystem_free_bytes": "DESIGN §7 (unallocated, root reserve included)",
    "node_filesystem_size_bytes": "DESIGN §7 (the denominator of the fullness ratio)",
    "node_filesystem_files": "DESIGN §7 (inodes, so an inode exhaustion can be ruled out)",
    "node_filesystem_files_free": "DESIGN §7 (inodes free; barely moves while the spool fills)",
    "node_cpu_seconds_total": "DESIGN §7",
    "node_cpu_utilization_ratio": "DESIGN §7 (the compression-independent reading of the same seconds)",
    "process_open_fds": "DESIGN §7 (the exporter's own table, which is all node_exporter can read)",
    "process_max_fds": "DESIGN §7 (node_exporter's own limit, not Postfix's)",
    "postfix.process.open_fds": "DESIGN §7 (per-daemon descriptor pressure, the exhaustion someone can act on)",
    "postfix.process.max_fds": "DESIGN §7 (the limit qmgr is read against)",
    "postfix.process.uptime_seconds": "DESIGN §7 (a restart visible without a log grep)",
    "customer.account.login.attempts": "DESIGN §7 (the denominator the failure rate is read against)",
    "customer.account.login.failures": "DESIGN §7 (the customer-side face of a mail outage)",
    "customer.account.password_reset.requested": "DESIGN §7 (each one is a message the relay must deliver)",
    "container.cpu.usage": "DESIGN §7 (the pod layer; a blocked worker and a busy worker look different)",
    "container.memory.working_set": "DESIGN §7 (resident memory per pod)",
    "kube.pod.start_time": "DESIGN §7 (a release is a new pod, and it says so)",
    "kube.pod.container.status.restarts_total": "DESIGN §7 (zero here: the outage was never a crash loop)",
    "kube.deployment.status.replicas_ready": "DESIGN §7 (one replica per deployment)",
}

# Families the documentation promises that the emitter does not produce. Kept as
# a separate list so the oracle reports "documented but absent" instead of simply
# not checking. Emptying this list is a fix; deleting it is a regression.
# Red herrings: emitted only with --nasty redherrings, and deliberately absent
# from the documented contract. The oracle must not demand them, and a capture
# that lacks them is correct rather than incomplete.
OPT_IN_METRICS = {
    "db.locks.waiting": "correlates with the DELETE, clears in seconds",
    "db.locks.waited_total": "same, cumulative",
    "node_load1": "tracks the spool, recovers at the restart",
    "node_memory_available_bytes": "page cache growth, no OOM",
    "node_network_receive_bytes_total": "a consequence of the mail stopping",
    "shop.cache.hit_ratio": "falls with 5xx because errors miss the cache",
}

DOCUMENTED_WITHOUT_EMITTER = {
}

DOCUMENTED_SPANS = {
    "newsletter campaign": "DESIGN §7",
    "newsletter test send": "DESIGN §7",
    "SMTP submit": "DESIGN §7",
    "pipeline #1184": "SCENARIO §4 deploy",
    "pipeline #1189": "SCENARIO §4 outage-noticed",
    "pipeline #1190": "SCENARIO §4 artifact-rescue",
    "POST /checkout": "SCENARIO §4 pre-deploy",
    "POST /api/v1/support": "SCENARIO §4",
    "send password reset": "DESIGN §7",
}

# Log statements that only exist in one fault mode. `bounce_after_5xx` is the
# variant that honours a permanent rejection, so it is the only one that produces
# a DSN. The oracle skips these unless the capture declares the matching axis.
VARIANT_LOG_MARKERS = {
    "mta_fault=bounce_after_5xx": {
        "sender non-delivery notification": "SCENARIO §3.1 bounce-storm path",
        "from=<>": "SCENARIO §3.1 bounce-storm path",
        "status=bounced": "SCENARIO §3.1 bounce-storm path",
    },
}

# Log statements the answer key tells the facilitator to query. A missing one
# means the exercise is unanswerable.
DOCUMENTED_LOG_MARKERS = {
    "queued as": "docs/answers §1",
    "status=sent": "SCENARIO §4 pre-deploy",
    "status=deferred": "SCENARIO §4 spam-loop",
    "550 5.7.1 SPAM filter has blocked this source IP": "docs/answers §3",
    "452 4.3.1 Insufficient system storage": "docs/answers §11",
    "No space left on device": "docs/answers §2",
    "NOQUEUE: reject": "SCENARIO §4 spam-loop",
    "restart requested by operator": "docs/answers §4",
    "AUDIT statement executed by developer": "docs/answers §5",
    "FATAL: termina": "docs/answers §5",
    "Onlineshop nicht erreichbar": "docs/answers §5",
    "MANIFEST_UNKNOWN": "docs/answers note",
    "Restore from backup": "docs/answers §7",
    "Newsletter-Verteiler offengelegt": "docs/answers §8 (the disclosure report)",
    "CAB: Datenschutzvorfall bestätigt": "docs/answers §8 (the CAB declares the incident)",
    "order-sync": "docs/answers §7",
    "Stundenbericht": "docs/answers §7",
    "still waiting for AccessExclusiveLock": "docs/answers §5 (the DELETE's lock, so the outage has a mechanism)",
    "duration: ": "docs/answers §5 (postgres statement timing at the outage onset)",
}

# Log statements that only exist while the matching fault is active. The oracle
# drops them when the capture declares the healthy value of the axis, so the
# control variant can be put through the same checks - which is what makes the
# cross-variant false-positive test possible.
# The disclosure report and the CAB meeting only exist when the campaign really
# leaked the recipients. Emitting them in a Bcc variant is KI-30's shape: a
# control week that contains a confirmed data-protection incident.
VARIANT_ABSENT_LOG_MARKERS = {
    "recipient_disclosure=bcc_ok": [
        "Newsletter-Verteiler offengelegt",
        "CAB: Datenschutzvorfall bestätigt",
    ],
    # A bounce variant honours the 550, so the message leaves the queue and the
    # spool never fills: no 452, no ENOSPC, no rejection at RCPT, and local
    # delivery never defers. The asymmetry *is* the variant.
    "mta_fault=bounce_after_5xx": [
        "status=deferred",
        "452 4.3.1 Insufficient system storage",
        "No space left on device",
        "NOQUEUE: reject",
    ],
    "mta_fault=none": [
        "550 5.7.1 SPAM filter has blocked this source IP",
        "status=deferred",
        "452 4.3.1 Insufficient system storage",
        "No space left on device",
        "NOQUEUE: reject",
    ],
    # Both "no operator action" and "the correct one" mean the destructive
    # statement never happened, so nothing downstream of it can be demanded.
    # Written once and assigned to both keys below: two hand-maintained copies of
    # this list had already started to drift.
    "operator_action=none": [
        "AUDIT statement executed by developer",
        "FATAL: termina",
        "Onlineshop nicht erreichbar",
        "Restore from backup",
        "still waiting for AccessExclusiveLock",
        "duration: ",
        "MANIFEST_UNKNOWN",
    ],
}

# The same idea for the other two inventories: a signal that only exists because
# something broke. The control variant has no failed pipeline, so demanding the
# deploy-failure counter or the failed-rollback trace there would report the
# absence of an incident as missing data.
# A `feature_flag_disable` remediation is the *correct* one: the campaign is
# switched off, so there is no destructive statement, no failed rebuild, no
# rollback and no restore. Demanding those signals there reports a well-handled
# week as missing data.
_CLEAN_OPERATOR_ACTIONS = ("none", "feature_flag_disable")

VARIANT_ABSENT_LOG_MARKERS.update({
    f"operator_action={action}": VARIANT_ABSENT_LOG_MARKERS["operator_action=none"]
    for action in _CLEAN_OPERATOR_ACTIONS if action != "none"
})

VARIANT_ABSENT_METRICS = {
    f"operator_action={action}": ["delivery.build.failures"]
    for action in _CLEAN_OPERATOR_ACTIONS
}

VARIANT_ABSENT_SPANS = {
    f"operator_action={action}": ["pipeline #1189", "pipeline #1190"]
    for action in _CLEAN_OPERATOR_ACTIONS
}

# Scenario facts of the default variant. Each one is a hard number from the
# cast block of scenarios/newsletter-leak.yaml.
NEWSLETTER_ID = "NL-2024-11"
SUBSCRIBERS = 12400
BLOCKED_RECIPIENTS = 6700
MESSAGE_BYTES = 3250586
SPOOL_MAX_BYTES = 21474836480
SPOOL_MOUNTPOINT = "/var/spool/postfix"   # the dedicated spool volume's mountpoint
DETECTION_GAP_STORY_MINUTES = 60  # shop down -> first shop ticket
RESTART_RELIEF_STORY_MINUTES = 20

# Variant handling lives in two places, both driven by the axes in the capture
# sidecar: `VARIANT_LOG_MARKERS` / `VARIANT_ABSENT_LOG_MARKERS` above decide which
# log statements the contract demands, and `APPLIES_WHEN` in `lib/oracle.py`
# decides which fault-shaped checks run at all. A `VARIANT_CONTRACT` table used to
# sit here and was never read by the oracle - a second source of truth that would
# have drifted, which is why it is gone rather than updated.
