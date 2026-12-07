package sim

import (
	"fmt"
	"strconv"
	"time"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
)

// The shop's ordinary mail: order confirmations, password resets and ticket
// notifications. It flows through the same relay and the same MTA as the
// newsletter, and it is what gives the campaign a baseline to spike from.
//
// It also carries the second correlation signal of the incident. From Saturday
// the spool is full, so the MTA refuses new mail with "452 4.3.1 Insufficient
// system storage". The shop keeps selling, so the confirmations keep being
// attempted and keep being refused: the relay's error rate contradicts every
// dashboard that only looks at the shop, and the customer-facing consequence
// (charged, no confirmation) is exactly what nobody notices for days.
//
// The refusal is a *transient* reply. Postfix must answer 4xx when it cannot
// store a message, so an application is right to retry - which is why the shop
// stays up and nothing else breaks.

// insufficientStorage is the reply Postfix gives when the queue filesystem is
// below queue_minfree. It is a 4xx: the message is not lost, it is refused.
const insufficientStorage = "452 4.3.1 Insufficient system storage"

// txMail describes one kind of ordinary mail and who sends it.
type txMail struct {
	kind      string
	caller    string
	span      string // name of the caller's span
	sizeBytes int64
}

// transactionalKind maps a mail kind onto the caller that sends it.
//
// The helpdesk system itself is a bought product with no instrumentation, so the
// ticket acknowledgement is sent by the shop's own API, right after it posted
// the ticket: the mail is traced, the helpdesk is not.
func transactionalKind(kind string) txMail {
	switch kind {
	case model.MailOrderConfirmation:
		return txMail{kind: kind, caller: model.ServiceCheckout, span: "POST /checkout", sizeBytes: 4980}
	case model.MailPasswordReset:
		return txMail{kind: kind, caller: model.ServiceCustomer, span: "send password reset", sizeBytes: 3120}
	default:
		return txMail{kind: model.MailTicketNotification, caller: model.ServiceShopAPI, span: "POST /api/v1/support", sizeBytes: 6400}
	}
}

// transactionalMail writes one story minute of ordinary mail.
func (e *engine) transactionalMail(at time.Duration, ts time.Time, cur, prev Snapshot, ev *tickEvents) {
	minute := int64(at / time.Minute)
	stamp := strconv.FormatInt(minute, 10)

	// One confirmation per completed order, held back as a fraction until a
	// whole message is due. The restore rewinds the counter, so only movement
	// forward is an order.
	if d := cur.Orders - prev.Orders; d > 0 {
		e.pendingConfirmations += d
	}
	for e.pendingConfirmations >= 1 {
		e.pendingConfirmations--
		e.sendTransactional(at, ts, cur, ev, model.MailOrderConfirmation)
	}

	// One notification per new helpdesk ticket.
	if d := cur.Tickets - prev.Tickets; d > 0 {
		e.pendingNotifications += d
	}
	for e.pendingNotifications >= 1 {
		e.pendingNotifications--
		e.sendTransactional(at, ts, cur, ev, model.MailTicketNotification)
	}

	// Password resets are pure background: a shop this size has a few per hour,
	// and they are the mail that never stops, whatever the campaign does.
	n := poisson(0.3*e.logScale(), e.rng, "tx", stamp, "pw")
	for i := 0; i < n && i < 2; i++ {
		e.sendTransactional(at, ts, cur, ev, model.MailPasswordReset)
	}
}

// sendTransactional hands one message to the relay: an MTA-side log line, the
// relay's own warning when the send fails, the metric observation and - at the
// configured sampling rate - the caller's span with the relay's client span
// under it.
func (e *engine) sendTransactional(at time.Duration, ts time.Time, cur Snapshot, ev *tickEvents, kind string) {
	tx := transactionalKind(kind)
	seq := e.txSent
	e.txSent++

	key := func(parts ...string) []string {
		return append([]string{"tx", strconv.Itoa(seq)}, parts...)
	}
	span := e.stepSpan(at)
	queueID := e.queueID(at, 900000+seq)
	recipient := e.transactionalRecipient(tx, key)
	when := ts.Add(time.Duration(e.rng.Float(key("when")...) * float64(span)))

	// The MTA refuses new mail while the spool is full. 4xx means "try later",
	// so the relay keeps retrying and the shop keeps selling.
	rejected := cur.SpoolFull
	outcome := model.SMTPAccepted
	if rejected {
		outcome = model.SMTPRejected
	}
	ev.relayCount[kind+"|"+outcome]++

	if rejected {
		ev.logs = append(ev.logs, emit.Log{
			Service: model.ServiceMail01, Time: when, Severity: "WARN",
			Body: fmt.Sprintf("postfix/smtpd[2%03d]: NOQUEUE: reject: RCPT from mail-relay.rudisauto.ch[10.71.4.9]: %s; from=<shop@%s> to=<%s> proto=ESMTP helo=<mail-relay.rudisauto.ch>",
				e.rng.Intn(900, key("pid")...), insufficientStorage, e.sc.Cast.ShopFQDN, recipient),
			Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "queue", "rejected",
				"mail.recipient.address", recipient, "smtp.status_code", "452"),
		})
		ev.logs = append(ev.logs, emit.Log{
			Service: model.ServiceMailRelay, Time: e.atMost(when, span/20), Severity: "WARN",
			Body: fmt.Sprintf("send %s to <%s> failed: %s (will retry)", kind, recipient, insufficientStorage),
			Attrs: emit.Attrs("email.kind", kind, "mail.recipient.address", recipient,
				"smtp.status_code", "452", "retry.scheduled", true),
		})
	} else {
		ev.logs = append(ev.logs, emit.Log{
			Service: model.ServiceMail01, Time: when, Severity: "INFO",
			Body: fmt.Sprintf("postfix/qmgr[2211]: %s: from=<shop@%s> to=<%s> size=%d nrcpt=1 (queue active)",
				queueID, e.sc.Cast.ShopFQDN, recipient, tx.sizeBytes),
			Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "queue", "active",
				"mail.recipient.address", recipient, "message.size_bytes", tx.sizeBytes),
		})
		h, ok := ev.relayDur[kind]
		if !ok {
			h = emit.NewHistogram(smtpBuckets())
			ev.relayDur[kind] = h
		}
		// A 5 KB message is a fast transaction: the 3.1 MB DATA phase is what
		// takes seconds, and that is the campaign, not this.
		h.Observe(e.rng.LogNorm(0.42, 0.5, 0.05, 15, key("dur")...))
	}

	e.transactionalTrace(at, when, tx, queueID, recipient, rejected, ev)
}

// transactionalTrace emits the two spans of an ordinary mail: the caller's
// server span and the relay's client span under it. The caller's request
// succeeded - the shop does not fail just because a confirmation did not go out
// - so only the child carries the error.
func (e *engine) transactionalTrace(at time.Duration, when time.Time, tx txMail,
	queueID, recipient string, rejected bool, ev *tickEvents) {
	// Sampling keys on the message, not on the wall clock: the same run must
	// produce the same spans whatever window it is compressed into.
	tag := strconv.FormatInt(int64(at/time.Minute), 10) + "-" + strconv.Itoa(e.txSent)
	if !e.rng.Chance(e.sc.Volume.SpanSampling, "txspan", tag) {
		return
	}
	span := e.stepSpan(at)
	traceID := e.rng.Bytes(16, "trace", "tx", tag)
	callerID := e.rng.Bytes(8, "span", "tx", tag, "caller")
	spanID := e.rng.Bytes(8, "span", "tx", tag, "relay")

	// The caller's end is computed once and shared with the child, so the two
	// spans cannot disagree about where the request stopped.
	callerEnd := e.atMost(when, span/8)
	ev.spans = append(ev.spans, emit.Span{
		Service: tx.caller, Name: tx.span,
		TraceID: traceID, SpanID: callerID, Kind: emit.KindServer,
		Start: when, End: callerEnd, Status: emit.StatusOK,
		Attrs: emit.Attrs(
			"service.version", "v1.3.9",
			"messaging.email.kind", tx.kind,
		),
	})
	sub := submission{
		start:     when,
		dur:       span / 16,
		parentEnd: callerEnd,
		traceID:   traceID,
		parentID:  callerID,
		spanID:    spanID,
		queueID:   queueID,
		recipient: recipient,
		sizeBytes: tx.sizeBytes,
		kind:      tx.kind,
	}
	if rejected {
		sub.reject = insufficientStorage
	}
	ev.spans = append(ev.spans, e.submissionSpan(sub))
}

// transactionalRecipient gives the ordinary mail a plausible customer address on
// a domain that is not currently rejecting the campaign, so a confirmation is
// never confused with a newsletter recipient.
func (e *engine) transactionalRecipient(tx txMail, key func(...string) []string) string {
	return fmt.Sprintf("kunde.%05d@%s", e.rng.Intn(12000, key("cust")...),
		e.rng.Pick([]string{"sunrise.ch", "hispeed.ch", "outlook.com", "gmail.com"}, key("dom")...))
}
