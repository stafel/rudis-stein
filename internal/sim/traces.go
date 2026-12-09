package sim

import (
	"fmt"
	"strconv"
	"time"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
)

// The traces of everything that is not the shop's HTTP path: the newsletter
// batch job, the SMTP submissions it makes, and the CI pipeline.
//
// The mail server itself emits no spans. Postfix and Dovecot have no
// OpenTelemetry instrumentation, and the absence is deliberate: the retries and
// the 550 replies exist only in the MTA's own log, which carries no trace id.
// What is traced is the shop's side of the transaction - the submission the
// application made and the job that made it - which is enough to prove the
// messages left the shop and never arrived, and not enough to see why.

// campaignTrace links the batch job span to the submissions it produced.
type campaignTrace struct {
	traceID []byte
	spanID  []byte
	// end bounds the children: a submission cannot finish after the job that
	// made it, and clamping is cheaper than guessing a padding that holds for
	// every compression window.
	end time.Time
}

// pipelineDuration is how long a CI pipeline takes in story time. The trace is
// reported when the pipeline finishes, which is what a CI exporter does: the
// logs stream while it runs, the trace arrives at the end.
const pipelineDuration = 3 * time.Minute

// testSendStory is how long the worker's own test send takes in *story* time,
// and it is the number the log line quotes. The span of that send lasts the same
// story duration scaled by the capture's compression, so a reader who compares
// log and span has to apply the documented scale - which is exactly the rule the
// brief states. Quoting a different number in each place made the two look like
// they described different sends.
const testSendStory = 4200 * time.Millisecond

// traceEvents writes the spans that belong to the current story minute.
func (e *engine) traceEvents(at time.Duration, ts time.Time, cur Snapshot, ev *tickEvents) {
	switch cur.Phase {
	case "deploy":
		if at == e.world.phaseStart("deploy") {
			e.testSendTrace(at, ts, ev)
		}
		if at == e.world.phaseStart("deploy")+pipelineDuration {
			e.pipelineTrace(at, ts, 1184, ev, []pipelineStep{
				{stage: "build", name: "build image", ok: true},
				{stage: "push", name: "push image", ok: true},
				{stage: "deploy", name: "roll out", ok: true},
			})
		}
	case "campaign":
		if at == e.world.phaseStart("campaign") {
			e.batchJobTrace(at, ts, cur, ev)
		}
	case "outage-noticed":
		// Same gate as the log lines: no outage, no failed rebuild.
		if !e.world.restoreNeeded() {
			break
		}
		if at == e.world.phaseStart("outage-noticed")+pipelineDuration {
			e.pipelineTrace(at, ts, 1189, ev, []pipelineStep{
				{stage: "build", name: "rebuild from tag", ok: false,
					msg: fmt.Sprintf("ambiguous argument '%s': unknown revision", e.sc.Cast.PreviousVersion)},
			})
		}
	case "artifact-rescue":
		if !e.world.restoreNeeded() {
			break
		}
		if at == e.world.phaseStart("artifact-rescue")+pipelineDuration {
			e.pipelineTrace(at, ts, 1190, ev, []pipelineStep{
				{stage: "deploy", name: "pull old image", ok: false,
					msg: fmt.Sprintf("MANIFEST_UNKNOWN: %s", e.sc.Cast.PreviousVersion)},
			})
		}
	}
}

// batchJobTrace is the one span the whole campaign produces: the newsletter
// worker's batch job, with the recipient count and the disclosure mode on it.
// It ends when the last message has been handed over, or when the phase ends
// with the worker still blocked (the spool is full), which is why its duration
// is a useful signal in the incident.
func (e *engine) batchJobTrace(at time.Duration, ts time.Time, cur Snapshot, ev *tickEvents) {
	traceID := e.rng.Bytes(16, "trace", "campaign", e.sc.Cast.NewsletterID)
	spanID := e.rng.Bytes(8, "span", "campaign", e.sc.Cast.NewsletterID, "job")

	end := ts.Add(e.storySpan(at, e.world.phaseEnd("campaign")-at))
	if done := e.world.campaignDoneAt(); done >= 0 && done > at {
		end = ts.Add(e.storySpan(at, done-at))
	}
	// The worker keeps handing messages over after the campaign phase ends, so
	// the job span follows it to the last submission plus one transaction.
	if last := e.world.lastSubmitAt(); last > at {
		end = ts.Add(e.storySpan(at, last-at) + e.storySpan(at, time.Minute))
	}
	if end.Before(ts) {
		end = ts
	}

	// The job reports its own duration as a metric too: how long the campaign
	// takes is the number that tells an operator the worker is stuck, and it is
	// the series SCENARIO §4 promises for the deploy phase.
	jobOutcome := "ok"
	if e.world.campaignDoneAt() < 0 {
		jobOutcome = "blocked" // the spool stopped the worker before it finished
	}
	h, ok := ev.jobDur["NL-2024-11|"+jobOutcome]
	if !ok {
		h = emit.NewHistogram(pipelineBuckets())
		ev.jobDur["NL-2024-11|"+jobOutcome] = h
	}
	h.Observe(end.Sub(ts).Seconds())

	e.campaign = &campaignTrace{traceID: traceID, spanID: spanID, end: end}
	ev.spans = append(ev.spans, emit.Span{
		Service: model.ServiceNewsletter, Name: "newsletter campaign",
		TraceID: traceID, SpanID: spanID, Kind: emit.KindProducer,
		Start: ts, End: end, Status: emit.StatusOK,
		Attrs: emit.Attrs(
			"newsletter.id", e.sc.Cast.NewsletterID,
			"newsletter.recipients", e.sc.Cast.Subscribers,
			"newsletter.mode", e.res.Axes.RecipientDisclosure,
			"messaging.message.body.size", e.sc.Cast.MessageBytes,
		),
	})
}

// testSendTrace is the developer's own test message: a worker span with the
// SMTP submission as its child, exactly like the campaign, but for one
// recipient.
func (e *engine) testSendTrace(at time.Duration, ts time.Time, ev *tickEvents) {
	traceID := e.rng.Bytes(16, "trace", "test-send", e.sc.Cast.DeployVersion)
	jobID := e.rng.Bytes(8, "span", "test-send", "job")
	submitID := e.rng.Bytes(8, "span", "test-send", "smtp")

	span := e.storySpan(at, testSendStory)
	ev.spans = append(ev.spans, emit.Span{
		Service: model.ServiceNewsletter, Name: "newsletter test send",
		TraceID: traceID, SpanID: jobID, Kind: emit.KindInternal,
		Start: ts, End: ts.Add(span), Status: emit.StatusOK,
		Attrs: emit.Attrs(
			"newsletter.recipients", 1,
			"messaging.message.body.size", e.sc.Cast.MessageBytes,
		),
	})
	ev.spans = append(ev.spans, e.submissionSpan(submission{
		start:     ts.Add(span / 4),
		dur:       span / 2,
		parentEnd: ts.Add(span),
		traceID:   traceID,
		parentID:  jobID,
		spanID:    submitID,
		recipient: fmt.Sprintf("kunde.%05d@%s", 0, e.ownDomain()),
		sizeBytes: e.sc.Cast.MessageBytes,
	}))
}

// submissionTrace emits the relay's client span for one submitted message, at
// the sampling rate the lab configures. When the batch job's span is not in the
// window (a timeline clipped past the campaign) the submission becomes a root
// span of its own: an orphan, which is what a trace store really holds when the
// parent has been dropped.
func (e *engine) submissionTrace(at time.Duration, when time.Time, story time.Duration,
	queueID, recipient string, seq int, ev *tickEvents) {
	if !e.rng.Chance(e.sc.Volume.SpanSampling, "submit", strconv.Itoa(seq)) {
		return
	}
	traceID := e.rng.Bytes(16, "trace", "submit", strconv.Itoa(seq))
	var parentID []byte
	if e.campaign != nil {
		traceID = e.campaign.traceID
		parentID = e.campaign.spanID
	}
	spanID := e.rng.Bytes(8, "span", "submit", strconv.Itoa(seq))
	sub := submission{
		start:     when,
		dur:       e.storySpan(at, story),
		traceID:   traceID,
		parentID:  parentID,
		spanID:    spanID,
		queueID:   queueID,
		recipient: recipient,
		sizeBytes: e.sc.Cast.MessageBytes,
	}
	if e.campaign != nil {
		sub.parentEnd = e.campaign.end
	}
	ev.spans = append(ev.spans, e.submissionSpan(sub))
}

// submissionSpan is the relay's client span for one message handed to the MTA.
//
// It is the shop's side of the transaction, so it reports what the MTA answered:
// OK after a 250, an error carrying the reply after a 4xx. The queue id ties the
// span to the matching log line in the MTA log, which is the only link between
// the two worlds - the MTA itself is untraced.
func (e *engine) submissionSpan(sub submission) emit.Span {
	attrs := emit.Attrs(
		"messaging.system", "smtp",
		"server.address", e.sc.Cast.MailHost,
		"server.port", 587,
		"mail.recipient.address", sub.recipient,
		"messaging.message.body.size", sub.sizeBytes,
	)
	if sub.kind != "" {
		attrs = append(attrs, emit.Attr{Key: "messaging.email.kind", Val: sub.kind})
	}
	if sub.queueID != "" && sub.reject == "" {
		// The id comes from the MTA's 250 reply, so a span that carries one must
		// have a matching log line; a refused message never gets an id.
		attrs = append(attrs, emit.Attr{Key: "email.queue_id", Val: sub.queueID})
	}

	out := emit.Span{
		Service: model.ServiceMailRelay, Name: "SMTP submit",
		TraceID: sub.traceID, SpanID: sub.spanID, ParentSpanID: sub.parentID, Kind: emit.KindClient,
		Start: sub.start, End: childEnd(sub), Status: emit.StatusOK,
		Attrs: attrs,
	}
	if sub.reject != "" {
		out.Status = emit.StatusError
		out.StatusMsg = sub.reject
		out.Attrs = append(out.Attrs,
			emit.Attr{Key: "smtp.status_code", Val: 452},
			emit.Attr{Key: "error.type", Val: "SMTPServerError"},
		)
	}
	return out
}

// childEnd derives a child's end from its parent's bounds. A span may never
// outlive the request that made it, and the parent's end is already clamped to
// the tick instant so that nothing is reported from the future, so the clamp has
// to be the same one: computing the child from the unclamped duration is what
// let an SMTP submission end after its own caller.
func childEnd(sub submission) time.Time {
	end := sub.start.Add(sub.dur)
	if !sub.parentEnd.IsZero() && end.After(sub.parentEnd) {
		end = sub.parentEnd
	}
	if end.Before(sub.start) {
		end = sub.start
	}
	return end
}

// submission is everything one hand-over to the MTA needs.
type submission struct {
	start time.Time
	dur   time.Duration
	// parentEnd is the end of the span this one belongs to. The child is clamped
	// to it, so impossible nesting cannot be constructed by accident.
	parentEnd time.Time
	traceID   []byte
	parentID  []byte
	spanID    []byte
	queueID   string
	recipient string
	sizeBytes int64
	// kind is the ordinary-mail kind; empty for the newsletter campaign.
	kind string
	// reject is the SMTP reply when the MTA refused the message.
	reject string
}

// pipelineStep is one job inside a pipeline trace.
type pipelineStep struct {
	stage string
	name  string
	ok    bool
	msg   string
}

// pipelineTrace writes a CI pipeline as a root span with one child per job. The
// children carry the stage, so a student can see which step failed without
// reading the log, and the root carries the outcome. It is called when the
// pipeline ends: the whole trace is reported at once, backdated to the moment it
// started.
func (e *engine) pipelineTrace(at time.Duration, ts time.Time, id int, ev *tickEvents, steps []pipelineStep) {
	traceID := e.rng.Bytes(16, "trace", "pipeline", fmt.Sprint(id))
	rootID := e.rng.Bytes(8, "span", "pipeline", fmt.Sprint(id), "root")

	startAt := at - pipelineDuration
	start := e.clock.Timestamp(startAt)
	total := e.storySpan(startAt, pipelineDuration)
	if total <= 0 {
		total = time.Millisecond
	}
	step := total / time.Duration(len(steps)+1)

	status := emit.StatusOK
	var msg string
	for _, s := range steps {
		if !s.ok {
			status = emit.StatusError
			msg = s.msg
		}
	}

	// The pipeline reports itself in metrics as well as in a trace: a CI system a
	// responder can alert on, not only one they can open after the fact.
	dur := ts.Sub(start).Seconds()
	h, ok := ev.pipelineDur["result"]
	if !ok {
		h = emit.NewHistogram(pipelineBuckets())
		ev.pipelineDur["result"] = h
	}
	h.Observe(dur)
	if status == emit.StatusError {
		ev.pipelineFailures++
	}

	ev.spans = append(ev.spans, emit.Span{
		Service: model.ServiceDelivery, Name: fmt.Sprintf("pipeline #%d", id),
		TraceID: traceID, SpanID: rootID, Kind: emit.KindInternal,
		Start: start, End: ts, Status: status, StatusMsg: msg,
		Attrs: emit.Attrs(
			"delivery.pipeline", id,
			"delivery.version", e.sc.Cast.DeployVersion,
		),
	})
	for i, s := range steps {
		stepStatus := emit.StatusOK
		if !s.ok {
			stepStatus = emit.StatusError
		}
		ev.spans = append(ev.spans, emit.Span{
			Service: model.ServiceDelivery, Name: s.name,
			TraceID: traceID, SpanID: e.rng.Bytes(8, "span", "pipeline", fmt.Sprint(id), s.stage),
			ParentSpanID: rootID, Kind: emit.KindInternal,
			Start: start.Add(time.Duration(i) * step), End: start.Add(time.Duration(i+1) * step),
			Status: stepStatus, StatusMsg: s.msg,
			Attrs: emit.Attrs(
				"delivery.stage", s.stage,
				"delivery.pipeline", id,
				"delivery.version", e.sc.Cast.DeployVersion,
			),
		})
	}
}

// storySpan converts a story duration into wall time for the current mapping.
func (e *engine) storySpan(at, story time.Duration) time.Duration {
	if story <= 0 {
		return 0
	}
	return e.in.Mapping.Offset(at+story) - e.in.Mapping.Offset(at)
}

// ownDomain is the mail domain of the shop itself, derived from the MTA host.
func (e *engine) ownDomain() string {
	host := e.sc.Cast.MailHost
	for i := 0; i < len(host); i++ {
		if host[i] == '.' {
			return host[i+1:]
		}
	}
	return host
}
