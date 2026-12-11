// Package model holds the fixed vocabulary of the simulated shop: service
// names, metric names and bucket boundaries.
//
// Metric names are deliberately split in two worlds. The shop speaks OTel
// semantic conventions; the mail server speaks Postfix and Dovecot style dotted
// names with no trace correlation. Bridging the two vocabularies is part of the
// exercise, so the asymmetry is defined here rather than in the emitters.
package model

// Service names used as service.name.
const (
	ServiceShopWeb  = "shop-web"
	ServiceShopAPI  = "shop-api"
	ServiceCatalog  = "catalog"
	ServiceCart     = "cart"
	ServiceCheckout = "checkout"
	// ServiceCustomerAccount is the shop's self-service area: web login and password
	// reset. It is *not* a shopper and not the shop front, and calling it "customer"
	// made an investigator guess what it was from a log string, so the name says what
	// the service does.
	ServiceCustomerAccount = "customer-account"
	ServiceNewsletter      = "newsletter-worker"
	ServiceMailRelay       = "mail-relay"
	ServiceMail01          = "mail01"
	ServicePostgres        = "postgres"
	ServiceDelivery        = "delivery"
	ServiceTicketing       = "ticketing"
)

// Services lists every service that emits telemetry, in emission order.
func Services() []string {
	return []string{
		ServiceShopWeb, ServiceShopAPI, ServiceCatalog, ServiceCart,
		ServiceCheckout, ServiceCustomerAccount, ServiceNewsletter,
		ServiceMailRelay, ServiceMail01, ServicePostgres, ServiceDelivery,
		ServiceTicketing, ServiceKubeState,
	}
}

// UntracedServices never emit spans. mail01 is a legacy mail server: its
// absence from trace data is a deliberate correlation gap, not an omission.
// kube-state-metrics reports object state, which is not a request anyone can
// trace.
func UntracedServices() []string {
	return []string{ServiceMail01, ServiceTicketing, ServiceKubeState}
}

// The shop's ordinary mail, the traffic that flows through the relay outside the
// newsletter campaign. A shop sells ~66 orders an hour; every one of them sends
// a confirmation through the same relay, which is what gives the campaign spike
// a baseline to be measured against.
const (
	MailOrderConfirmation  = "order_confirmation"
	MailPasswordReset      = "password_reset"
	MailTicketNotification = "ticket_notification"
)

// TransactionalEmails lists the ordinary mail kinds in emission order.
func TransactionalEmails() []string {
	return []string{MailOrderConfirmation, MailPasswordReset, MailTicketNotification}
}

// SMTPOutcomes are the two answers the relay can get from the MTA.
const (
	SMTPAccepted = "accepted"
	SMTPRejected = "rejected"
)

// SMTPOutcomes lists them for cardinality accounting.
func SMTPOutcomes() []string { return []string{SMTPAccepted, SMTPRejected} }

// Instrument is the OTLP instrument kind.
type Instrument string

const (
	Counter   Instrument = "counter"
	Gauge     Instrument = "gauge"
	Histogram Instrument = "histogram"
)

// Family is one metric family.
type Family struct {
	// Name is the metric name as it appears in the backend.
	Name string
	// Service is the owning service.name.
	Service string
	// Also lists the other services that export the same family. Every tier of
	// the shop speaks the same semconv pair, which is what lets a responder walk
	// from shop-web down to catalog without leaving the metrics.
	Also []string
	// Instrument is the OTLP instrument kind.
	Instrument Instrument
	// Unit follows the OTel UCUM recommendations where possible.
	Unit string
	// Buckets are the explicit histogram boundaries; nil for sums and gauges.
	Buckets []float64
	// Cardinality is the number of distinct series the family produces across a
	// full story, summed over every service in Also. It is the upper bound the
	// volume estimate is built from and the answer key is written against, so a
	// label that multiplies the series count has to change it: declaring four for
	// a family that emits one series per core under-reported `plan` by the core
	// count, and an estimate nobody can trust is worse than no estimate.
	// TestDeclaredCardinalityMatchesTheCapture pins it in both directions.
	Cardinality int
	// Doc is a one-line description for `plan` output.
	Doc string
}

// PointsPerScrape expands a family into the samples it produces per scrape.
// Histograms are counted with classic bucket expansion (buckets+2), which is
// what the collector's default Prometheus exporter does.
func (f Family) PointsPerScrape() int {
	if f.Instrument == Histogram {
		return f.Cardinality * (len(f.Buckets) + 2)
	}
	return f.Cardinality
}

const (
	// HTTPLatencyBuckets is the semconv-recommended set for
	// http.server.request.duration, in seconds.
	HTTPLatencyBuckets = "[0.005,0.01,0.025,0.05,0.075,0.1,0.25,0.5,0.75,1,2.5,5,10]"
	// DBLatencyBuckets covers query latency in seconds.
	DBLatencyBuckets = "[0.001,0.005,0.01,0.025,0.05,0.1,0.25,0.5,1,2.5,5]"
	// SMTPLatencyBuckets covers one SMTP transaction (a 3.1 MB DATA takes seconds).
	SMTPLatencyBuckets = "[0.1,0.25,0.5,1,2,3,5,8,13,21,34,60]"
	// IMAPLatencyBuckets covers one IMAP command.
	IMAPLatencyBuckets = "[0.01,0.05,0.1,0.25,0.5,1,2.5,5,10,30]"
)

func httpBuckets() []float64 {
	return []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 10}
}
func dbBuckets() []float64 {
	return []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}
}
func smtpBuckets() []float64 { return []float64{0.1, 0.25, 0.5, 1, 2, 3, 5, 8, 13, 21, 34, 60} }
func imapBuckets() []float64 { return []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30} }

// Families returns every metric family of the simulation.
func Families() []Family {
	return []Family{
		{
			Name: "http.server.request.duration", Service: ServiceShopWeb, Instrument: Histogram,
			Unit: "s", Buckets: httpBuckets(), Cardinality: 94,
			Also: []string{ServiceShopAPI, ServiceCatalog, ServiceCart, ServiceCheckout,
				ServiceCustomerAccount},
			Doc: "OTel semconv; the 5xx cliff lives here",
		},
		{
			Name: "http.server.request.count", Service: ServiceShopWeb, Instrument: Counter,
			Unit: "{request}", Cardinality: 94,
			Also: []string{ServiceShopAPI, ServiceCatalog, ServiceCart, ServiceCheckout,
				ServiceCustomerAccount},
			Doc: "request counter, status label makes the outage obvious",
		},
		{
			Name: "http.client.request.duration", Service: ServiceShopAPI, Instrument: Histogram,
			Unit: "s", Buckets: httpBuckets(), Cardinality: 20,
			Doc: "shop-api to catalog/cart/postgres, by upstream and response status",
		},
		{
			// The CI system is a service too: a failed deploy is an alert, not only
			// a trace somebody opens after the fact.
			Name: "delivery.build.failures", Service: ServiceDelivery, Instrument: Counter,
			Unit: "{pipeline}", Cardinality: 1,
			Doc: "failed pipelines; the rollback that could not be built or pulled",
		},
		{
			Name: "delivery.pipeline.duration", Service: ServiceDelivery, Instrument: Histogram,
			Unit: "s", Buckets: []float64{5, 15, 30, 60, 120, 300, 600, 1800, 3600},
			Cardinality: 2,
			Doc:         "pipeline duration by result",
		},
		{
			// Saturation for every HTTP tier. Without it a slow shop-web is
			// indistinguishable from a slow dependency: latency says something is
			// wrong, concurrency says whether the tier is queueing or waiting.
			Name: "http.server.active_requests", Service: ServiceShopWeb, Instrument: Gauge,
			Unit: "{request}", Cardinality: 6,
			Also: []string{ServiceShopAPI, ServiceCatalog, ServiceCart, ServiceCheckout,
				ServiceCustomerAccount},
			Doc: "requests in flight (Little's law: arrival rate x latency)",
		},
		{
			// The burn rate the story says fires an alert. Derivable from the
			// budget, but only by dividing two series by hand, which no student
			// should have to do to answer "is this burning".
			Name: "slo.burn_rate", Service: ServiceShopWeb, Instrument: Gauge,
			Unit: "1", Cardinality: 1,
			Doc: "error share divided by the budget; 1 is on plan, above 14 pages",
		},
		{
			// The SLO the shop is judged on. A burn-rate alert is the signal an SRE
			// team reacts to first, and the story says one fires during the outage.
			// The 99.9 % objective has to sit above the healthy 5xx baseline, or the
			// series is 0 before the incident and cannot report anything.
			Name: "slo.error_budget.remaining", Service: ServiceShopWeb, Instrument: Gauge,
			Unit: "1", Cardinality: 1,
			Doc: "share of the 30-day availability budget left; ~1 healthy, 0 once the outage spends it",
		},
		{
			Name: "db.client.query.duration", Service: ServicePostgres, Instrument: Histogram,
			Unit: "s", Buckets: dbBuckets(), Cardinality: 4,
			Doc: "query latency per operation",
		},
		{
			Name: "db.client.connections.usage", Service: ServicePostgres, Instrument: Gauge,
			Unit: "{connection}", Cardinality: 2,
			Doc: "pool usage; saturation during the outage is derived, not scripted",
		},
		{
			// The denominator of the pool SLO. Without it "used / total" is not
			// expressible and the 40 is a magic number in every query.
			Name: "db.client.connections.max", Service: ServicePostgres, Instrument: Gauge,
			Unit: "{connection}", Cardinality: 1,
			Doc: "the pool's hard limit; the ceiling usage is read against",
		},
		{
			// The leading indicator: requests queue for a slot before the pool pins
			// at its limit, so this rises while utilisation still looks tolerable.
			Name: "db.client.connections.waiting", Service: ServicePostgres, Instrument: Gauge,
			Unit: "{connection}", Cardinality: 1,
			Doc: "requests waiting for a pool slot; rises before usage saturates",
		},
		{
			// The only metric that would let an operator page *before* the shop dies:
			// ordinary statements touch one or two rows, and one destructive DELETE
			// touches the whole campaign.
			Name: "db.client.rows_affected_total", Service: ServicePostgres, Instrument: Counter,
			Unit: "{row}", Cardinality: 4,
			Doc: "rows written or read per statement kind; a bulk DELETE stands out by orders of magnitude",
		},
		{
			Name: "db.client.query.errors_total", Service: ServicePostgres, Instrument: Counter,
			Unit: "{error}", Cardinality: 3,
			Doc: "failed queries by class; a healthy database only times out",
		},
		{
			Name: "shop.orders.completed", Service: ServiceCheckout, Instrument: Counter,
			Unit: "{order}", Cardinality: 1,
			Doc: "business KPI, drops to zero at the outage",
		},
		{
			// No unit on purpose: the OTLP unit is appended to the Prometheus
			// name, and "CHF" would turn it into shop_revenue_CHF_total. The
			// currency belongs in the label, where it can be selected.
			Name: "shop.revenue.total", Service: ServiceCheckout, Instrument: Counter,
			Unit: "", Cardinality: 1,
			Doc: "business KPI, currency in the label",
		},
		{
			Name: "shop.cart.abandoned", Service: ServiceCart, Instrument: Counter,
			Unit: "{cart}", Cardinality: 1,
			Doc: "rises with latency",
		},
		{
			Name: "newsletter.recipients", Service: ServiceNewsletter, Instrument: Counter,
			Unit: "{recipient}", Cardinality: 4,
			Doc: "campaign fan-out by outcome; every outcome is monotone",
		},
		{
			// The preventive half of the privacy exercise. The addressing of the
			// message was only a span attribute, and a rule cannot fire on a span
			// attribute: "refuse a campaign with more than N addresses in To:"
			// needs a series, and this is it. One recipient means one message per
			// person (Bcc); thousands means everybody is in the header.
			Name: "newsletter.message.header_recipients", Service: ServiceNewsletter, Instrument: Gauge,
			Unit: "{recipient}", Cardinality: 2,
			Doc: "addresses in the To: header of the message the worker builds; >1 is a bulk disclosure",
		},
		{
			// The queue of work the worker has not handed to the MTA yet. It falls
			// to zero at the end of every campaign, so it is a gauge: publishing it
			// as an outcome of the counter family made that family decrease.
			Name: "newsletter.campaign.pending", Service: ServiceNewsletter, Instrument: Gauge,
			Unit: "{recipient}", Cardinality: 1,
			Doc: "recipients the running campaign has not handed to the MTA yet",
		},
		{
			// Named for what it measures. It observes one SMTP submission per
			// recipient, so its p50 is a transaction over a 3.1 MB message - a few
			// seconds - and calling it `campaign.duration` invited a reader to
			// compare it with the campaign's own span and conclude the data was
			// broken. The whole-batch duration is `newsletter.job.duration`, and the
			// campaign's wall time is the span.
			Name: "newsletter.message.submit.duration", Service: ServiceNewsletter,
			Instrument: Histogram, Unit: "s", Buckets: smtpBuckets(), Cardinality: 2,
			Doc: "one SMTP submission per recipient; the batch duration is newsletter.job.duration",
		},
		{
			// How long the batch job took, and whether it finished. During the
			// incident the answer is "it never did, the spool blocked it", which is
			// the number an operator acts on.
			Name: "newsletter.job.duration", Service: ServiceNewsletter, Instrument: Histogram,
			Unit: "s", Buckets: []float64{5, 15, 30, 60, 120, 300, 600, 1800, 3600},
			Cardinality: 2,
			Doc:         "batch job duration by outcome; blocked means the spool stopped the worker",
		},
		{
			// The human-detection signal. Without it "the machines knew before the
			// humans did" is only countable by grepping a log stream, which leaves
			// the detection gap without a number and without an alert to build.
			Name: "ticketing.tickets.created_total", Service: ServiceTicketing, Instrument: Counter,
			Unit: "{ticket}", Cardinality: 1,
			Doc: "tickets the helpdesk opened; the ramp is when humans noticed",
		},
		{
			// The relay is a service in its own right, so it carries its own
			// golden signals; without them the ordinary mail it sends is
			// invisible and the campaign looks like all the mail there is.
			Name: "messaging.client.messages.sent", Service: ServiceMailRelay, Instrument: Counter,
			Unit: "{message}", Cardinality: 6,
			Doc: "ordinary shop mail by kind and SMTP outcome; rejects turn into 452 from Saturday",
		},
		{
			Name: "messaging.client.send.duration", Service: ServiceMailRelay, Instrument: Histogram,
			Unit: "s", Buckets: smtpBuckets(), Cardinality: 6,
			Doc: "SMTP submission latency, accepted mail only",
		},
		{
			// What `postqueue -p` prints first: every message in the queue. The
			// in-flight count alone reads as "the queue is empty" while thousands
			// of messages sit deferred, which is the worst possible headline.
			Name: "postfix.qmgr.messages", Service: ServiceMail01, Instrument: Gauge,
			Unit: "{message}", Cardinality: 3,
			Doc: "queue depth by name (active/deferred/incoming); sum them for the total",
		},
		{
			Name: "postfix.qmgr.queue_bytes", Service: ServiceMail01, Instrument: Gauge,
			Unit: "By", Cardinality: 1,
			Doc: "bytes queued",
		},
		{
			Name: "postfix.qmgr.spool_used_bytes", Service: ServiceMail01, Instrument: Gauge,
			Unit: "By", Cardinality: 1,
			Doc: "spool usage against spool_max_bytes",
		},
		{
			// The denominator. Without it a student divides the spool by a
			// number copied out of the scenario file, which silently rots the
			// moment the cast changes - and the answer key did exactly that.
			Name: "postfix.qmgr.spool_max_bytes", Service: ServiceMail01, Instrument: Gauge,
			Unit: "By", Cardinality: 1,
			Doc: "the spool's size; spool_used_bytes divided by this is the fullness",
		},
		{
			// The age of the oldest deferred message. A count cannot tell "1 000
			// messages for a second" from "1 000 messages for two days", and the
			// second one is the incident: this is the series an alert on queue age
			// fires from.
			Name: "postfix.qmgr.queue_age_seconds", Service: ServiceMail01, Instrument: Gauge,
			Unit: "s", Cardinality: 1,
			Doc: "age of the oldest deferred message; 0 when the queue is clear",
		},
		{
			// One series per reply code, and nothing else: the three values are
			// mutually exclusive, so they add up to the transaction count and an
			// error ratio is a division rather than a reconstruction. The DSN class
			// (4xx/5xx) follows from the code, so it is not a second label, and the
			// remote domain is not a label at all - see DESIGN §7.2.
			Name: "smtp.delivery.attempts_total", Service: ServiceMail01, Instrument: Counter,
			Unit: "{attempt}", Cardinality: 3,
			Doc: "SMTP transactions by reply code: 250 accepted, 450 retry later, 550 rejected",
		},
		{
			Name: "smtp.delivery.result_total", Service: ServiceMail01, Instrument: Counter,
			Unit: "{message}", Cardinality: 4,
			Doc: "message fate: delivered, deferred, bounced",
		},
		{
			Name: "dovecot.imap.command.duration", Service: ServiceMail01, Instrument: Histogram,
			Unit: "s", Buckets: imapBuckets(), Cardinality: 4,
			Doc: "IMAP latency; FETCH p95 x20 on Monday",
		},
		{
			// Attempts first: a failure counter without a denominator cannot be
			// turned into a rate, so the pair is drawn together from the same
			// mailbox sessions.
			Name: "dovecot.imap.login.attempts", Service: ServiceMail01, Instrument: Counter,
			Unit: "{attempt}", Cardinality: 1,
			Doc: "IMAP authentication attempts, one per mailbox session",
		},
		{
			Name: "dovecot.imap.login.failures", Service: ServiceMail01, Instrument: Counter,
			Unit: "{failure}", Cardinality: 1,
			Doc: "login failures on Monday morning; failures/attempts is the rate",
		},
		{
			// The headline symptom is "no new mail since Saturday". Without a
			// received counter and a delivered counter it is only inferable from a
			// queue that does not move, which is a much weaker signal.
			Name: "postfix.smtpd.messages_received_total", Service: ServiceMail01, Instrument: Counter,
			Unit: "{message}", Cardinality: 3,
			Doc: "accepted messages by origin: submission (the shop's relay) vs inbound (outside)",
		},
		{
			// The mailbox-delivery fates. `sent` over the total is the delivery
			// SLI, which is why this is one counter with disjoint label values
			// rather than a success counter that flatlines and says nothing about
			// why: on Saturday `sent` stops and `deferred` takes over.
			Name: "postfix.local.status_total", Service: ServiceMail01, Instrument: Counter,
			Unit: "{message}", Cardinality: 2,
			Doc: "mailbox delivery by fate: sent or deferred; their ratio is the delivery SLI",
		},
		{
			// The whole family, not just `avail`: without `size` the ratio "how
			// full" is not computable from the data, and `avail` alone cannot be
			// told apart from a device with a large root reserve.
			Name: "node_filesystem_avail_bytes", Service: ServiceMail01, Instrument: Gauge,
			Unit: "By", Cardinality: 3,
			Doc: "space an unprivileged process may still write: the disk filling up",
		},
		{
			Name: "node_filesystem_free_bytes", Service: ServiceMail01, Instrument: Gauge,
			Unit: "By", Cardinality: 3,
			Doc: "unallocated bytes including the ext4 root reserve, so free > avail at full",
		},
		{
			Name: "node_filesystem_size_bytes", Service: ServiceMail01, Instrument: Gauge,
			Unit: "By", Cardinality: 3,
			Doc: "the denominator of the fullness ratio, per mountpoint",
		},
		{
			Name: "node_filesystem_files", Service: ServiceMail01, Instrument: Gauge,
			Unit: "{inode}", Cardinality: 3,
			Doc: "inodes per mountpoint: the number that rules an inode exhaustion out",
		},
		{
			Name: "node_filesystem_files_free", Service: ServiceMail01, Instrument: Gauge,
			Unit: "{inode}", Cardinality: 3,
			Doc: "free inodes; barely moves while the spool fills on bytes",
		},
		{
			Name: "node_cpu_seconds_total", Service: ServiceMail01, Instrument: Counter,
			Unit: "s", Cardinality: 32,
			Doc: "CPU per core and mode; iowait dominates, because the spool rewrite is I/O",
		},
		{
			// The counter's slope is measured in story seconds, so a compressed
			// replay inflates it by the compression factor. This gauge is the
			// scale-invariant reading of the same seconds: share of all cores per
			// mode, summing to 1.
			Name: "node_cpu_utilization_ratio", Service: ServiceMail01, Instrument: Gauge,
			Unit: "1", Cardinality: 8,
			Doc: "CPU by mode as a share of all cores, so a rate means the same at any compression",
		},
		{
			// The process collector reports the exporter's own descriptors, not
			// another process's: node_exporter cannot read Postfix's table. A few
			// descriptors out of a modern limit is what it really looks like.
			Name: "process_open_fds", Service: ServiceMail01, Instrument: Gauge,
			Unit: "{file_descriptor}", Cardinality: 1,
			Doc: "the exporter's own descriptor usage, a handful out of its own limit",
		},
		{
			Name: "process_max_fds", Service: ServiceMail01, Instrument: Gauge,
			Unit: "{file_descriptor}", Cardinality: 1,
			Doc: "the exporter's own hard limit (1 MiB descriptors), not Postfix's",
		},
		{
			// The account area's sign-in. The endpoints are the shop's, but the
			// journey is not the shop front: a shopper who cannot sign in and cannot
			// reset a password is the customer-side face of a mail outage, and it is
			// the only shop-owned signal where that is visible.
			Name: "customer.account.login.attempts", Service: ServiceCustomerAccount,
			Instrument: Counter, Unit: "{attempt}", Cardinality: 1,
			Doc: "web sign-in attempts; failures/attempts is the rate",
		},
		{
			Name: "customer.account.login.failures", Service: ServiceCustomerAccount,
			Instrument: Counter, Unit: "{failure}", Cardinality: 1,
			Doc: "rejected sign-ins; climbs while reset mail cannot be delivered",
		},
		{
			Name: "customer.account.password_reset.requested", Service: ServiceCustomerAccount,
			Instrument: Counter, Unit: "{request}", Cardinality: 1,
			Doc: "reset requests, each of which is a message for mail-relay to deliver",
		},
		{
			// The remote side, split into the only three classes an exporter can
			// honestly report: a hard block, a greylist, and a receiver that
			// accepts. Aggregating them hides that a 4xx from a greylister is not
			// reputation damage, which is the mistake these series exist to make
			// possible.
			Name: "smtp.delivery.provider_attempts_total", Service: ServiceMail01,
			Instrument: Counter, Unit: "{attempt}", Cardinality: 3,
			Doc: "every transaction by provider class; the denominator of the two failure series",
		},
		{
			Name: "smtp.delivery.provider_permfail_total", Service: ServiceMail01,
			Instrument: Counter, Unit: "{attempt}", Cardinality: 3,
			Doc: "rejections that mean this sender's reputation or policy: 550 5.7.1",
		},
		{
			Name: "smtp.delivery.provider_tempfail_total", Service: ServiceMail01,
			Instrument: Counter, Unit: "{attempt}", Cardinality: 3,
			Doc: "4xx answers that are not reputation: a greylisting hold or a full mailbox",
		},
		{
			// Descriptor pressure rises with the queue: the usual "too many open
			// files" signature is that it does, and a series that falls while the
			// queue grows teaches the opposite reflex. It is labelled per daemon
			// because that is the only way to say *which* process is exhausted.
			Name: "postfix.process.open_fds", Service: ServiceMail01, Instrument: Gauge,
			Unit: "{file_descriptor}", Cardinality: 3,
			Doc: "Postfix descriptor usage per daemon; qmgr rises toward its limit as the spool fills",
		},
		{
			Name: "postfix.process.max_fds", Service: ServiceMail01, Instrument: Gauge,
			Unit: "{file_descriptor}", Cardinality: 3,
			Doc: "the daemon's hard descriptor limit, the ceiling qmgr is read against",
		},
		{
			Name: "postfix.process.uptime_seconds", Service: ServiceMail01, Instrument: Gauge,
			Unit: "s", Cardinality: 3,
			Doc: "process age; falls to zero at the maintenance restart, without a log grep",
		},
		{
			// cAdvisor's per-container CPU, in the OTel convention: a gauge in
			// cores. A rate over it is the same number, which is why it is not a
			// counter: what an operator wants is "how much of a core is this pod
			// using now", not an integral since boot.
			Name: "container.cpu.usage", Service: ServiceShopWeb, Instrument: Gauge,
			Unit: "{cpu}", Cardinality: 11,
			Also: PodServices()[1:],
			Doc:  "per-pod CPU in cores; the newsletter worker drops to ~0 when the spool blocks it",
		},
		{
			Name: "container.memory.working_set", Service: ServiceShopWeb, Instrument: Gauge,
			Unit: "By", Cardinality: 11,
			Also: PodServices()[1:],
			Doc:  "per-pod resident memory; the API tier climbs while it holds the connection storm",
		},
		{
			// kube-state-metrics reports object state, so these are what an
			// operator queries before they query anything else: was the pod
			// replaced, and is the deployment actually ready.
			Name: "kube.pod.start_time", Service: ServiceKubeState, Instrument: Gauge,
			Unit: "s", Cardinality: 11,
			Doc: "start time of the current pod; a deploy produces a new one",
		},
		{
			Name: "kube.pod.container.status.restarts_total", Service: ServiceKubeState,
			Instrument: Counter, Unit: "{restart}", Cardinality: 11,
			Doc: "container restarts; zero here, which is why the outage was not a crash loop",
		},
		{
			Name: "kube.deployment.status.replicas_ready", Service: ServiceKubeState,
			Instrument: Gauge, Unit: "{replica}", Cardinality: 10,
			Doc: "ready replicas per deployment: 1 everywhere, so a rollout is visible as a replace",
		},
	}
}

// OptInFamilies are the red herrings: metrics that correlate with the incident
// without explaining it. They are emitted only when --nasty redherrings is set,
// and are deliberately *not* in the documented contract - a capture that always
// carried them would teach the wrong shape of dataset, and a student would learn
// to read noise as signal. Each one has a resolution in the remaining data.
func OptInFamilies() []Family {
	return []Family{
		{
			// Correlates: a bulk DELETE takes locks. Resolves: they clear within
			// seconds, hours before the shop comes back.
			Name: "db.locks.waiting", Service: ServicePostgres, Instrument: Gauge,
			Unit: "{lock}", Cardinality: 3,
			Doc: "red herring: lock waits spike with the DELETE and clear immediately",
		},
		{
			Name: "db.locks.waited_total", Service: ServicePostgres, Instrument: Counter,
			Unit: "{lock}", Cardinality: 3,
			Doc: "red herring: cumulative lock waits; correlates, does not explain",
		},
		{
			// Correlates: the VM is busier while it rewrites the spool. Resolves:
			// load recovers at the restart, the mail does not.
			Name: "node_load1", Service: ServiceMail01, Instrument: Gauge,
			Unit: "1", Cardinality: 2,
			Doc: "red herring: host load tracks the spool and recovers, mail does not",
		},
		{
			// Correlates: the page cache grows with the spool. Resolves: there is
			// no OOM, no swap, and memory returns at the restart.
			Name: "node_memory_available_bytes", Service: ServiceMail01, Instrument: Gauge,
			Unit: "By", Cardinality: 2,
			Doc: "red herring: available memory falls with the spool (page cache)",
		},
		{
			// Correlates: less inbound mail means fewer bytes. Resolves: it is a
			// consequence of the outage, not its cause.
			Name: "node_network_receive_bytes_total", Service: ServiceMail01, Instrument: Counter,
			Unit: "By", Cardinality: 2,
			Doc: "red herring: received bytes plateau because the mail stopped",
		},
		{
			// Correlates: the hit ratio collapses during the outage. Resolves: it
			// collapses because 5xx never reach the cache, and recovers the instant
			// 5xx stops - the cause moves with the effect, not before it.
			Name: "shop.cache.hit_ratio", Service: ServiceShopWeb, Instrument: Gauge,
			Unit: "1", Cardinality: 2,
			Doc: "red herring: cache hit ratio falls with the 5xx rate, as a consequence",
		},
	}
}

// SeriesPerScrape is the number of distinct series the simulation can produce,
// and therefore the upper bound of OTLP data points in one scrape.
func SeriesPerScrape() int {
	total := 0
	for _, f := range Families() {
		total += f.Cardinality
	}
	return total
}

// SamplesPerScrape is the Prometheus sample count of one scrape, with each
// histogram expanded into its classic per-bucket series. This is the number that
// decides how much a small VM has to store.
func SamplesPerScrape() int {
	total := 0
	for _, f := range Families() {
		total += f.PointsPerScrape()
	}
	return total
}

// Routes are the shop routes used as http.route.
func Routes() []string {
	return []string{
		"/", "/products", "/products/{id}", "/cart", "/checkout",
		"/account", "/search", "/api/v1/orders",
	}
}

// StatusClasses are the four http.response.status_code values in use.
func StatusClasses() []string { return []string{"200", "301", "404", "500"} }

// MailDomains returns the recipient domains.
func MailDomains(own string, external []string) []string {
	out := make([]string, 0, len(external)+1)
	out = append(out, external...)
	return append(out, own)
}
