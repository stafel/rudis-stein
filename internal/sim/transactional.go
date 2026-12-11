package sim

import (
	"fmt"
	"strconv"
	"strings"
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
		return txMail{kind: kind, caller: model.ServiceCustomerAccount, span: "send password reset", sizeBytes: 3120}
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
		e.accountRequest(at, ts, ev, accountAction{route: "/account/password-reset",
			status: "200", action: "password reset requested", idx: i})
		e.sendTransactional(at, ts, cur, ev, model.MailPasswordReset)
	}

	// Sign-in attempts. The account area is a real service with its own
	// endpoints, and it exports the same golden signals as the rest of the shop,
	// so "did sign-in get slower or did it start failing?" is a question the data
	// answers. Failures are a share of attempts, not a separate story: a counter
	// of failures with no denominator cannot be turned into a rate.
	logins := poisson(2.4*e.logScale(), e.rng, "tx", stamp, "login")
	for i := 0; i < logins && i < 4; i++ {
		e.loginAttempt(at, ts, ev, cur, i)
	}
}

// accountAction is one request to the account area, as the emitter sees it.
type accountAction struct {
	route  string
	status string
	action string
	// reason is set on a rejected sign-in, so the failure is not just a 401 but a
	// 401 nobody can act on.
	reason string
	idx    int
}

// loginAttempt records one sign-in: the HTTP golden signals, the attempt, and -
// when it fails - why. The failure is a *rate* only because the attempts are
// exported too, which is the difference between "sign-in broke" and "sign-in is
// down".
//
// A wrong password is background noise: shoppers mistype. What is not noise is
// the escalation while mail is broken - someone cannot reset a forgotten password
// because the reset mail never arrives, so they retry the old one - which shows
// up as `reason="reset_pending"` alongside a rising reset-request counter. That
// is the one shop-owned signal where the mail outage is visible from the
// customer side.
func (e *engine) loginAttempt(at time.Duration, ts time.Time, ev *tickEvents, cur Snapshot, idx int) {
	stamp := strconv.FormatInt(int64(at/time.Minute), 10)
	key := func(parts ...string) []string {
		return append([]string{"cust", stamp, strconv.Itoa(idx)}, parts...)
	}
	// MailNoticed is the Monday phase, when the mailboxes visibly degraded and the
	// helpdesk started hearing about it. Before that nobody blames the shop for a
	// password they cannot reset.
	failChance := 0.06
	if cur.MailNoticed {
		failChance = 0.19
	}
	e.acctLoginAttempts++
	if e.rng.Chance(failChance, key("fail")...) {
		reason := "bad_credentials"
		if e.rng.Chance(0.35, key("reason")...) {
			reason = "reset_pending"
		}
		e.acctLoginFailures++
		e.observeAccount(at, ts, ev, accountAction{route: "/account", status: "401",
			action: "login failed", reason: reason, idx: idx}, key)
		return
	}
	e.observeAccount(at, ts, ev, accountAction{route: "/account", status: "200",
		action: "login succeeded", idx: idx}, key)
}

// observeAccount records one account-area request: the semconv server pair and
// exactly one log line. One request, one line - duplicating the failure as both
// INFO and WARN made the log count double the counter, and reconciling a log with
// a metric is one of the exercises.
func (e *engine) observeAccount(at time.Duration, ts time.Time, ev *tickEvents,
	a accountAction, key func(...string) []string) {
	start := e.eventTime(at, worldStep, e.rng, "custstart", int64(at/time.Minute), strconv.Itoa(a.idx))
	ms := 3 + e.rng.Intn(60, key("ms")...)
	severity := "INFO"
	if a.status == "401" {
		// A password hash compare, then a rejection: slower than a hit, and the
		// kind of thing an attacker's credential stuffing looks like in latency.
		ms = 90 + e.rng.Intn(120, key("ms401")...)
		severity = "WARN"
	}
	end := e.atMost(start, time.Duration(ms)*time.Millisecond)
	e.observeServer(model.ServiceCustomerAccount, a.route, a.status, start, end, ev)

	user := fmt.Sprintf("kunde.%05d", e.rng.Intn(12000, key("user")...))
	body := fmt.Sprintf("customer-account: %s user=%s duration=%dms ip=10.%d.%d.%d",
		a.action, user, ms, e.rng.Intn(60, key("a")...), e.rng.Intn(250, key("b")...),
		e.rng.Intn(250, key("c")...))
	if a.reason != "" {
		body += " reason=" + a.reason
	}
	ev.logs = append(ev.logs, emit.Log{
		Service:  model.ServiceCustomerAccount,
		Time:     start,
		Severity: severity,
		Body:     body,
		Attrs: emit.Attrs("customer.action", strings.ReplaceAll(a.action, " ", "_"),
			"reason", a.reason, "duration_ms", ms, "http.route", a.route,
			"http.response.status_code", a.status, "host.name", e.sc.Cast.ShopFQDN),
	})
}

// accountRequest is the simple case: a request whose outcome is fixed.
func (e *engine) accountRequest(at time.Duration, ts time.Time, ev *tickEvents, a accountAction) {
	stamp := strconv.FormatInt(int64(at/time.Minute), 10)
	key := func(parts ...string) []string {
		return append([]string{"cust", stamp, strconv.Itoa(a.idx)}, parts...)
	}
	e.observeAccount(at, ts, ev, a, key)
	e.acctPasswordResets++
}

// sendTransactional hands one message to the relay: an MTA-side log line, the
// relay's own warning when the send fails, the metric observation and - at the
// configured sampling rate - the caller's span with the relay's client span
// under it.
//
// A refused message is not a dead end: it enters the relay's retry queue, where
// it is attempted again with backoff until it is accepted or the relay gives up.
// Every attempt carries the message id, which is what makes the loop observable
// instead of a promise in a log line.
func (e *engine) sendTransactional(at time.Duration, ts time.Time, cur Snapshot, ev *tickEvents, kind string) {
	tx := transactionalKind(kind)
	seq := e.txSent
	e.txSent++
	// The relay submits on the shop's behalf, so this is a submission in the MTA's
	// own accounting: same port, same sender, and the first thing a delivery
	// policy change breaks.
	e.relaySubmissions++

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

	messageID := e.messageID(seq, kind)
	if rejected {
		ev.logs = append(ev.logs, emit.Log{
			Service: model.ServiceMail01, Time: when, Severity: "WARN",
			Body: fmt.Sprintf("postfix/smtpd[2%03d]: NOQUEUE: reject: RCPT from mail-relay.rudisautoteile.ch[10.71.4.9]: %s; from=<shop@%s> to=<%s> proto=ESMTP helo=<mail-relay.rudisautoteile.ch>",
				e.rng.Intn(900, key("pid")...), insufficientStorage, e.sc.Cast.ShopFQDN, recipient),
			Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "queue", "rejected",
				"mail.recipient.address", recipient, "smtp.status_code", "452",
				"email.message_id", messageID),
		})
		e.relayAttempt(at, when, kind, recipient, messageID, 1, false, ev)
		// The refusal is transient, so the message waits in the relay's queue.
		e.retries = append(e.retries, retryMail{
			kind: kind, recipient: recipient, messageID: messageID,
			sizeBytes: tx.sizeBytes, attempt: 1,
			nextAt: at + relayBackoff[0],
		})
	} else {
		ev.logs = append(ev.logs, emit.Log{
			Service: model.ServiceMail01, Time: when, Severity: "INFO",
			Body: fmt.Sprintf("postfix/qmgr[2211]: %s: from=<shop@%s> to=<%s> size=%d nrcpt=1 (queue active)",
				queueID, e.sc.Cast.ShopFQDN, recipient, tx.sizeBytes),
			Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "queue", "active",
				"mail.recipient.address", recipient, "message.size_bytes", tx.sizeBytes,
				"email.message_id", messageID),
		})
		e.relayAttempt(at, when, kind, recipient, messageID, 1, true, ev)
	}

	e.transactionalTrace(at, when, tx, queueID, recipient, rejected, ev)
}

// messageID is the RFC 5322 Message-ID the relay keeps for a message across its
// attempts. It is what lets two attempts be recognised as the same message, which
// a bare recipient address cannot do.
//
// The local part names the message and its kind, never the campaign: an id built
// from the newsletter's campaign id made every order confirmation and password
// reset look like campaign mail, so a grep for `NL-2024-11` returned the whole
// relay log and dated the campaign from the first confirmation.
func (e *engine) messageID(seq int, kind string) string {
	return fmt.Sprintf("shop.%s.%s@%s", strings.ReplaceAll(kind, "_", "-"),
		hexID(e.rng.Bytes(6, "msgid", strconv.Itoa(seq))), e.sc.Cast.ShopFQDN)
}

// relayBackoff is how long the relay waits before the next attempt. It mirrors
// the MTA's own ladder closely enough that the two logs read as one incident,
// and it is short enough that a message is given up on within the story.
var relayBackoff = []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour, 4 * time.Hour}

// relayAttempt records one attempt of the relay's retry loop: the relay's own
// log line, the send-duration observation and the outcome counter.
//
// The duration is observed for refused attempts too. A histogram that only sees
// accepted mail makes a relay that rejects everything look instantaneous, which
// is the opposite of what the incident looks like.
func (e *engine) relayAttempt(at time.Duration, when time.Time, kind, recipient, messageID string,
	attempt int, accepted bool, ev *tickEvents) {
	outcome := model.SMTPRejected
	if accepted {
		outcome = model.SMTPAccepted
	}
	ev.relayCount[kind+"|"+outcome]++

	key := []string{"tx", messageID, strconv.Itoa(attempt)}
	attrs := emit.Attrs("email.kind", kind, "mail.recipient.address", recipient,
		"email.message_id", messageID, "retry.attempt", attempt)
	if accepted {
		// A 5 KB message is a fast transaction: the 3.1 MB DATA phase is what
		// takes seconds, and that is the campaign, not this.
		h, ok := ev.relayDur[kind+"|"+outcome]
		if !ok {
			h = emit.NewHistogram(smtpBuckets())
			ev.relayDur[kind+"|"+outcome] = h
		}
		h.Observe(e.rng.LogNorm(0.42, 0.5, 0.05, 15, append(key, "dur")...))
		ev.logs = append(ev.logs, emit.Log{
			Service: model.ServiceMailRelay, Time: e.atMost(when, e.stepSpan(at)/20), Severity: "INFO",
			Body: fmt.Sprintf("send %s to <%s> accepted by %s after %d attempt(s) (message %s)",
				kind, recipient, e.sc.Cast.MailHost, attempt, messageID),
			Attrs: append(attrs, emit.Attr{Key: "smtp.outcome", Val: outcome}),
		})
		return
	}

	// A refusal is answered in milliseconds: the MTA rejects at RCPT, long before
	// the DATA phase.
	h, ok := ev.relayDur[kind+"|"+outcome]
	if !ok {
		h = emit.NewHistogram(smtpBuckets())
		ev.relayDur[kind+"|"+outcome] = h
	}
	h.Observe(e.rng.LogNorm(0.05, 0.6, 0.005, 5, append(key, "dur")...))
	ev.logs = append(ev.logs, emit.Log{
		Service: model.ServiceMailRelay, Time: e.atMost(when, e.stepSpan(at)/20), Severity: "WARN",
		Body: fmt.Sprintf("send %s to <%s> failed: %s (will retry) attempt %d message %s",
			kind, recipient, insufficientStorage, attempt, messageID),
		Attrs: append(attrs,
			emit.Attr{Key: "smtp.status_code", Val: "452"},
			emit.Attr{Key: "smtp.outcome", Val: outcome},
			emit.Attr{Key: "retry.scheduled", Val: true}),
	})
}

// giveUpAttempt ends the loop for a message the relay could not deliver. A
// failure without a terminal line would leave the reader unable to tell an
// abandoned message from a retry that is still scheduled.
func (e *engine) giveUpAttempt(at time.Duration, when time.Time, kind, recipient, messageID string,
	attempt int, ev *tickEvents) {
	ev.relayCount[kind+"|"+model.SMTPRejected]++
	ev.logs = append(ev.logs, emit.Log{
		Service: model.ServiceMailRelay, Time: e.atMost(when, e.stepSpan(at)/20), Severity: "ERROR",
		Body: fmt.Sprintf("send %s to <%s> failed: %s after %d attempts, giving up (message %s)",
			kind, recipient, insufficientStorage, attempt, messageID),
		Attrs: emit.Attrs("email.kind", kind, "mail.recipient.address", recipient,
			"email.message_id", messageID, "retry.attempt", attempt,
			"smtp.status_code", "452", "smtp.outcome", model.SMTPRejected,
			"retry.scheduled", false, "retry.exhausted", true),
	})
}

// processRetries runs the relay's queue for this story minute: an attempt is made
// for every message whose backoff has expired. A message succeeds as soon as the
// MTA can store it again - which is exactly what the restart's four minutes of
// relief do - and is given up on once the attempts are exhausted.
func (e *engine) processRetries(at time.Duration, ts time.Time, cur Snapshot, ev *tickEvents) {
	if len(e.retries) == 0 {
		return
	}
	span := e.stepSpan(at)
	kept := e.retries[:0]
	for _, r := range e.retries {
		if at < r.nextAt {
			kept = append(kept, r)
			continue
		}
		r.attempt++
		spread := time.Duration(float64(span) * e.rng.Float("txretry", r.messageID, strconv.Itoa(r.attempt)))
		when := ts.Add(spread)
		if !cur.SpoolFull {
			e.relayAttempt(at, when, r.kind, r.recipient, r.messageID, r.attempt, true, ev)
			continue
		}
		if r.attempt > len(relayBackoff) {
			e.giveUpAttempt(at, when, r.kind, r.recipient, r.messageID, r.attempt, ev)
			continue
		}
		e.relayAttempt(at, when, r.kind, r.recipient, r.messageID, r.attempt, false, ev)
		r.nextAt = at + relayBackoff[r.attempt-1]
		kept = append(kept, r)
	}
	e.retries = kept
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
