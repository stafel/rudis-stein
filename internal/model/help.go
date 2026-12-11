package model

// Help is the human description each metric carries into the backend.
//
// It is separate from Family.Doc on purpose. Doc is a facilitator note for
// `plan` output ("the 5xx cliff lives here"); Help is what a student reads in
// Grafana's metric browser, so it states what the number is and how to read it,
// with no course-specific hint that would give an exercise away.
//
// The map is keyed by the OTel metric name, which is also the name Grafana
// resolves after the collector mangles it (dots to underscores, unit and _total
// suffix appended), so the lookup happens once, at export.
//
// A metric with no entry exports an empty description, and an empty description
// is a deliberate statement, not an oversight: ticketing.tickets.created_total
// is the one metric from a bought-in SaaS, and its vendor ships no metadata.
// That asymmetry is realistic and is what a student would meet in a real estate.
var metricHelp = map[string]string{
	// ---- shop: HTTP tier, OTel semconv ----
	"http.server.request.duration": "Duration of inbound HTTP requests, in seconds, by method, route and status code.",
	"http.server.request.count":    "Inbound HTTP requests, by method, route and response status code.",
	"http.client.request.duration": "Duration of outbound HTTP calls from shop-api to its dependencies, in seconds, by upstream and status.",
	"http.server.active_requests":  "HTTP requests currently in flight, sampled at each scrape.",

	// ---- shop: business outcomes ----
	"shop.orders.completed":  "Orders that reached the confirmation step.",
	"shop.revenue.total":     "Revenue booked on completed orders, in the currency named by the label.",
	"shop.cart.abandoned":    "Carts abandoned before checkout.",
	"shop.request.info":      "Per-request detail series (opt-in cardinality exercise).",

	// ---- shop: SLOs derived in the simulator ----
	"slo.burn_rate":           "Error ratio divided by the error budget: 1 means spending at exactly the target rate.",
	"slo.error_budget.remaining": "Fraction of the availability error budget still unspent; ~1 healthy, 0 when it is exhausted.",

	// ---- shop: database ----
	"db.client.query.duration":            "Database query duration, in seconds, by operation and status.",
	"db.client.rows_affected_total":        "Rows read or written, by statement kind and operation.",
	"db.client.query.errors_total":         "Failed database queries, by error class.",
	"db.client.connections.usage":          "Database connections currently in use.",
	"db.client.connections.max":            "Configured ceiling on database connections.",
	"db.client.connections.waiting":        "Requests waiting for a database connection from the pool.",
	"db.locks.waiting":                     "Sessions currently waiting on a database lock.",
	"db.locks.waited_total":                "Cumulative lock waits, by lock type.",

	// ---- shop: newsletter campaign ----
	"newsletter.recipients":               "Campaign recipients processed, by delivery outcome.",
	"newsletter.job.duration":             "Campaign batch job duration, in seconds, by outcome.",
	"newsletter.message.submit.duration":  "Duration of one SMTP submission per recipient, in seconds.",
	"newsletter.campaign.pending":         "Recipients the running campaign has not yet handed to the mail server.",
	"newsletter.message.header_recipients": "Number of addresses in the To: header of the message the campaign builds.",

	// ---- shop: transactional mail through the relay ----
	"messaging.client.messages.sent":   "Ordinary shop mail submitted to the relay, by message kind and SMTP outcome.",
	"messaging.client.send.duration":   "Duration of an SMTP submission, in seconds, for accepted mail.",

	// ---- shop: customer account ----
	"customer.account.login.attempts":            "Web sign-in attempts.",
	"customer.account.login.failures":            "Rejected web sign-ins.",
	"customer.account.password_reset.requested":  "Password reset requests, each one a message for the relay to deliver.",

	// ---- shop: delivery pipeline (CI) ----
	"delivery.build.failures":    "Failed CI pipelines.",
	"delivery.pipeline.duration": "CI pipeline duration, in seconds, by result.",

	// ---- shop: Kubernetes workload layer ----
	"container.cpu.usage":                        "CPU used by a pod, in cores.",
	"container.memory.working_set":               "Resident memory of a pod, in bytes.",
	"kube.pod.start_time":                        "Start time of the pod's current incarnation; a deploy produces a new value.",
	"kube.pod.container.status.restarts_total":   "Container restarts, by pod and container.",
	"kube.deployment.status.replicas_ready":      "Ready replicas per deployment.",

	// ---- mail host: node_exporter-shaped host layer ----
	"node_cpu_seconds_total":          "CPU time, in seconds, by core and mode.",
	"node_cpu_utilization_ratio":      "CPU time by mode as a share of all cores, independent of the sampling window.",
	"node_filesystem_avail_bytes":     "Filesystem space available to an unprivileged process, in bytes, by mountpoint.",
	"node_filesystem_free_bytes":      "Filesystem space not allocated, in bytes, including the reserved blocks, by mountpoint.",
	"node_filesystem_size_bytes":      "Total size of the filesystem, in bytes, by mountpoint.",
	"node_filesystem_files":           "Total inodes on the filesystem, by mountpoint.",
	"node_filesystem_files_free":      "Free inodes on the filesystem, by mountpoint.",
	"node_load1":                      "One-minute load average of the host.",
	"node_memory_available_bytes":     "Memory available for new allocations without swapping, in bytes.",
	"node_network_receive_bytes_total": "Bytes received on the host's network interface.",
	"process_open_fds":                "File descriptors currently open by the exporter process.",
	"process_max_fds":                 "Hard limit on file descriptors for the exporter process.",

	// ---- mail host: Postfix and Dovecot ----
	"postfix.qmgr.messages":                   "Messages held by the queue manager, by queue name.",
	"postfix.qmgr.queue_bytes":                "Bytes held in the mail queue.",
	"postfix.qmgr.queue_age_seconds":          "Age of the oldest message in the queue, in seconds.",
	"postfix.qmgr.spool_used_bytes":           "Bytes used in the mail spool.",
	"postfix.smtpd.messages_received_total":   "Messages accepted by the SMTP listener, by origin.",
	"postfix.local.status_total":              "Local mailbox deliveries, by final status.",
	"postfix.process.open_fds":                "File descriptors open per Postfix daemon, by process name.",
	"postfix.process.max_fds":                 "Hard file descriptor limit per Postfix daemon.",
	"postfix.process.uptime_seconds":          "Age of the Postfix daemon process, in seconds.",
	"smtp.delivery.attempts_total":            "SMTP transactions by reply code.",
	"smtp.delivery.result_total":              "Final fate of a message: delivered, deferred or bounced.",
	"smtp.delivery.provider_attempts_total":   "SMTP transactions by provider class.",
	"smtp.delivery.provider_permfail_total":   "Permanent rejections by provider class.",
	"smtp.delivery.provider_tempfail_total":   "Temporary rejections by provider class.",
	"dovecot.imap.command.duration":           "IMAP command duration, in seconds, by command.",
	"dovecot.imap.login.attempts":             "IMAP authentication attempts.",
	"dovecot.imap.login.failures":             "Failed IMAP authentications.",
}

// Help returns the description to export with a metric, or "" when the metric
// carries none. See metricHelp for why a blank answer is sometimes intended.
func Help(name string) string { return metricHelp[name] }

// HelpNames lists the metrics that declare a description, for tests.
func HelpNames() []string {
	out := make([]string, 0, len(metricHelp))
	for name := range metricHelp {
		out = append(out, name)
	}
	return out
}
