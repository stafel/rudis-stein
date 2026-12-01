package sim

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/rudisstein/shop-sim/internal/clock"
	"github.com/rudisstein/shop-sim/internal/control"
	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
	"github.com/rudisstein/shop-sim/internal/rng"
	"github.com/rudisstein/shop-sim/internal/scenario"
	"github.com/rudisstein/shop-sim/internal/timeline"
)

// Input is everything the engine needs for one run.
type Input struct {
	Scenario   *scenario.Scenario
	Resolution scenario.Resolution
	Timeline   *timeline.Timeline
	Mapping    *timeline.Mapping
	Clock      *clock.Clock
	Interval   time.Duration
	Volume     float64
	Nasty      map[string]bool
	Seed       uint64
	// Control, when set, lets the run be paused from outside.
	Control *control.Control
}

// Stats reports what a run produced.
type Stats struct {
	Ticks        int
	MetricPoints int64
	Logs         int64
	Spans        int64
	Elapsed      time.Duration
}

// String renders the stats for the closing log line.
func (s Stats) String() string {
	return fmt.Sprintf("%d ticks, %d metric points, %d logs, %d spans in %s",
		s.Ticks, s.MetricPoints, s.Logs, s.Spans, s.Elapsed.Round(time.Millisecond))
}

// Run emits the whole story into the sink. Emission is strictly sequential per
// signal, because backdated samples must reach the backend in order.
func Run(ctx context.Context, in Input, sink emit.Sink) (Stats, error) {
	e := &engine{
		in:      in,
		sc:      in.Scenario,
		res:     in.Resolution,
		rng:     rng.New(in.Seed),
		world:   NewWorld(in.Scenario, in.Resolution, in.Timeline),
		clock:   in.Clock,
		volume:  in.Volume,
		nasty:   in.Nasty,
		cumHTTP: map[string]float64{},
		cumIMAP: map[string]float64{},
		workers: 1,
	}
	return e.run(ctx, sink)
}

type engine struct {
	in      Input
	sc      *scenario.Scenario
	res     scenario.Resolution
	rng     *rng.Source
	world   *World
	clock   *clock.Clock
	volume  float64
	nasty   map[string]bool
	workers int

	// cumulative counters for metrics that are derived from events
	cumHTTP map[string]float64
	cumIMAP map[string]float64

	// story-time cursors, so that every second and every minute is processed
	// exactly once regardless of how ticks are spaced
	nextSecond int
	nextMinute int

	runStart time.Time
	stats    Stats
}

// tickEvents accumulates everything produced inside one tick.
type tickEvents struct {
	httpDur     map[string]*emit.Histogram // route|status
	httpCount   map[string]float64
	httpLat     map[string]float64
	clientDur   map[string]*emit.Histogram // upstream|status
	campaignDur map[string]*emit.Histogram // outcome
	dbDur       map[string]*emit.Histogram
	imapDur     map[string]*emit.Histogram
	smtpDur     map[string]*emit.Histogram
	logs        []emit.Log
	spans       []emit.Span
}

func newTickEvents() *tickEvents {
	return &tickEvents{
		httpDur:     map[string]*emit.Histogram{},
		httpCount:   map[string]float64{},
		httpLat:     map[string]float64{},
		clientDur:   map[string]*emit.Histogram{},
		campaignDur: map[string]*emit.Histogram{},
		dbDur:       map[string]*emit.Histogram{},
		imapDur:     map[string]*emit.Histogram{},
		smtpDur:     map[string]*emit.Histogram{},
	}
}

func (e *engine) run(ctx context.Context, sink emit.Sink) (Stats, error) {
	start := time.Now()
	e.runStart = e.clock.Timestamp(0)
	ticks := e.in.Mapping.Ticks(e.in.Interval)

	for k := 0; k < ticks; k++ {
		if err := ctx.Err(); err != nil {
			return e.finish(start), err
		}
		storyEnd := e.in.Mapping.StoryAt(time.Duration(k+1) * e.in.Interval)
		if e.in.Control != nil {
			if err := e.in.Control.Wait(ctx); err != nil {
				return e.finish(start), err
			}
			e.in.Control.SetProgress(control.Progress{
				Ticks: k, Story: storyEnd, Phase: e.in.Timeline.PhaseAt(storyEnd).ID,
			})
		}
		if err := e.clock.Wait(ctx, storyEnd); err != nil {
			return e.finish(start), err
		}
		ev := newTickEvents()
		e.expandMinutes(storyEnd, ev)
		e.expandSeconds(storyEnd, ev)

		metrics := e.metrics(storyEnd, ev)
		if err := sink.Metrics(ctx, metrics); err != nil {
			return e.finish(start), err
		}
		if err := sink.Logs(ctx, ev.logs); err != nil {
			return e.finish(start), err
		}
		if err := sink.Spans(ctx, ev.spans); err != nil {
			return e.finish(start), err
		}

		e.stats.Ticks++
		e.stats.MetricPoints += int64(len(metrics))
		e.stats.Logs += int64(len(ev.logs))
		e.stats.Spans += int64(len(ev.spans))
	}
	return e.finish(start), nil
}

func (e *engine) finish(start time.Time) Stats {
	e.stats.Elapsed = time.Since(start)
	return e.stats
}

// ---------------------------------------------------------------------------
// event generation
// ---------------------------------------------------------------------------

// expandMinutes emits the minute-granular events: mail queue activity, retries,
// helpdesk tickets and lifecycle lines. Minute granularity is exactly the
// integrator's resolution, so no event is invented between two states.
func (e *engine) expandMinutes(storyEnd time.Duration, ev *tickEvents) {
	for time.Duration(e.nextMinute)*worldStep < storyEnd {
		m := e.nextMinute
		e.nextMinute++
		at := time.Duration(m) * worldStep
		if !e.active(at) {
			// Collapsed idle phases advance world state but emit nothing. Walking
			// them here would turn the weekend into 2580 minutes of retry lines.
			continue
		}
		cur := e.world.At(at)
		prev := e.world.At(at - worldStep)
		ts := e.clock.Timestamp(at)

		e.mailLogs(at, ts, cur, prev, ev)
		e.ticketLogs(at, ts, cur, prev, ev)
		e.lifecycleLogs(at, ts, cur, ev)
	}
}

// expandSeconds emits second-granular events: shop requests, their traces and
// access logs, plus IMAP command observations.
func (e *engine) expandSeconds(storyEnd time.Duration, ev *tickEvents) {
	for time.Duration(e.nextSecond)*time.Second < storyEnd {
		sec := e.nextSecond
		e.nextSecond++
		at := time.Duration(sec) * time.Second
		if !e.active(at) {
			continue
		}
		e.requestEvents(at, ev)
		e.imapEvents(at, ev)
	}
}

func (e *engine) requestEvents(at time.Duration, ev *tickEvents) {
	snap := e.world.At(at)
	sec := int64(at / time.Second)
	key := func(parts ...string) []string {
		return append([]string{"http", strconv.FormatInt(sec, 10)}, parts...)
	}

	mean := e.sc.Volume.BaselineRPS * e.volume * snap.ShopLoad
	n := poisson(mean, e.rng, key("n")...)
	if n == 0 {
		return
	}
	routes := model.Routes()

	for j := 0; j < n; j++ {
		idx := strconv.Itoa(j)
		route := routes[e.rng.Intn(len(routes), append(key(idx), "route")...)]
		method := "GET"
		switch route {
		case "/cart", "/checkout", "/api/v1/orders":
			method = "POST"
		}

		var status string
		switch {
		case !snap.ShopUp:
			// A dead shop answers 5xx for everything except a handful of static hits.
			if e.rng.Chance(0.03, append(key(idx), "static")...) {
				status = "301"
			} else {
				status = "500"
			}
		default:
			switch r := e.rng.Float(append(key(idx), "status")...); {
			case r < 0.002:
				status = "500"
			case r < 0.05:
				status = "404"
			case r < 0.16:
				status = "301"
			default:
				status = "200"
			}
		}

		latency := e.rng.LogNorm(0.085, 0.55, 0.004, 30, append(key(idx), "lat")...)
		if route == "/checkout" || route == "/api/v1/orders" {
			latency *= 2.4
		}
		latency *= snap.ShopLatency
		if status == "500" {
			latency *= 1.3
		}

		seriesKey := route + "|" + status
		h, ok := ev.httpDur[seriesKey]
		if !ok {
			h = emit.NewHistogram(httpBuckets())
			ev.httpDur[seriesKey] = h
		}
		h.Observe(latency)
		ev.httpCount[seriesKey]++
		ev.httpLat[seriesKey] += latency

		// access log: one line per request, ERROR on 5xx
		sev := "INFO"
		if status == "500" {
			sev = "ERROR"
		}
		ev.logs = append(ev.logs, emit.Log{
			Service:  model.ServiceShopWeb,
			Time:     e.eventTime(at, e.rng, "req", sec, idx),
			Severity: sev,
			Body: fmt.Sprintf("%s %s HTTP/1.1\" %s %dms ua=%q",
				method, route, status, int(latency*1000), userAgent(e.rng, sec, idx)),
			Attrs: emit.Attrs(
				"http.request.method", method,
				"http.route", route,
				"http.response.status_code", status,
				"url.path", route,
				"duration_ms", int(latency*1000),
				"server.address", e.sc.Cast.ShopFQDN,
			),
		})

		if e.nasty["spam"] && e.rng.Chance(0.5, append(key(idx), "spam")...) {
			ev.logs = append(ev.logs, emit.Log{
				Service: model.ServiceShopWeb, Time: e.eventTime(at, e.rng, "spam", sec, idx),
				Severity: "DEBUG",
				Body: fmt.Sprintf("middleware: request pipeline stage=%s cache=%s session=%s pool_wait_us=%d route=%s",
					stageName(e.rng, sec, idx), cacheState(e.rng, sec, idx), sessionState(e.rng, sec, idx),
					e.rng.Intn(9000, "spam", strconv.FormatInt(sec, 10), idx), route),
				Attrs: emit.Attrs("log.source", "middleware", "http.route", route),
			})
		}

		// traces
		traceID := e.rng.Bytes(16, "trace", strconv.FormatInt(sec, 10), idx)
		if !e.rng.Chance(e.sc.Volume.SpanSampling, append(key(idx), "sampled")...) {
			continue
		}
		start := e.eventTime(at, e.rng, "span", sec, idx)
		end := start.Add(time.Duration(latency * float64(time.Second)))
		rootID := e.rng.Bytes(8, "span", strconv.FormatInt(sec, 10), idx, "root")

		rootAttrs := emit.Attrs(
			"http.request.method", method,
			"http.route", route,
			"http.response.status_code", status,
			"url.path", route,
			"server.address", e.sc.Cast.ShopFQDN,
			"service.version", "v1.3.9",
		)
		root := emit.Span{
			Service: model.ServiceShopWeb, Name: method + " " + route,
			TraceID: traceID, SpanID: rootID, Kind: emit.KindServer,
			Start: start, End: end, Attrs: rootAttrs,
		}
		if status == "500" {
			root.Status = emit.StatusError
			root.StatusMsg = "HTTP 500"
		} else {
			root.Status = emit.StatusOK
		}
		ev.spans = append(ev.spans, root)

		if status == "500" {
			ev.logs = append(ev.logs, emit.Log{
				Service:  model.ServiceShopAPI,
				Time:     start.Add(time.Duration(latency*300) * time.Millisecond),
				Severity: "ERROR",
				Body:     panicLine(snap, e.rng, sec, idx),
				Attrs: emit.Attrs(
					"http.route", route,
					"error.type", "PanicError",
					"service.version", "v1.3.9",
				),
				TraceID: traceID, SpanID: rootID,
			})
			if e.nasty["uncorrelated"] {
				ev.logs[len(ev.logs)-1].TraceID = nil
				ev.logs[len(ev.logs)-1].SpanID = nil
			}
		}

		// one client span on shop-api, one on postgres
		apiStart := start.Add(time.Duration(latency * 100 * float64(time.Millisecond)))
		apiID := e.rng.Bytes(8, "span", strconv.FormatInt(sec, 10), idx, "api")
		ev.spans = append(ev.spans, emit.Span{
			Service: model.ServiceShopAPI, Name: "handle " + route,
			TraceID: traceID, SpanID: apiID, ParentSpanID: rootID,
			Kind: emit.KindServer, Start: apiStart,
			End:    end.Add(-time.Duration(latency * 60 * float64(time.Millisecond))),
			Status: root.Status, StatusMsg: root.StatusMsg,
			Attrs: emit.Attrs("http.route", route, "service.version", "v1.3.9"),
		})
		if e.rng.Chance(0.6, append(key(idx), "db")...) {
			dbStart := apiStart.Add(time.Duration(latency * 40 * float64(time.Millisecond)))
			dbEnd := dbStart.Add(time.Duration(latency * 210 * float64(time.Millisecond)))
			ev.spans = append(ev.spans, emit.Span{
				Service: model.ServicePostgres, Name: "SELECT orders",
				TraceID: traceID, SpanID: e.rng.Bytes(8, "span", strconv.FormatInt(sec, 10), idx, "db"),
				ParentSpanID: apiID, Kind: emit.KindClient,
				Start: dbStart, End: dbEnd, Status: root.Status,
				Attrs: emit.Attrs("db.system", "postgresql", "db.operation.name", "SELECT"),
			})
			upstream := []string{"catalog", "cart", "postgres"}[e.rng.Intn(3, append(key(idx), "up")...)]
			slo := curStatus(status)
			ck := upstream + "|" + slo
			ch, ok := ev.clientDur[ck]
			if !ok {
				ch = emit.NewHistogram(httpBuckets())
				ev.clientDur[ck] = ch
			}
			ch.Observe(dbEnd.Sub(apiStart).Seconds())

			op := []string{"SELECT", "SELECT", "SELECT", "UPDATE", "INSERT", "BEGIN"}[e.rng.Intn(6, append(key(idx), "op")...)]
			h, ok := ev.dbDur[op]
			if !ok {
				h = emit.NewHistogram(dbBuckets())
				ev.dbDur[op] = h
			}
			h.Observe(dbEnd.Sub(dbStart).Seconds())
		}
	}
}

// mailLogs writes the MTA's own view: terse, vendor style, no trace ids.
func (e *engine) mailLogs(at time.Duration, ts time.Time, cur, prev Snapshot, ev *tickEvents) {
	m := model.ServiceMail01

	// Messages handed to the MTA: one "queued as" line per new message. The
	// recipient address is here (and only here) - a student who greps for it
	// finds the disclosure in the default variant.
	if d := cur.Sends - prev.Sends; d >= 1 {
		for i := 0; i < int(d) && i < int(400*e.logScale()); i++ {
			seq := int(prev.Sends) + i
			addr, domain := e.recipient(seq)
			id := e.messageID(at, seq)
			ev.logs = append(ev.logs, emit.Log{
				Service: m, Time: e.eventTime(at, e.rng, "queue", int64(at/time.Minute), strconv.Itoa(i)),
				Severity: "INFO",
				Body: fmt.Sprintf("postfix/qmgr[2211]: %03X%04X: from=<%s> to=<%s> size=%d nrcpt=1 (queue active)",
					e.sc.Cast.NewsletterID, seq, "newsletter@"+e.sc.Cast.ShopFQDN, addr, e.sc.Cast.MessageBytes),
				Attrs: emit.Attrs(
					"queue", "active",
					"mail.message_id", e.sc.Cast.NewsletterID,
					"mail.recipient.address", addr,
					"mail.recipient.domain", domain,
					"message.size_bytes", e.sc.Cast.MessageBytes,
					"host.name", e.sc.Cast.MailHost,
				),
			})
			// One SMTP transaction per recipient, ~4s for a 3.1 MB DATA phase.
			outcome := "ok"
			if seq < e.sc.Cast.BlockedRecipients && e.res.Axes.MTAFault != scenario.MTAFaultNone {
				outcome = "blocked"
			}
			dur := e.rng.LogNorm(4.1, 0.35, 0.8, 60, "smtp", strconv.Itoa(seq), "dur")
			ch, ok := ev.campaignDur[outcome]
			if !ok {
				ch = emit.NewHistogram(smtpBuckets())
				ev.campaignDur[outcome] = ch
			}
			ch.Observe(dur)
			_ = id
		}
	}

	// Permanent rejections, on the retry ladder.
	if d := cur.PermanentErrors - prev.PermanentErrors; d >= 1 {
		// --volume also thins the MTA log storm, otherwise the "small" profile
		// would still ship a few hundred thousand retry lines.
		lines := int(math.Min(d, 300*e.logScale()))
		for i := 0; i < lines; i++ {
			domain := e.world.DomainName(domainBlockA)
			if e.rng.Chance(0.4, "mta", "dom", strconv.FormatInt(int64(at/time.Minute), 10), strconv.Itoa(i)) {
				domain = e.world.DomainName(domainBlockB)
			}
			outcome := "deferred"
			sev := "WARN"
			switch e.res.Axes.MTAFault {
			case scenario.MTAFaultBounceAfter5xx:
				outcome = "bounced"
				sev = "INFO"
			case scenario.MTAFaultRetryOn550:
				outcome = "deferred"
			}
			ev.logs = append(ev.logs, emit.Log{
				Service: m, Time: e.eventTime(at, e.rng, "550", int64(at/time.Minute), strconv.Itoa(i)),
				Severity: sev,
				Body: fmt.Sprintf("smtp[4F2A1B]: to=<kunde@%s>, relay=%s[%s]:25, delay=%s, status=%s (host %s[%s] said: 550 5.7.1 SPAM filter has blocked this source IP (in reply to MAIL FROM command))",
					domain, domain, mxIP(e.rng, domain), ladderDelay(e.rng, at), outcome, domain, mxIP(e.rng, domain)),
				Attrs: emit.Attrs(
					"queue", "deferred",
					"smtp.status", outcome,
					"remote.domain", domain,
					"host.name", e.sc.Cast.MailHost,
				),
			})
		}
	}

	// Local delivery starving.
	if cur.LocalBlocked && !prev.LocalBlocked {
		ev.logs = append(ev.logs, emit.Log{
			Service: m, Time: ts, Severity: "ERROR",
			Body:  fmt.Sprintf("local[3312]: fatal: %s: No space left on device", e.sc.Cast.MailHost),
			Attrs: emit.Attrs("queue", "local", "host.name", e.sc.Cast.MailHost),
		})
		for _, box := range e.sc.Cast.LocalMailboxes {
			ev.logs = append(ev.logs, emit.Log{
				Service: m, Time: ts, Severity: "WARN",
				Body:  fmt.Sprintf("local[3312]: to=<%s>, status=deferred (writing message: No space left on device)", box),
				Attrs: emit.Attrs("queue", "local", "mailbox", box, "host.name", e.sc.Cast.MailHost),
			})
		}
	}
}

func (e *engine) ticketLogs(at time.Duration, ts time.Time, cur, prev Snapshot, ev *tickEvents) {
	d := cur.Tickets - prev.Tickets
	if d < 1 {
		return
	}
	n := int(math.Min(d, 40))
	for i := 0; i < n; i++ {
		id := 4400 + int(cur.Tickets) - i
		body, sev, attrs := ticketBody(e.rng, cur, at, id)
		ev.logs = append(ev.logs, emit.Log{
			Service: model.ServiceTicketing, Time: ts, Severity: sev, Body: body, Attrs: attrs,
		})
	}
}

func ticketBody(r *rng.Source, snap Snapshot, at time.Duration, id int) (string, string, []emit.Attr) {
	switch {
	case !snap.ShopUp:
		return fmt.Sprintf("Ticket #%d: Onlineshop nicht erreichbar, Kunde kann Bestellung nicht abschliessen", id),
			"ERROR", emit.Attrs("ticket.id", id, "ticket.channel", "email", "ticket.priority", "critical")
	case snap.LocalBlocked:
		return fmt.Sprintf("Ticket #%d: E-Mail-Client reagiert nicht, Postfach seit Samstag ohne neue Mails", id),
			"ERROR", emit.Attrs("ticket.id", id, "ticket.channel", "phone", "ticket.priority", "high")
	default:
		return fmt.Sprintf("Ticket #%d: Frage zu Bestellung", id),
			"INFO", emit.Attrs("ticket.id", id, "ticket.channel", "email", "ticket.priority", "low")
	}
}

// lifecycleLogs writes the handful of lines that mark turning points: deploy,
// restart, the destructive command, the restore.
func (e *engine) lifecycleLogs(at time.Duration, ts time.Time, cur Snapshot, ev *tickEvents) {
	if e.nasty["noisy-events"] {
		// Deliberately removes the markers that make the story easy to follow.
		return
	}
	phase := cur.Phase
	add := func(svc, sev, body string, attrs []emit.Attr) {
		ev.logs = append(ev.logs, emit.Log{Service: svc, Time: ts, Severity: sev, Body: body, Attrs: attrs})
	}

	switch phase {
	case "deploy":
		if at == e.world.phaseStart("deploy") {
			add(model.ServiceDelivery, "INFO",
				fmt.Sprintf("Deployed newsletter-worker %s to production (commit 9f1c2ab, artifact kept: no)", e.sc.Cast.DeployVersion),
				emit.Attrs("deployment.version", e.sc.Cast.DeployVersion, "deployment.environment", "production"))
			add(model.ServiceNewsletter, "INFO",
				fmt.Sprintf("Test send to self: OK (1 recipient in 4.2s, %d bytes)", e.sc.Cast.MessageBytes),
				emit.Attrs("newsletter.test", true, "newsletter.recipients", 1))
		}
	case "campaign":
		if at == e.world.phaseStart("campaign") {
			add(model.ServiceNewsletter, "INFO",
				fmt.Sprintf("Campaign %s started: %d recipients, one message of %d bytes",
					e.sc.Cast.NewsletterID, e.sc.Cast.Subscribers, e.sc.Cast.MessageBytes),
				emit.Attrs("newsletter.id", e.sc.Cast.NewsletterID,
					"newsletter.recipients", e.sc.Cast.Subscribers,
					"newsletter.mode", e.res.Axes.RecipientDisclosure))
			if e.res.Axes.RecipientDisclosure == scenario.DisclosureToField {
				add(model.ServiceNewsletter, "WARN",
					fmt.Sprintf("building To: header with %d addresses (%d bytes)",
						e.sc.Cast.Subscribers, headerBytes(e.sc.Cast.Subscribers)),
					emit.Attrs("newsletter.header_bytes", headerBytes(e.sc.Cast.Subscribers),
						"newsletter.mode", scenario.DisclosureToField))
			}
		}
	case "cab-detection":
		if at == e.world.phaseStart("cab-detection") {
			add(model.ServiceMail01, "INFO",
				"Mail von externer Adresse an <security@rudisauto.ch>: Newsletter-Verteiler offengelegt (gesendet Montagabend)",
				emit.Attrs("mailbox", "security@rudisauto.ch", "mail.direction", "inbound"))
			add(model.ServiceTicketing, "WARN",
				"CAB: Datenschutzvorfall bestätigt, Änderung rückgängig machen, Entwickler aufgeschaltet",
				emit.Attrs("ticket.channel", "cab", "ticket.priority", "critical"))
		}
	case "mta-restart":
		if at == e.world.phaseStart("mta-restart") {
			add(model.ServiceMail01, "WARN", "master: restart requested by operator (systemctl restart postfix dovecot)",
				emit.Attrs("host.name", e.sc.Cast.MailHost, "process.command", "systemctl restart postfix"))
			add(model.ServiceMail01, "INFO", "postfix/qmgr: queue re-read, 8 deferred messages active",
				emit.Attrs("queue", "deferred", "host.name", e.sc.Cast.MailHost))
		}
	case "db-command":
		if at == e.world.phaseStart("db-command") {
			switch e.res.Axes.OperatorAction {
			case scenario.OperatorDBDelete:
				desc := "DELETE FROM newsletter_recipients WHERE campaign = 'NL-2024-11';"
				add(model.ServicePostgres, "WARN",
					fmt.Sprintf("AUDIT statement executed by developer@bastion: %s", desc),
					emit.Attrs("db.statement", desc, "db.user", "developer", "audit.source", "bastion"))
				add(model.ServiceShopAPI, "ERROR",
					"FATAL: terminating connection due to administrator command (pq: syntax error at or near \"WHERE\")",
					emit.Attrs("db.system", "postgresql", "error.type", "FatalError"))
			case scenario.OperatorFeatureFlag:
				desc := "UPDATE feature_flag SET enabled = false WHERE name = 'newsletter';"
				add(model.ServicePostgres, "INFO",
					fmt.Sprintf("AUDIT statement executed by developer@bastion: %s", desc),
					emit.Attrs("db.statement", desc, "db.user", "developer", "audit.source", "bastion"))
				add(model.ServiceNewsletter, "INFO", "newsletter feature disabled via flag, no restart needed",
					emit.Attrs("feature_flag", "newsletter", "feature_flag.enabled", false))
			}
		}
	case "outage-noticed":
		if at == e.world.phaseStart("outage-noticed") {
			add(model.ServiceDelivery, "ERROR",
				fmt.Sprintf("build failed: no artifact for %s, artifact retention expired, rollback not possible", e.sc.Cast.PreviousVersion),
				emit.Attrs("delivery.stage", "build", "delivery.version", e.sc.Cast.PreviousVersion))
		}
	case "restore":
		start := e.world.phaseStart("restore")
		switch at {
		case start:
			add(model.ServicePostgres, "WARN",
				fmt.Sprintf("Restore from backup %s started (pg_restore, 42 GB)", e.sc.Cast.BackupLabel),
				emit.Attrs("backup.label", e.sc.Cast.BackupLabel))
		case start + 40*time.Minute:
			add(model.ServiceShopWeb, "INFO", "Onlineshop wieder erreichbar, Datenstand Freitagabend",
				emit.Attrs("deployment.version", e.sc.Cast.PreviousVersion))
			add(model.ServiceCheckout, "WARN", "Bestellungen seit Freitag 19:40 nicht vorhanden (Datenverlust möglich)",
				emit.Attrs("data.loss.window", "2024-11-29T19:40..2024-12-04T12:17"))
		}
	}

	// A crash-looping shop-api keeps logging while it is down.
	if !cur.ShopUp && (at%time.Minute)%5 == 0 {
		add(model.ServiceShopAPI, "ERROR", panicText(e.rng, at), emit.Attrs("error.type", "PanicError"))
	}
}

func (e *engine) imapEvents(at time.Duration, ev *tickEvents) {
	snap := e.world.At(at)
	sec := int64(at / time.Second)
	// IMAP clients poll every few seconds; mail01 is untraced, so this is the
	// only trace of mailbox activity the students get.
	n := e.rng.Intn(3) + 1
	commands := []string{"FETCH", "FETCH", "FETCH", "SELECT", "LIST", "NOOP"}
	for i := 0; i < n; i++ {
		cmd := commands[e.rng.Intn(len(commands), "imap", strconv.FormatInt(sec, 10), strconv.Itoa(i), "cmd")]
		latency := e.rng.LogNorm(0.07, 0.5, 0.002, 60, "imap", strconv.FormatInt(sec, 10), strconv.Itoa(i), "lat") * snap.IMAPLatency
		h, ok := ev.imapDur[cmd]
		if !ok {
			h = emit.NewHistogram(imapBuckets())
			ev.imapDur[cmd] = h
		}
		h.Observe(latency)
		e.cumIMAP[cmd]++
	}
}

// ---------------------------------------------------------------------------
// metrics
// ---------------------------------------------------------------------------

func (e *engine) metrics(story time.Duration, ev *tickEvents) []emit.Metric {
	cur := e.world.At(story)
	ts := e.clock.Timestamp(story)
	out := make([]emit.Metric, 0, 128)

	// --- HTTP -----------------------------------------------------------------
	for _, key := range sortedKeys(ev.httpDur) {
		route, status, _ := cut3(key)
		out = append(out, emit.Metric{
			Service: model.ServiceShopWeb, Name: "http.server.request.duration",
			Unit: "s", Instrument: model.Histogram,
			Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs: map[string]string{
				"http.route": route, "http.response.status_code": status,
				"http.request.method": methodForRoute(route),
				"server.address":      e.sc.Cast.ShopFQDN,
			},
			Histogram: ev.httpDur[key],
		})
	}
	for _, key := range sortedKeys(ev.httpCount) {
		route, status, _ := cut3(key)
		e.cumHTTP[key] += ev.httpCount[key]
		out = append(out, emit.Metric{
			Service: model.ServiceShopWeb, Name: "http.server.request.count",
			Unit: "{request}", Instrument: model.Counter,
			Time: ts, Start: e.runStart, Value: e.cumHTTP[key],
			Attrs: map[string]string{"http.route": route, "http.response.status_code": status},
		})
	}

	for _, key := range sortedKeys(ev.clientDur) {
		upstream, _, _ := cut3(key)
		out = append(out, emit.Metric{
			Service: model.ServiceShopAPI, Name: "http.client.request.duration",
			Unit: "s", Instrument: model.Histogram, Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs:     map[string]string{"server.address": upstream + ".internal"},
			Histogram: ev.clientDur[key],
		})
	}
	for _, outcome := range sortedKeys(ev.campaignDur) {
		out = append(out, emit.Metric{
			Service: model.ServiceNewsletter, Name: "newsletter.campaign.duration",
			Unit: "s", Instrument: model.Histogram, Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs:     map[string]string{"outcome": outcome, "newsletter.id": e.sc.Cast.NewsletterID},
			Histogram: ev.campaignDur[outcome],
		})
	}

	if e.nasty["cardinality"] {
		// The cardinality bomb: one series per request, labelled with the request id.
		// Cheap to write, expensive to store, and a good lesson in label hygiene.
		for _, sp := range ev.spans {
			if sp.Kind != emit.KindServer || sp.Service != model.ServiceShopWeb {
				continue
			}
			out = append(out, emit.Metric{
				Service: model.ServiceShopWeb, Name: "shop.request.info", Unit: "{request}",
				Instrument: model.Gauge, Time: ts, Value: 1,
				Attrs: map[string]string{"request_id": hexID(sp.TraceID), "http.route": attrValue(sp.Attrs, "http.route")},
			})
		}
	}

	// --- database -------------------------------------------------------------
	for _, op := range sortedKeys(ev.dbDur) {
		out = append(out, emit.Metric{
			Service: model.ServicePostgres, Name: "db.client.query.duration",
			Unit: "s", Instrument: model.Histogram, Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs:     map[string]string{"db.operation.name": op, "db.system": "postgresql"},
			Histogram: ev.dbDur[op],
		})
	}
	poolMax := 40.0
	used := math.Min(poolMax, float64(cur.QueueActive)/40+6)
	if !cur.ShopUp {
		used = poolMax // the pool is exhausted while the API crash-loops
	}
	out = append(out,
		emit.Metric{Service: model.ServicePostgres, Name: "db.client.connections.usage", Unit: "{connection}",
			Instrument: model.Gauge, Time: ts, Value: used,
			Attrs: map[string]string{"state": "used", "db.system": "postgresql"}},
		emit.Metric{Service: model.ServicePostgres, Name: "db.client.connections.usage", Unit: "{connection}",
			Instrument: model.Gauge, Time: ts, Value: poolMax - used,
			Attrs: map[string]string{"state": "idle", "db.system": "postgresql"}},
	)

	// --- business -------------------------------------------------------------
	out = append(out,
		emit.Metric{Service: model.ServiceCheckout, Name: "shop.orders.completed", Unit: "{order}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: cur.Orders,
			Attrs: map[string]string{"channel": "web"}},
		emit.Metric{Service: model.ServiceCheckout, Name: "shop.revenue.total", Unit: "CHF",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: cur.Revenue,
			Attrs: map[string]string{"currency": "CHF"}},
		emit.Metric{Service: model.ServiceCart, Name: "shop.cart.abandoned", Unit: "{cart}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: cur.CartsAbandoned,
			Attrs: map[string]string{"reason": "checkout_failed"}},
	)

	// --- newsletter -----------------------------------------------------------
	outcomes := []struct {
		name  string
		value float64
	}{
		{"sent", cur.Recipients[recipSent]},
		{"blocked", cur.Recipients[recipBlocked]},
		{"delivered", cur.Recipients[recipDelivered]},
		{"bounced", cur.Recipients[recipBounced]},
		{"pending", cur.Recipients[recipPending]},
	}
	for _, o := range outcomes {
		out = append(out, emit.Metric{
			Service: model.ServiceNewsletter, Name: "newsletter.recipients", Unit: "{recipient}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: o.value,
			Attrs: map[string]string{"outcome": o.name, "newsletter.id": e.sc.Cast.NewsletterID},
		})
	}

	// --- MTA ------------------------------------------------------------------
	out = append(out,
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.messages", Unit: "{message}",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.QueueActive),
			Attrs: map[string]string{"queue": "active", "host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.messages_deferred", Unit: "{message}",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.QueueDeferred),
			Attrs: map[string]string{"queue": "deferred", "host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.queue_bytes", Unit: "By",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.QueueActive+cur.QueueDeferred) * float64(e.sc.Cast.MessageBytes),
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.spool_used_bytes", Unit: "By",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.SpoolUsed),
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost, "spool": "/var/spool/postfix"}},
	)

	// attempts and results, cumulative per domain
	domainNames := [numDomains]string{
		domainOther:  "other",
		domainBlockA: e.world.DomainName(domainBlockA),
		domainBlockB: e.world.DomainName(domainBlockB),
		domainOwn:    e.world.DomainName(domainOwn),
	}
	classNames := [numClasses]string{classPermanent: "permanent", classTransient: "transient"}
	codeNames := [numClasses][numCodes]string{
		classPermanent: {"250", "550"},
		classTransient: {"250", "450"},
	}
	for d := 0; d < numDomains; d++ {
		for c := 0; c < numClasses; c++ {
			for k := 0; k < numCodes; k++ {
				v := cur.Attempts[d][c][k]
				if v == 0 {
					continue
				}
				out = append(out, emit.Metric{
					Service: model.ServiceMail01, Name: "smtp.delivery.attempts_total", Unit: "{attempt}",
					Instrument: model.Counter, Time: ts, Start: e.runStart, Value: v,
					Attrs: map[string]string{
						"remote.domain": domainNames[d],
						"class":         classNames[c],
						"code":          codeNames[c][k],
					},
				})
			}
		}
	}
	for d := 0; d < numDomains; d++ {
		if v := cur.Delivered[d]; v > 0 {
			out = append(out, emit.Metric{
				Service: model.ServiceMail01, Name: "smtp.delivery.result_total", Unit: "{message}",
				Instrument: model.Counter, Time: ts, Start: e.runStart, Value: v,
				Attrs: map[string]string{"outcome": "delivered", "remote.domain": domainNames[d]},
			})
		}
		if v := cur.Deferred[d]; v > 0 {
			out = append(out, emit.Metric{
				Service: model.ServiceMail01, Name: "smtp.delivery.result_total", Unit: "{message}",
				Instrument: model.Counter, Time: ts, Start: e.runStart, Value: v,
				Attrs: map[string]string{"outcome": "deferred", "remote.domain": domainNames[d]},
			})
		}
		if v := cur.Bounced[d]; v > 0 {
			out = append(out, emit.Metric{
				Service: model.ServiceMail01, Name: "smtp.delivery.result_total", Unit: "{message}",
				Instrument: model.Counter, Time: ts, Start: e.runStart, Value: v,
				Attrs: map[string]string{"outcome": "bounced", "remote.domain": domainNames[d]},
			})
		}
	}

	// --- IMAP -----------------------------------------------------------------
	for _, cmd := range sortedKeys(ev.imapDur) {
		out = append(out, emit.Metric{
			Service: model.ServiceMail01, Name: "dovecot.imap.command.duration", Unit: "s",
			Instrument: model.Histogram, Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs:     map[string]string{"command": cmd, "host.name": e.sc.Cast.MailHost},
			Histogram: ev.imapDur[cmd],
		})
	}
	totalIMAP := 0.0
	for _, v := range e.cumIMAP {
		totalIMAP += v
	}
	out = append(out, emit.Metric{
		Service: model.ServiceMail01, Name: "dovecot.imap.login.failures", Unit: "{failure}",
		Instrument: model.Counter, Time: ts, Start: e.runStart,
		Value: totalIMAP * cur.LoginFailure,
		Attrs: map[string]string{"host.name": e.sc.Cast.MailHost},
	})

	// --- node -----------------------------------------------------------------
	out = append(out,
		emit.Metric{Service: model.ServiceMail01, Name: "node_filesystem_avail_bytes", Unit: "By",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.FilesystemAvail),
			Attrs: map[string]string{"mountpoint": "/var/spool", "device": "/dev/vdb1"}},
		emit.Metric{Service: model.ServiceMail01, Name: "process_open_fds", Unit: "{file_descriptor}",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.FDLimit),
			Attrs: map[string]string{"process": "postfix/qmgr"}},
		emit.Metric{Service: model.ServiceMail01, Name: "node_cpu_seconds_total", Unit: "s",
			Instrument: model.Counter, Time: ts, Start: e.runStart,
			Value: cur.CPULoad * story.Seconds(), // story time, so the counter is mode independent
			Attrs: map[string]string{"mode": "user"}},
	)

	return out
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func (e *engine) eventTime(at time.Duration, r *rng.Source, kind string, sec int64, idx string) time.Time {
	base := e.clock.Timestamp(at)
	offset := time.Duration(r.Float("offset", kind, strconv.FormatInt(sec, 10), idx) * float64(worldStep-time.Second))
	return base.Add(offset)
}

// active reports whether signals are emitted at the story instant.
func (e *engine) active(at time.Duration) bool {
	seg, _ := e.in.Timeline.SegmentAt(at)
	return seg.Active()
}

// logScale keeps the per-minute caps meaningful when --volume is low.
func (e *engine) logScale() float64 { return math.Max(0.05, e.volume) }

func (e *engine) messageID(at time.Duration, seq int) string {
	return fmt.Sprintf("%06X%04X", int64(at/time.Minute)%0xFFFFFF, seq%0xFFFF)
}

// recipient derives a stable identity for the n-th newsletter recipient. The
// first Blocked recipients are the ones on the domains that answer 550.
func (e *engine) recipient(n int) (address, domain string) {
	cast := e.sc.Cast
	if n < cast.BlockedRecipients {
		domains := cast.BlockedDomains
		if len(domains) == 0 {
			domains = []string{"gmx.ch"}
		}
		domain = domains[n%len(domains)]
	} else if e.rng.Chance(0.15, "rcpt", strconv.Itoa(n), "own") {
		domain = e.sc.Cast.MailHost[len("mail01."):]
	} else {
		ext := cast.ExternalDomains
		blocked := map[string]bool{}
		for _, d := range cast.BlockedDomains {
			blocked[d] = true
		}
		var allowed []string
		for _, d := range ext {
			if !blocked[d] {
				allowed = append(allowed, d)
			}
		}
		if len(allowed) == 0 {
			allowed = ext
		}
		if len(allowed) == 0 {
			allowed = []string{"example.ch"}
		}
		domain = allowed[e.rng.Intn(len(allowed), "rcpt", strconv.Itoa(n), "domain")]
	}
	return fmt.Sprintf("kunde.%05d@%s", n, domain), domain
}

func poisson(mean float64, r *rng.Source, parts ...string) int {
	if mean <= 0 {
		return 0
	}
	if mean > 30 {
		return int(r.Norm(mean, math.Sqrt(mean), 0, mean*3, parts...))
	}
	l := math.Exp(-mean)
	k := 0
	p := 1.0
	for {
		k++
		p *= 1 - r.Float(append(parts, "u", strconv.Itoa(k))...)
		if p <= l || k > 400 {
			return k - 1
		}
	}
}

func hexID(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&0xf])
	}
	return string(out)
}

func attrValue(attrs []emit.Attr, key string) string {
	for _, a := range attrs {
		if a.Key == key {
			if s, ok := a.Val.(string); ok {
				return s
			}
		}
	}
	return ""
}

func stageName(r *rng.Source, sec int64, idx string) string {
	return []string{"auth", "routing", "render", "persist"}[r.Intn(4, "stage", strconv.FormatInt(sec, 10), idx)]
}

func cacheState(r *rng.Source, sec int64, idx string) string {
	return []string{"hit", "miss", "stale"}[r.Intn(3, "cache", strconv.FormatInt(sec, 10), idx)]
}

func sessionState(r *rng.Source, sec int64, idx string) string {
	return []string{"new", "resumed", "expired"}[r.Intn(3, "session", strconv.FormatInt(sec, 10), idx)]
}

func smtpBuckets() []float64 {
	return []float64{0.1, 0.25, 0.5, 1, 2, 3, 5, 8, 13, 21, 34, 60}
}

// curStatus maps an HTTP status to the coarse bucket used in latency labels.
func curStatus(status string) string {
	switch status {
	case "500":
		return "5xx"
	case "404":
		return "4xx"
	default:
		return "2xx"
	}
}

func httpBuckets() []float64 {
	return []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 10}
}

func dbBuckets() []float64 {
	return []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}
}

func imapBuckets() []float64 {
	return []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}
}

func methodForRoute(route string) string {
	switch route {
	case "/cart", "/checkout", "/api/v1/orders":
		return "POST"
	}
	return "GET"
}

func cut3(key string) (string, string, string) {
	var a, b, c string
	i := 0
	for ; i < len(key) && key[i] != '|'; i++ {
	}
	a = key[:i]
	if i < len(key) {
		rest := key[i+1:]
		j := 0
		for ; j < len(rest) && rest[j] != '|'; j++ {
		}
		b = rest[:j]
		if j < len(rest) {
			c = rest[j+1:]
		}
	}
	return a, b, c
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func headerBytes(recipients int) int { return recipients * 34 }

func ladderDelay(r *rng.Source, at time.Duration) time.Duration {
	ladder := retryLadder
	return ladder[r.Intn(len(ladder), "ladder", strconv.FormatInt(int64(at/time.Minute), 10))]
}

func mxIP(r *rng.Source, domain string) string {
	return fmt.Sprintf("14.%d.%d.%d", r.Intn(250, "mx", domain, "a"), r.Intn(250, "mx", domain, "b"), r.Intn(250, "mx", domain, "c"))
}

func userAgent(r *rng.Source, sec int64, idx string) string {
	agents := []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64)",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_1 like Mac OS X)",
		"Mozilla/5.0 (X11; Linux x86_64)",
	}
	return agents[r.Intn(len(agents), "ua", strconv.FormatInt(sec, 10), idx)]
}

func panicText(r *rng.Source, at time.Duration) string {
	lines := []string{
		`panic: runtime error: invalid memory address or nil pointer dereference`,
		`pq: syntax error at or near "WHERE"`,
		`pq: terminating connection due to administrator command`,
		`FATAL: password authentication failed for user "shop"`,
		`http: superfluous response.WriteHeader call`,
	}
	return lines[r.Intn(len(lines), "panic", strconv.FormatInt(int64(at/time.Minute), 10))]
}

func panicLine(snap Snapshot, r *rng.Source, sec int64, idx string) string {
	return panicText(r, time.Duration(sec)*time.Second)
}
