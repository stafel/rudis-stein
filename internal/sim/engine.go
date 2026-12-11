package sim

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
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
		in:        in,
		sc:        in.Scenario,
		res:       in.Resolution,
		rng:       rng.New(in.Seed),
		world:     NewWorld(in.Scenario, in.Resolution, in.Timeline),
		clock:     in.Clock,
		volume:    in.Volume,
		nasty:     in.Nasty,
		cumHTTP:   map[string]float64{},
		cumServer: map[string]float64{},
		cumRelay:  map[string]float64{},
		workers:   1,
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
	cumHTTP   map[string]float64
	cumServer map[string]float64
	// sloBuckets is the per-story-minute availability record the SLO gauge is
	// computed from; a cumulative counter cannot be windowed.
	sloBuckets          map[time.Duration]*sloBucket
	cumPipelineFailures float64
	// Red-herring state, only touched when --nasty redherrings is on.
	lockWaits float64
	netBytes  float64

	// Authentication attempts and failures are counted per mailbox session, so the
	// two share a denominator and neither is derived from a total x probability,
	// which would fall whenever the probability fell.
	loginAttempts float64
	loginFailures float64

	// checkout reporting: the hourly report accumulates over every story
	// minute, including collapsed idle ones, and restarts after each report.
	lastOrders  float64
	lastRevenue float64
	lastCarts   float64
	hourOrders  float64
	hourRevenue float64
	hourCarts   float64
	// orderPeak is the highest order counter seen so far: the last number the
	// ERP was told about, which a restore cannot take back.
	orderPeak float64
	// campaign is the batch job trace the SMTP submissions hang off.
	campaign *campaignTrace

	// emittedTickets is how many ticket creation records have been written; the
	// world counts them as a fraction, the log needs whole records.
	emittedTickets int

	// ordinary mail: the counters stay fractional in the world, whole messages
	// are what leaves the shop, and relay traffic is cumulative per label set.
	pendingConfirmations float64
	pendingNotifications float64
	// The account area's own denominators, distinct from the mailbox sessions
	// above: this is the *web* sign-in, a different system from IMAP. Failures are
	// a share of attempts, so both are counted.
	// relaySubmissions counts the ordinary transactional messages the relay handed
	// to the MTA, so `origin="submission"` covers the shop's own mail and not only
	// the campaign.
	relaySubmissions float64
	// greyLoggedFor is the point in each provider class's transient-failure counter
	// that the log has already explained. A cursor, not a delta, so a slow trickle
	// still produces its line eventually; per class, so the line can name which
	// kind of receiver held the message.
	greyLoggedFor [numProviderClasses]float64

	acctLoginAttempts  float64
	acctLoginFailures  float64
	acctPasswordResets float64
	txSent             int
	cumRelay           map[string]float64
	// retries is the relay's own queue: messages the MTA refused with a 4xx and
	// that are waiting for their next attempt. Without it "will retry" is a
	// promise the data never keeps.
	retries []retryMail

	// story-time cursors, so that every second and every minute is processed
	// exactly once regardless of how ticks are spaced
	nextSecond int
	nextMinute int

	// tickEnd is the story instant the current tick has reached. Event
	// timestamps are clamped to it so that a live run never emits records from
	// the future.
	tickEnd time.Duration

	runStart time.Time
	stats    Stats
}

// retryMail is one message waiting in the relay's retry queue.
type retryMail struct {
	kind      string
	recipient string
	messageID string
	sizeBytes int64
	attempt   int
	nextAt    time.Duration // story instant of the next attempt
}

// tickEvents accumulates everything produced inside one tick.
type tickEvents struct {
	httpDur          map[string]*emit.Histogram // route|status
	httpCount        map[string]float64
	httpLat          map[string]float64
	clientDur        map[string]*emit.Histogram // upstream|status
	campaignDur      map[string]*emit.Histogram // outcome
	dbDur            map[string]*emit.Histogram
	imapDur          map[string]*emit.Histogram
	smtpDur          map[string]*emit.Histogram
	serverDur        map[string]*emit.Histogram // service|route|status
	serverCount      map[string]float64         // service|route|status
	pipelineDur      map[string]*emit.Histogram // pipeline result
	pipelineFailures float64                    // cumulative failed pipelines
	jobDur           map[string]*emit.Histogram // newsletter job|outcome
	relayCount       map[string]float64         // email kind|outcome
	relayDur         map[string]*emit.Histogram // email kind|outcome
	logs             []emit.Log
	spans            []emit.Span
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
		serverDur:   map[string]*emit.Histogram{},
		serverCount: map[string]float64{},
		pipelineDur: map[string]*emit.Histogram{},
		jobDur:      map[string]*emit.Histogram{},
		relayCount:  map[string]float64{},
		relayDur:    map[string]*emit.Histogram{},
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
		// Events are timestamped inside the story minute they belong to, but
		// never past the instant this tick has actually reached: at 1x a story
		// minute lasts a wall minute, and a tick only crosses its first 15
		// seconds, so spreading over the whole minute would send records that
		// claim to be up to 45 seconds in the future.
		e.tickEnd = storyEnd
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
		cur := e.world.At(at)
		prev := e.world.At(at - worldStep)
		e.accountCheckout(cur)
		report, hasReport := e.closeReportingHour(at)
		if !e.active(at) {
			// Collapsed idle phases advance world state but emit nothing. Walking
			// them here would turn the weekend into 2580 minutes of retry lines.
			continue
		}
		ts := e.clock.Timestamp(at)

		if e.nasty[nastyRedHerrings] {
			e.accountNetwork(cur)
		}
		e.traceEvents(at, ts, cur, ev)
		e.mailLogs(at, ts, cur, prev, ev)
		e.transactionalMail(at, ts, cur, prev, ev)
		e.processRetries(at, ts, cur, ev)
		e.ticketLogs(at, ts, cur, prev, ev)
		e.checkoutLogs(at, ts, cur, report, hasReport, ev)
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
			// A healthy shop serves a trickle of 5xx - a dependency hiccup, a
			// timeout - and that trickle has to sit inside the availability
			// budget, or the SLO is already exhausted before anything happens.
			// 0.02 % against a 99.9 % target leaves the budget visibly draining
			// instead of pinned at zero.
			switch r := e.rng.Float(append(key(idx), "status")...); {
			case r < 0.0002:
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

		e.observeAvailability(at, status)

		seriesKey := route + "|" + status
		h, ok := ev.httpDur[seriesKey]
		if !ok {
			h = emit.NewHistogram(httpBuckets())
			ev.httpDur[seriesKey] = h
		}
		h.Observe(latency)
		ev.httpCount[seriesKey]++
		ev.httpLat[seriesKey] += latency

		// Access log in the combined format a reverse proxy writes: client,
		// quoted request, status, latency, referer and user agent. The 5xx lines
		// are the only ones at ERROR.
		sev := "INFO"
		if status == "500" {
			sev = "ERROR"
		}
		client := fmt.Sprintf("10.%d.%d.%d",
			e.rng.Intn(60, append(key(idx), "ca")...), e.rng.Intn(250, append(key(idx), "cb")...),
			e.rng.Intn(250, append(key(idx), "cc")...))
		ev.logs = append(ev.logs, emit.Log{
			Service:  model.ServiceShopWeb,
			Time:     e.eventTime(at, time.Second, e.rng, "req", sec, idx),
			Severity: sev,
			Body: fmt.Sprintf(`%s - - "%s %s HTTP/1.1" %s %dms "-" %q`,
				client, method, route, status, int(latency*1000), userAgent(e.rng, sec, idx)),
			Attrs: emit.Attrs(
				"http.request.method", method,
				"http.route", route,
				"http.response.status_code", status,
				"url.path", route,
				"duration_ms", int(latency*1000),
				"server.address", e.sc.Cast.ShopFQDN,
				"client.address", client,
			),
		})

		if e.nasty["spam"] && e.rng.Chance(0.5, append(key(idx), "spam")...) {
			ev.logs = append(ev.logs, emit.Log{
				Service: model.ServiceShopWeb, Time: e.eventTime(at, time.Second, e.rng, "spam", sec, idx),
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
		start := e.eventTime(at, time.Second, e.rng, "span", sec, idx)
		end := start.Add(time.Duration(latency * float64(time.Second)))
		rootID := e.rng.Bytes(8, "span", strconv.FormatInt(sec, 10), idx, "root")

		rootAttrs := emit.Attrs(
			"http.request.method", method,
			"http.route", route,
			"http.response.status_code", status,
			"url.path", route,
			"server.address", e.sc.Cast.ShopFQDN,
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
			// A 500 needs a log line that explains it, but the explanation has to
			// match the state of the shop. A panic is the signature of the
			// destructive DELETE: emitting it during a healthy period fills the log
			// with crash noise and pre-empts the one signal that marks the outage,
			// so the sporadic failures get a mundane, unrelated cause instead.
			body, errType := failureText(e.rng, sec, idx), "UpstreamError"
			if !snap.ShopUp {
				body, errType = panicLine(snap, e.rng, sec, idx), "PanicError"
			}
			ev.logs = append(ev.logs, emit.Log{
				Service:  model.ServiceShopAPI,
				Time:     e.atMost(start, time.Duration(latency*300)*time.Millisecond),
				Severity: "ERROR",
				Body:     body,
				Attrs: emit.Attrs(
					"http.route", route,
					"error.type", errType,
				),
				TraceID: traceID, SpanID: rootID,
			})
			if e.nasty["uncorrelated"] {
				ev.logs[len(ev.logs)-1].TraceID = nil
				ev.logs[len(ev.logs)-1].SpanID = nil
			}
		}

		// one client span on shop-api, one on postgres
		apiStart := e.atMost(start, time.Duration(latency*100*float64(time.Millisecond)))
		apiEnd := end.Add(-time.Duration(latency * 60 * float64(time.Millisecond)))
		apiID := e.rng.Bytes(8, "span", strconv.FormatInt(sec, 10), idx, "api")
		ev.spans = append(ev.spans, emit.Span{
			Service: model.ServiceShopAPI, Name: "handle " + route,
			TraceID: traceID, SpanID: apiID, ParentSpanID: rootID,
			Kind: emit.KindServer, Start: apiStart, End: apiEnd,
			Status: root.Status, StatusMsg: root.StatusMsg,
			Attrs: emit.Attrs("http.route", route),
		})
		// The API tier exports its own golden signals. Without them the outage is
		// only visible downstream (orders stop) or upstream (shop-web 5xx), and a
		// responder cannot tell whether shop-api, postgres or a deploy broke.
		e.observeServer(model.ServiceShopAPI, route, status, apiStart, apiEnd, ev)
		if e.rng.Chance(0.6, append(key(idx), "db")...) {
			dbStart := e.atMost(apiStart, time.Duration(latency*40*float64(time.Millisecond)))
			dbEnd := dbStart.Add(time.Duration(latency * 210 * float64(time.Millisecond)))
			ev.spans = append(ev.spans, emit.Span{
				Service: model.ServicePostgres, Name: "SELECT orders",
				TraceID: traceID, SpanID: e.rng.Bytes(8, "span", strconv.FormatInt(sec, 10), idx, "db"),
				ParentSpanID: apiID, Kind: emit.KindClient,
				Start: dbStart, End: dbEnd, Status: root.Status,
				Attrs: emit.Attrs("db.system", "postgresql", "db.operation.name", "SELECT"),
			})
			// The upstream is the service that owns the route, not a coin flip
			// across the whole namespace: a `/checkout` that lands on `catalog` is
			// a call graph no deployment produces, and it also hid the two tiers
			// whose golden signals were missing (checkout, customer-account).
			upstream := e.routeUpstream(route, idx)
			// The HTTP callee reports the same transaction from its own side: that
			// is what a real deployment looks like, and it is what makes "catalog
			// has no telemetry at all" impossible to say about this capture.
			// postgres is not an HTTP service; its own signal is the query
			// histogram, which the DB block already emits.
			if upstream != model.ServicePostgres {
				e.observeServer(upstream, route, status, dbStart, dbEnd, ev)
				// `checkout` owns the checkout flow and calls the cart to read the
				// basket, so the chain is shop-api -> checkout -> cart. Two hops is
				// what the incident needs: the business KPI (orders, revenue) lives
				// on checkout, and without its own server signals that KPI can only
				// be explained by a neighbour.
				if upstream == model.ServiceCheckout {
					sub := e.atMost(dbStart, time.Duration(latency*25*float64(time.Millisecond)))
					e.observeServer(model.ServiceCart, route, status, sub,
						sub.Add(time.Duration(latency*90*float64(time.Millisecond))), ev)
				}
			}
			// The grouping key is upstream * status code, and the emitted label set
			// has to be exactly as fine as the key. A coarse class here would be a
			// second, independent dimension on the wire.
			ck := upstream + "|" + status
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

// routeUpstream is the service a route belongs to. A shop of this shape has one
// owning service per flow: browsing reads catalog, the cart and the checkout talk
// to their own tiers, account pages go to the account area, and everything else
// is the order API over SQL. The map is deliberately total - a route with no
// owner would be a call that lands nowhere - and the fallback carries the
// `postgres` sentinel, which the caller treats as "no HTTP callee".
func (e *engine) routeUpstream(route string, idx string) string {
	switch route {
	case "/products", "/products/{id}", "/search":
		return model.ServiceCatalog
	case "/cart":
		return model.ServiceCart
	case "/checkout":
		// The checkout flow owns the order: it is the tier the business KPIs belong
		// to, so it has to be the one that answers, not a pass-through to the cart.
		return model.ServiceCheckout
	case "/account":
		return model.ServiceCustomerAccount
	case "/api/v1/support":
		return model.ServiceShopAPI
	default:
		return model.ServicePostgres
	}
}

// theGreylistDomain is the blocked domain whose provider greylists: the odd one
// out of the blocking pair. The two are deliberately different kinds of receiver,
// because merging them is the mistake the exercise wants a student to make.
func theGreylistDomain(blocked []string) string {
	if len(blocked) > 1 {
		return blocked[1]
	}
	if len(blocked) == 1 {
		return blocked[0]
	}
	return "gmx.ch"
}

// mailLogs writes the MTA's own view: terse, vendor style, no trace ids.
func (e *engine) mailLogs(at time.Duration, ts time.Time, cur, prev Snapshot, ev *tickEvents) {
	m := model.ServiceMail01

	e.mailTraffic(at, ts, cur, ev)

	// Transient deferrals carry a line of their own. They used to exist only as a
	// counter, so `attempts_total{code="450"}` climbed with nothing in the log to
	// explain who answered 4xx and why - and the honest reading of an unexplained
	// 4xx is "we are blacklisted", which is the wrong answer twice over: a
	// greylisting hold and a full mailbox are neither permanent nor reputation.
	//
	// Both classes can hold: a blocking greylister holds before it refuses, an
	// accepting receiver holds a first contact before it delivers. Each has its own
	// cursor, because a single shared one cannot say which class a line belongs to.
	for _, class := range []int{providerGreylist, providerOpen} {
		if d := cur.TempByClass[class] - e.greyLoggedFor[class]; d >= 1 {
			lines := int(d)
			if lines > 4 {
				lines = 4 // the hold is background, not the incident
			}
			e.greyLoggedFor[class] = cur.TempByClass[class]
			e.greyLines(at, cur, ev, class, lines)
		}
	}

	// Messages handed to the MTA: one "queued as" line per new message. The
	// recipient address is here (and only here) - a student who greps for it
	// finds the disclosure in the default variant.
	if d := cur.Sends - prev.Sends; d >= 1 {
		// --volume thins the campaign log storm with a stride over the whole
		// campaign, not a per-minute cap: a message then either has its "queued
		// as" line in every window or in none, so a retry line can always name a
		// message the student is able to find.
		stride := e.mailLogStride()
		for i := 0; i < int(d); i++ {
			seq := int(prev.Sends) + i
			addr, domain := e.recipient(seq)
			queueID := e.queueID(at, seq)
			// One SMTP transaction per recipient, ~4s for a 3.1 MB DATA phase.
			// The blocked set is the prefix of the campaign the MTA has already
			// handed to a refusing domain, exactly as many messages as the world
			// counts, so the histogram and the counters cannot drift apart.
			blocked := float64(seq) < cur.Recipients[recipBlocked]+cur.Recipients[recipBounced] &&
				e.res.Axes.MTAFault != scenario.MTAFaultNone
			outcome := "ok"
			if blocked {
				outcome = "blocked"
			}
			dur := e.rng.LogNorm(4.1, 0.35, 0.8, 60, "smtp", strconv.Itoa(seq), "dur")
			ch, ok := ev.campaignDur[outcome]
			if !ok {
				ch = emit.NewHistogram(smtpBuckets())
				ev.campaignDur[outcome] = ch
			}
			ch.Observe(dur)

			if seq%stride != 0 {
				continue
			}
			when := e.eventTime(at, worldStep, e.rng, "queue", int64(at/time.Minute), strconv.Itoa(i))
			ev.logs = append(ev.logs, emit.Log{
				Service: m, Time: when,
				Severity: "INFO",
				Body: fmt.Sprintf("postfix/qmgr[2211]: %s: from=<%s> to=<%s> size=%d nrcpt=1 (queue active)",
					queueID, "newsletter@"+e.sc.Cast.ShopFQDN, addr, e.sc.Cast.MessageBytes),
				Attrs: emit.Attrs(
					"queue", "active",
					"mail.message_id", e.sc.Cast.NewsletterID,
					"mail.recipient.address", addr,
					"mail.recipient.domain", domain,
					"message.size_bytes", e.sc.Cast.MessageBytes,
					"host.name", e.sc.Cast.MailHost,
				),
			})

			// The shop's side of the same transaction: a sampled client span on
			// the relay. It succeeds, because the MTA answered 250; the 550 that
			// matters later comes from the remote domain, inside mail01, where
			// there is nothing to trace.
			e.submissionTrace(at, when, time.Duration(dur*float64(time.Second)), queueID, addr, seq, ev)
		}
	}

	// Permanent rejections, on the retry ladder - or, in the variant that honours
	// a 5xx, the bounce that Postfix generates instead of retrying.
	if d := cur.PermanentErrors - prev.PermanentErrors; d >= 1 {
		// --volume also thins the MTA log storm, otherwise the "small" profile
		// would still ship a few hundred thousand retry lines.
		lines := int(math.Min(d, 300*e.logScale()))
		outcome := "deferred"
		sev := "WARN"
		switch e.res.Axes.MTAFault {
		case scenario.MTAFaultBounceAfter5xx:
			outcome = "bounced"
			sev = "INFO"
		case scenario.MTAFaultRetryOn550:
			outcome = "deferred"
		}
		// Every attempt belongs to one message, and a message is named by the
		// recipient it was queued for and by its queue id. The retry-on-550 bug
		// walks the ladder, so the message being retried now was blocked `delay`
		// ago; a variant that honours the reply bounces it in the minute it was
		// blocked. Either way the blocked messages of that minute are a known
		// sequence range, so the line can name the same message the "queued as"
		// line named.
		stride := e.mailLogStride()
		bounced := e.res.Axes.MTAFault == scenario.MTAFaultBounceAfter5xx
		sources := []time.Duration{at}
		outcomeIdx := recipBounced
		if !bounced {
			sources = sources[:0]
			outcomeIdx = recipBlocked
			for _, delay := range retryLadder {
				sources = append(sources, at-delay)
			}
		}
		emitted := 0
		for _, src := range sources {
			if emitted >= lines {
				break
			}
			first, count := e.world.OutcomeRange(src, outcomeIdx)
			for k := 0; k < count && emitted < lines; k++ {
				seq := first + k
				if seq%stride != 0 {
					// Thinned out of the log: a retry line may only name a
					// message whose "queued as" line exists.
					continue
				}
				addr, domain := e.recipient(seq)
				e.rejectionLine(m, at, e.world.SubmitStory(seq), seq, addr, domain, outcome, sev, emitted, ev)
				emitted++
			}
		}
		// A clipped timeline can carry 550s whose submission minute is outside the
		// window. Naming a real message still beats a generic address, so the
		// remaining lines are attributed to the messages that are still blocked.
		blocked := int(cur.Recipients[recipBlocked] + cur.Recipients[recipBounced])
		for k := 0; emitted == 0 && k < lines && k < blocked; k++ {
			addr, domain := e.recipient(k)
			e.rejectionLine(m, at, e.world.SubmitStory(k), k, addr, domain, outcome, sev, emitted, ev)
			emitted++
		}
	}

	// Local delivery starving. Postfix names the file it could not create, so the
	// line carries the path as well as the error: that path is the mountpoint the
	// filesystem gauge uses, which is the join the incident turns on.
	if cur.LocalBlocked && !prev.LocalBlocked {
		ev.logs = append(ev.logs, emit.Log{
			Service: m, Time: ts, Severity: "ERROR",
			Body: fmt.Sprintf("local[3312]: fatal: %s: create %s/%s/security@%s: No space left on device",
				e.sc.Cast.MailHost, spoolPath, "A3/1F2B", e.sc.Cast.MailHost),
			Attrs: emit.Attrs("queue", "local", "host.name", e.sc.Cast.MailHost,
				"filesystem.path", spoolPath),
		})
		for _, box := range e.sc.Cast.LocalMailboxes {
			ev.logs = append(ev.logs, emit.Log{
				Service: m, Time: ts, Severity: "WARN",
				Body: fmt.Sprintf("local[3312]: to=<%s>, status=deferred (writing message: No space left on device at %s/%s)",
					box, spoolPath, "A3"),
				Attrs: emit.Attrs("queue", "local", "mailbox", box, "host.name", e.sc.Cast.MailHost,
					"filesystem.path", spoolPath),
			})
		}
	}
}

// bounceLines writes what Postfix does after honouring a 5xx: the cleanup daemon
// hands the message to bounce(8), which generates a delivery status notification
// and enqueues it with an empty envelope sender. That DSN is the backscatter the
// bounce-storm variant is about: it comes back as new inbound mail, and it is
// why a correct reaction to a 550 still costs a queue.
// rejectionLine writes one verbatim Postfix retry/bounce line for a named
// message. The queue id and the recipient are the ones the "queued as" line
// carried, which is what lets a rejected message be followed back to its own
// submission - the correlation the exercise asks the student to make.
func (e *engine) rejectionLine(m string, at, submitted time.Duration, seq int,
	addr, domain, outcome, sev string, idx int, ev *tickEvents) {
	queueID := e.queueID(submitted, seq)
	delay := ladderDelayFor(at - submitted)
	when := e.eventTime(at, worldStep, e.rng, "550",
		int64(at/time.Minute), strconv.Itoa(idx))
	attrs := emit.Attrs(
		"smtp.status", outcome,
		"remote.domain", domain,
		"host.name", e.sc.Cast.MailHost,
		"email.queue_id", queueID,
		"mail.recipient.address", addr,
	)
	if outcome != "bounced" {
		// A bounced message has left the queue; only a retried one is still in it.
		attrs = append(attrs, emit.Attr{Key: "queue", Val: "deferred"})
	}
	ev.logs = append(ev.logs, emit.Log{
		Service: m, Time: when, Severity: sev,
		Body: fmt.Sprintf("smtp[4F2A1B]: %s: to=<%s>, relay=%s[%s]:25, delay=%s, status=%s (host %s[%s] said: 550 5.7.1 SPAM filter has blocked this source IP (in reply to MAIL FROM command))",
			queueID, addr, domain, mxIP(e.rng, domain), delay, outcome, domain, mxIP(e.rng, domain)),
		Attrs: attrs,
	})
	if outcome == "bounced" {
		e.bounceLines(at, when, queueID, idx, ev)
	}
}

func (e *engine) bounceLines(at time.Duration, when time.Time, originalID string, idx int, ev *tickEvents) {
	m := model.ServiceMail01
	minute := int64(at / time.Minute)
	key := func(parts ...string) []string {
		return append([]string{"bounce", strconv.FormatInt(minute, 10), strconv.Itoa(idx)}, parts...)
	}
	// The notification names the message that failed, so the DSN and the
	// rejection line point at the same queue entry.
	original := originalID
	dsn := e.queueID(at, int(minute)*29+idx)
	// A DSN carries the original headers plus a short report: a few KB, not 3.1 MB.
	size := 2048 + e.rng.Intn(6144, key("size")...)

	ev.logs = append(ev.logs, emit.Log{
		Service: m, Time: e.atMost(when, e.stepSpan(at)/10), Severity: "INFO",
		Body: fmt.Sprintf("postfix/bounce[3%03d]: %s: sender non-delivery notification: %s",
			e.rng.Intn(900, key("pid")...), original, dsn),
		Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "dsn.from", original, "dsn.id", dsn),
	})
	ev.logs = append(ev.logs, emit.Log{
		Service: m, Time: e.atMost(when, e.stepSpan(at)/5), Severity: "INFO",
		Body: fmt.Sprintf("postfix/qmgr[2211]: %s: from=<>, size=%d, nrcpt=1 (queue active)",
			dsn, size),
		Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "queue", "active",
			"dsn.id", dsn, "message.size_bytes", size),
	})
}

// mailTraffic writes the lines a quiet mail server produces all day: accepted
// messages, local and outbound deliveries, IMAP sessions. They are the baseline
// the incident is read against: without them the mail01 log begins at the first
// 550 and a student has nothing to compare it with.
// greyLines writes the log evidence for one provider class's 4xx answers: the
// host that said it, the enhanced status code, and the queue id of the message it
// held - so a 4xx can be followed back to its submission exactly like a 550 can.
func (e *engine) greyLines(at time.Duration, cur Snapshot, ev *tickEvents, class, count int) {
	stride := e.mailLogStride()
	for k := 0; k < count; k++ {
		domain := theGreylistDomain(e.sc.Cast.BlockedDomains)
		if class == providerOpen {
			// An accepting receiver holds a first contact for its own recipient, so
			// the address is on the domain that will answer 250, not on a blocker.
			domain = e.rng.Pick([]string{"sunrise.ch", "hispeed.ch", "outlook.com", "gmail.com"},
				"greydom", strconv.Itoa(k))
		}
		seq := int(cur.Recipients[recipBlocked]) - k
		if seq < 0 {
			seq = 0
		}
		if seq%stride != 0 {
			// The same stride the accept lines use: a 4xx may only name a message
			// whose "queued as" line the student can actually find.
			continue
		}
		addr, _ := e.recipient(seq)
		if class == providerOpen {
			addr = fmt.Sprintf("kunde.%05d@%s", seq%12000, domain)
		}
		submitted := e.world.SubmitStory(seq)
		ev.logs = append(ev.logs, emit.Log{
			Service:  model.ServiceMail01,
			Time:     e.eventTime(at, worldStep, e.rng, "grey", int64(at/time.Minute), strconv.Itoa(k)),
			Severity: "INFO",
			Body: fmt.Sprintf("smtp[4F2A1B]: %s: to=<%s>, relay=%s[%s]:25, delay=0, delays=0.4/0/0/0, dsn=4.2.0, status=deferred (host %s[%s] said: %s (in reply to RCPT TO command))",
				e.queueID(submitted, seq), addr, domain, mxIP(e.rng, domain), domain,
				mxIP(e.rng, domain), greylistCode),
			Attrs: emit.Attrs("smtp.status", "deferred", "smtp.status_code", "450",
				"dsn.class", "4.2.0", "remote.domain", domain,
				"email.queue_id", e.queueID(submitted, seq),
				"provider.class", ProviderClasses[class],
				"queue", "deferred", "host.name", e.sc.Cast.MailHost),
		})
	}
}

func (e *engine) mailTraffic(at time.Duration, ts time.Time, cur Snapshot, ev *tickEvents) {
	minute := int64(at / time.Minute)
	stamp := strconv.FormatInt(minute, 10)
	m := model.ServiceMail01

	// At least one everyday transaction per story minute: a mail server with a
	// handful of shared mailboxes is never completely silent, and a baseline
	// that only appears every few minutes is not a baseline.
	n := 1 + poisson(0.8*e.logScale(), e.rng, "traffic", stamp, "n")
	if n > 6 {
		n = 6
	}
	boxes := e.sc.Cast.LocalMailboxes
	for i := 0; i < n; i++ {
		idx := strconv.Itoa(i)
		key := func(parts ...string) []string {
			return append([]string{"traffic", stamp, idx}, parts...)
		}
		queueID := e.queueID(at, int(minute)*11+i)
		peer, peerIP := mailPeer(e.rng, key("peer"))
		box := boxes[e.rng.Intn(len(boxes), key("box")...)]
		when := e.eventTime(at, worldStep, e.rng, "traffic", minute, idx)
		// Sub-second spacing inside the same minute, so the accept line always
		// precedes the delivery line even when the window is compressed.
		span := e.stepSpan(at)
		after := func(frac float64) time.Duration { return time.Duration(frac * float64(span)) }

		// A full spool refuses the message at RCPT time, before anything is
		// written. Emitting an accept line and then a delivery for the same
		// message would be a contradiction: with no room on disk there is no
		// queue file, so there is nothing to deliver and nothing to log after it.
		if cur.SpoolFull {
			sender := fmt.Sprintf("kunde.%05d@%s", e.rng.Intn(12000, key("cust")...),
				e.rng.Pick([]string{"sunrise.ch", "hispeed.ch", "outlook.com", "gmail.com"}, key("sdom")...))
			ev.logs = append(ev.logs, emit.Log{
				Service: m, Time: when, Severity: "WARN",
				Body: fmt.Sprintf("postfix/smtpd[2%03d]: NOQUEUE: reject: RCPT from %s[%s]: %s; from=<%s> to=<%s> proto=ESMTP helo=<%s>",
					e.rng.Intn(900, key("pid")...), peer, peerIP, insufficientStorage,
					sender, box, peer),
				Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "queue", "rejected",
					"mailbox", box, "smtp.status_code", "452", "remote.domain", peer),
			})
			continue
		}

		ev.logs = append(ev.logs, emit.Log{
			Service: m, Time: when, Severity: "INFO",
			Body: fmt.Sprintf("postfix/smtpd[2%03d]: %s: client=%s[%s], sasl_method=PLAIN, sasl_username=helpdesk",
				e.rng.Intn(900, key("pid")...), queueID, peer, peerIP),
			Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "queue", "incoming"),
		})

		// A customer reply leaves the shop; it is a normal outbound message and
		// the only outbound traffic that exists outside the campaign.
		if e.rng.Chance(0.45, key("out")...) {
			addr := fmt.Sprintf("kunde.%05d@%s", e.rng.Intn(12000, key("cust")...),
				e.rng.Pick([]string{"sunrise.ch", "hispeed.ch", "outlook.com", "gmail.com"}, key("domain")...))
			domain := addr[strings.Index(addr, "@")+1:]
			ev.logs = append(ev.logs, emit.Log{
				Service: m, Time: e.atMost(when, after(0.35)),
				Severity: "INFO",
				Body: fmt.Sprintf("postfix/smtp[2%03d]: %s: to=<%s>, relay=%s[%s]:25, delay=%.1f, delays=0.4/0.02/%.1f/0.5, dsn=2.0.0, status=sent (250 2.0.0 Ok: queued as %s)",
					e.rng.Intn(900, key("spid")...), queueID, addr, domain, mxIP(e.rng, domain),
					1+e.rng.Float(key("delay")...)*3, e.rng.Float(key("relay")...)*2,
					e.queueID(at, int(minute)*13+i)),
				Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "queue", "active",
					"mail.recipient.address", addr, "smtp.status", "sent"),
			})
			continue
		}

		if cur.LocalBlocked {
			ev.logs = append(ev.logs, emit.Log{
				Service: m, Time: e.atMost(when, after(0.3)), Severity: "WARN",
				Body: fmt.Sprintf("postfix/local[3%03d]: %s: to=<%s>, relay=local, delay=0.31, delays=0.3/0.01/0/0, dsn=4.3.0, status=deferred (writing message: No space left on device at "+spoolPath+"/0F)",
					e.rng.Intn(900, key("lpid")...), queueID, box),
				Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "queue", "deferred", "mailbox", box,
					"filesystem.path", spoolPath),
			})
			continue
		}
		ev.logs = append(ev.logs, emit.Log{
			Service: m, Time: e.atMost(when, after(0.3)), Severity: "INFO",
			Body: fmt.Sprintf("postfix/local[3%03d]: %s: to=<%s>, relay=local, delay=0.31, delays=0.3/0.01/0/0, dsn=2.0.0, status=sent (delivered to maildir)",
				e.rng.Intn(900, key("lpid")...), queueID, box),
			Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "queue", "local", "mailbox", box),
		})

	}

	// Mailbox clients reconnect constantly, and every session authenticates. One
	// session is one attempt, so attempts and failures are drawn here from the
	// same population: a failure counter without a denominator cannot be turned
	// into a rate, and drawing failures per IMAP command made the number say
	// nothing about logins at all.
	//
	// Sessions are counted per mailbox, not per log line: the counters must not
	// depend on --volume, only the records do.
	span := e.stepSpan(at)
	for _, box := range boxes {
		sessions := poisson(0.7, e.rng, "sess", stamp, box)
		for k := 0; k < sessions; k++ {
			e.loginAttempts++
			failed := e.rng.Chance(cur.LoginFailure, "login", stamp, box, strconv.Itoa(k))
			if failed {
				e.loginFailures++
			}
			if !e.rng.Chance(e.logScale(), "slog", stamp, box, strconv.Itoa(k)) {
				continue
			}
			user := box[:strings.Index(box, "@")]
			when := e.eventTime(at, worldStep, e.rng, "imapsess", minute, box+strconv.Itoa(k))
			sev, body := "INFO", fmt.Sprintf("dovecot[3312]: imap(%s)<2%03d><%s>: Disconnected: Logged out in=%d out=%d",
				user, e.rng.Intn(900, "ipid", stamp, box, strconv.Itoa(k)), e.queueID(at, int(minute)*17+k),
				200+e.rng.Intn(4000, "in", stamp, box, strconv.Itoa(k)), 3000+e.rng.Intn(90000, "outb", stamp, box, strconv.Itoa(k)))
			if failed {
				sev = "WARN"
				body = fmt.Sprintf("dovecot[3312]: imap-login: Disconnected: Aborted login (auth failed, 1 attempts): user=<%s>, method=PLAIN, rip=10.71.4.%d, lip=%s",
					user, 10+e.rng.Intn(200, "rip", stamp, box, strconv.Itoa(k)), e.sc.Cast.MailHost)
			}
			ev.logs = append(ev.logs, emit.Log{
				Service: m, Time: e.atMost(when, span/2), Severity: sev, Body: body,
				Attrs: emit.Attrs("host.name", e.sc.Cast.MailHost, "mailbox", box, "imap.command", "LOGOUT"),
			})
		}
	}
}

// observeServer records one server-side transaction for a service in the cast.
// Every service that answers a request exports the same semconv pair, which is
// what lets a responder walk from shop-web down to catalog without leaving the
// metrics.
func (e *engine) observeServer(service, route, status string, start, end time.Time, ev *tickEvents) {
	if end.Before(start) {
		end = start
	}
	key := service + "|" + route + "|" + status
	h, ok := ev.serverDur[key]
	if !ok {
		h = emit.NewHistogram(httpBuckets())
		ev.serverDur[key] = h
	}
	h.Observe(end.Sub(start).Seconds())
	ev.serverCount[key]++
}

// Availability SLO. The numbers are the ones the story is built on: 99.9 % over
// 30 days is 43 minutes of downtime a month, and the shop's outage blows through
// it in under an hour, which is why the burn-rate alarm is the page that fires.
const (
	sloTarget     = 0.999
	sloWindow     = 30 * 24 * time.Hour // story time
	sloTargetName = "99.9"
)

// sloBucket counts the requests of one story minute and how many of them failed.
type sloBucket struct {
	total  float64
	errors float64
}

// observeAvailability records one served request against the SLO. Buckets are
// per story minute, which is the resolution the world is integrated at.
func (e *engine) observeAvailability(at time.Duration, status string) {
	if e.sloBuckets == nil {
		e.sloBuckets = map[time.Duration]*sloBucket{}
	}
	minute := at.Truncate(time.Minute)
	b := e.sloBuckets[minute]
	if b == nil {
		b = &sloBucket{}
		e.sloBuckets[minute] = b
	}
	b.total++
	if len(status) == 3 && status[0] == '5' {
		b.errors++
	}
}

// errorBudget is the remaining share of the availability budget over a trailing
// window. Two things make it a usable signal rather than a constant:
//
//   - it is measured over a window, not over "since the capture started". A
//     30-day objective evaluated cumulatively from the first sample can never
//     recover and starts wherever history left it;
//   - the healthy 5xx baseline is an order of magnitude inside the budget, so a
//     full budget reads as ~1 and only real failure moves it.
//
// A window longer than the story simply covers the whole story, which is what a
// compressed replay can offer: the objective is documented as 30 days and the
// capture is a few, so the gauge is the budget spent in everything observed.
func (e *engine) errorBudget(story time.Duration, ts time.Time) (emit.Metric, bool) {
	var total, errors float64
	for at, b := range e.sloBuckets {
		if at <= story && at >= story-sloWindow {
			total += b.total
			errors += b.errors
		}
	}
	if total < 50 {
		return emit.Metric{}, false
	}
	budget := 1 - sloTarget
	share := errors / total
	// The budget is spent *over time*, so the error share has to be weighted by
	// how much of the 30-day window the capture actually covers. Dividing the
	// current error ratio straight by the budget treats one instant's rate as if
	// it had applied for a month: a healthy week then reported 24 % of the budget
	// gone while the burn-rate gauge - which is that same ratio, unscaled and
	// correctly so - read 0.2, and the two series contradicted each other in the
	// one week where they should both say "fine".
	covered := story
	if covered > sloWindow {
		covered = sloWindow
	}
	remaining := 1 - (share/budget)*(float64(covered)/float64(sloWindow))
	if remaining < 0 {
		remaining = 0
	}
	if remaining > 1 {
		remaining = 1
	}
	return emit.Metric{
		Service: model.ServiceShopWeb, Name: "slo.error_budget.remaining", Unit: "1",
		Instrument: model.Gauge, Time: ts, Value: remaining,
		Attrs: map[string]string{
			"slo": "shop-availability", "slo.target": sloTargetName,
			"slo.window": "30d", "host.name": e.sc.Cast.ShopFQDN,
		},
	}, true
}

// activeRequests is Little's law for one tier: arrival rate x time in the system.
// The per-tier weight is the share of the request path that tier is responsible
// for, so the numbers are comparable across tiers and none of them is zero.
func (e *engine) activeRequests(service string, cur Snapshot) float64 {
	share := map[string]float64{
		model.ServiceShopWeb: 1.0,
		model.ServiceShopAPI: 0.9,
		model.ServiceCatalog: 0.5,
		model.ServiceCart:    0.4,
	}[service]
	if share == 0 {
		share = 1
	}
	rps := e.sc.Volume.BaselineRPS * e.volume * cur.ShopLoad * share
	if !cur.ShopUp {
		// The API is not answering, so a request does not take 3.5x as long - it
		// sits until the client's timeout expires. That is the saturation the
		// outage really produces, and why the pool queue and this gauge move
		// together while throughput collapses.
		return rps * 30
	}
	// 85 ms is the healthy baseline latency the request generator uses. Kept
	// fractional on purpose: at this shop's traffic the mean concurrency is below
	// one, and the ratio between healthy and saturated is what matters.
	return rps * 0.085 * cur.ShopLatency
}

// burnRate is the error share divided by the budget: how many times faster than
// sustainable the objective is being spent. One is exactly on plan; the alarm in
// the story fires somewhere in the tens.
func (e *engine) burnRate(story time.Duration) (float64, bool) {
	var total, errors float64
	for at, b := range e.sloBuckets {
		if at <= story && at >= story-sloWindow {
			total += b.total
			errors += b.errors
		}
	}
	if total < 50 {
		return 0, false
	}
	return (errors / total) / (1 - sloTarget), true
}

// serverAttrs is the dimension set of every server-side HTTP family, so the
// count and the duration of a service can always be joined.
func (e *engine) serverAttrs(service, route, status string) map[string]string {
	return map[string]string{
		"http.request.method":       methodForRoute(route),
		"http.route":                route,
		"http.response.status_code": status,
		"server.address":            e.serverAddress(service),
	}
}

// serverAddress is the host a service answers on, which is what a server-side
// histogram reports. Two tiers of one request must not share it, or their series
// would be indistinguishable.
func (e *engine) serverAddress(service string) string {
	switch service {
	case model.ServiceShopWeb:
		return e.sc.Cast.ShopFQDN
	case model.ServiceShopAPI:
		return "api." + e.sc.Cast.ShopFQDN
	default:
		return service + ".internal"
	}
}

// mailPeer returns a plausible SMTP peer and its address, so the accept lines do
// not all come from the same host.
func mailPeer(r *rng.Source, parts []string) (string, string) {
	hosts := []string{
		"relay.mailchannels.net", "mx1.hispeed.ch", "smtp.gmail.com",
		"mail.rudisautotei.li", "outbound.sunrise.ch", "mx02.bluewin.ch",
	}
	host := hosts[r.Intn(len(hosts), parts...)]
	ip := fmt.Sprintf("14.%d.%d.%d",
		r.Intn(250, append(parts, "a")...), r.Intn(250, append(parts, "b")...), r.Intn(250, append(parts, "c")...))
	return host, ip
}

func (e *engine) ticketLogs(at time.Duration, ts time.Time, cur, prev Snapshot, ev *tickEvents) {
	// Tickets are drawn at a fractional rate, so the counter has to be consumed
	// as a sequence of integers: waiting for a whole ticket inside one minute
	// would drop the everyday trickle entirely.
	const perMinute = 4
	span := e.stepSpan(at)
	emitted := 0
	for float64(e.emittedTickets) < cur.Tickets && emitted < perMinute {
		e.emittedTickets++
		emitted++
		id := ticketBase + e.emittedTickets

		// Spread the creations over the story minute they belong to.
		when := ts.Add(time.Duration(float64(span) * (float64(emitted) - 0.5) / perMinute))
		line := ticketOpened(e.rng, cur, at, id)
		ev.logs = append(ev.logs, emit.Log{
			Service: model.ServiceTicketing, Time: when, Severity: line.severity, Body: line.body, Attrs: line.attrs,
		})
		// Agents and the auto-responder write their own lines, which is what a
		// real ticket system's log looks like after the creation record.
		if follow, ok := ticketFollowUp(e.rng, at, id, emitted); ok {
			ev.logs = append(ev.logs, emit.Log{
				Service: model.ServiceTicketing, Time: e.atMost(when, span/8), Severity: follow.severity,
				Body: follow.body, Attrs: follow.attrs,
			})
		}
	}
	// A backlog above the cap is a helpdesk problem, not a log problem: keep the
	// counter in step with the world and let the metric carry the volume.
	if e.emittedTickets < int(cur.Tickets) {
		e.emittedTickets = int(cur.Tickets)
	}
}

// ticketBase keeps ticket numbers in the range a long-lived helpdesk would have.
const ticketBase = 8100

type ticketLine struct {
	body     string
	severity string
	attrs    []emit.Attr
}

// ticketOpened renders the creation record. The subject line is what the
// customer typed, so it is German and never explains the cause: a helpdesk
// ticket says what the customer sees, not what the system did.
func ticketOpened(r *rng.Source, snap Snapshot, at time.Duration, id int) ticketLine {
	channel := []string{"email", "email", "phone", "web", "chat"}[r.Intn(5, "tk", "chan", strconv.Itoa(id))]
	subject, priority, group := ticketSubject(r, snap, at, id)
	return ticketLine{
		body:     fmt.Sprintf("New ticket #%d created: %s", id, subject),
		severity: "INFO",
		attrs: emit.Attrs(
			"ticket.id", id,
			"ticket.channel", channel,
			"ticket.priority", priority,
			"ticket.group", group,
		),
	}
}

// ticketSubject picks a subject that fits the current state of the shop. The
// everyday subjects matter as much as the incident ones: without them the
// helpdesk log has no baseline to compare against.
func ticketSubject(r *rng.Source, snap Snapshot, at time.Duration, id int) (subject, priority, group string) {
	pick := func(options [][3]string, kind string) (string, string, string) {
		o := options[r.Intn(len(options), "tk", kind, strconv.Itoa(id))]
		return o[0], o[1], o[2]
	}
	switch {
	case !snap.ShopUp:
		return pick([][3]string{
			{"Onlineshop nicht erreichbar", "critical", "2nd-level"},
			{"Bestellung kann nicht abgeschlossen werden (Fehlermeldung 500)", "high", "2nd-level"},
			{"Website lädt nicht, Kunde braucht Bestellbestätigung", "high", "1st-level"},
			{"Login im Kundenkonto nicht möglich", "normal", "1st-level"},
			{"Doppelte Abbuchung nach Bestellversuch", "high", "2nd-level"},
		}, "shop")
	case snap.LocalBlocked && snap.MailNoticed:
		// Only once the helpdesk has noticed. Before that the mailboxes are
		// already refusing deliveries, but nobody has connected the dots - that
		// detection gap is the lesson, so a Saturday ticket may not mention mail.
		return pick([][3]string{
			{"E-Mail-Client reagiert nicht", "high", "2nd-level"},
			{"Postfach empfängt seit Samstag keine neuen Mails", "normal", "2nd-level"},
			{"Newsletter-Mail nicht erhalten", "low", "1st-level"},
			{"Anmeldung im Webmail schlägt fehl", "normal", "1st-level"},
			{"Abwesenheitsnotiz wird nicht versendet", "low", "1st-level"},
		}, "mail")
	default:
		// Everyday traffic. A ticket subject never mentions the newsletter:
		// customers who complain about it are a different, later signal.
		return pick([][3]string{
			{"Frage zur Bestellung", "low", "1st-level"},
			{"Liefertermin unklar", "low", "1st-level"},
			{"Rechnung doppelt erhalten", "normal", "1st-level"},
			{"Passwort-Reset funktioniert nicht", "normal", "1st-level"},
			{"Retoure: falscher Artikel geliefert", "normal", "1st-level"},
			{"Gutscheincode wird nicht akzeptiert", "low", "1st-level"},
			{"Warenkorb lässt sich nicht speichern", "normal", "1st-level"},
			{"Ersatzteil nicht im Onlinekatalog", "low", "2nd-level"},
		}, "everyday")
	}
}

// ticketFollowUp returns the occasional second line: assignment, a customer
// reply bumping priority, or a close. It is drawn from the same deterministic
// source, so the log stays reproducible.
func ticketFollowUp(r *rng.Source, at time.Duration, id int, idx int) (ticketLine, bool) {
	key := func(kind string) []string {
		return []string{"tk", kind, strconv.Itoa(id), strconv.Itoa(idx)}
	}
	roll := r.Float(key("follow")...)
	switch {
	case roll < 0.30:
		agent := []string{"m.bruni", "s.koch", "a.weber", "d.frei"}[r.Intn(4, key("agent")...)]
		return ticketLine{
			body:     fmt.Sprintf("Ticket #%d assigned to %s", id, agent),
			severity: "INFO",
			attrs:    emit.Attrs("ticket.id", id, "ticket.assignee", agent),
		}, true
	case roll < 0.38:
		return ticketLine{
			body:     fmt.Sprintf("Ticket #%d closed: resolved by 1st-level support", id),
			severity: "INFO",
			attrs:    emit.Attrs("ticket.id", id, "ticket.state", "closed"),
		}, true
	}
	return ticketLine{}, false
}

// lifecycleLogs writes the handful of lines that mark turning points: deploy,
// restart, the destructive command, the restore.
func (e *engine) lifecycleLogs(at time.Duration, ts time.Time, cur Snapshot, ev *tickEvents) {
	if e.nasty["noisy-events"] {
		// Deliberately removes the markers that make the story easy to follow.
		return
	}
	phase := cur.Phase
	// Lines of one event are seconds apart inside the story minute they belong
	// to; stamping them all at the tick boundary would look like a batch import.
	span := e.stepSpan(at)
	seq := 0
	add := func(svc, sev, body string, attrs []emit.Attr) {
		seq++
		offset := time.Duration(float64(span) * float64(seq) / 12)
		ev.logs = append(ev.logs, emit.Log{Service: svc, Time: e.atMost(ts, offset), Severity: sev, Body: body, Attrs: attrs})
	}

	switch phase {
	case "deploy":
		if at == e.world.phaseStart("deploy") {
			// The pipeline's own trace: what a CI/CD system writes while it
			// builds and rolls out a release. It names the artifact retention,
			// because that setting is what nobody looked at until Wednesday.
			add(model.ServiceDelivery, "INFO",
				fmt.Sprintf("[job:build] pipeline #1184 started for shop/newsletter-worker (ref: main, sha: 9f1c2ab, trigger: push)"),
				emit.Attrs("delivery.pipeline", 1184, "delivery.stage", "build", "delivery.commit", "9f1c2ab"))
			add(model.ServiceDelivery, "INFO",
				fmt.Sprintf("[job:build] $ docker build -t registry.rudisautotei.li/shop/newsletter-worker:%s .", e.sc.Cast.DeployVersion),
				emit.Attrs("delivery.stage", "build", "delivery.version", e.sc.Cast.DeployVersion))
			add(model.ServiceDelivery, "INFO",
				"job:build succeeded in 74s (layers cached: 8/11, image 84.2 MB)",
				emit.Attrs("delivery.stage", "build", "delivery.duration_s", 74))
			add(model.ServiceDelivery, "INFO",
				"job:push pushed manifest sha256:6f2a91c4d0e18a37 (9 layers, compressed 84.2 MB)",
				emit.Attrs("delivery.stage", "push", "delivery.version", e.sc.Cast.DeployVersion))
			add(model.ServiceDelivery, "INFO",
				fmt.Sprintf("[job:deploy] $ kubectl -n shop set image deploy/newsletter-worker worker=registry.rudisautotei.li/shop/newsletter-worker:%s", e.sc.Cast.DeployVersion),
				emit.Attrs("delivery.stage", "deploy", "deployment.environment", "production",
					"deployment.version", e.sc.Cast.DeployVersion))
			add(model.ServiceDelivery, "INFO",
				`deployment "newsletter-worker" successfully rolled out (3/3 pods ready in 41s)`,
				emit.Attrs("delivery.stage", "deploy", "deployment.version", e.sc.Cast.DeployVersion))
			add(model.ServiceDelivery, "INFO",
				"job:cleanup artifacts expire_in=1 week, registry retention=30d (gc schedule: daily 03:00)",
				emit.Attrs("delivery.stage", "cleanup", "artifact.retention", "30d"))
			add(model.ServiceNewsletter, "INFO",
				fmt.Sprintf("Test send to self: OK (1 recipient in %.1fs, %d bytes)",
					testSendStory.Seconds(), e.sc.Cast.MessageBytes),
				emit.Attrs("newsletter.test", true, "newsletter.recipients", 1))
		}
	case "campaign":
		if at == e.world.phaseStart("campaign") {
			add(model.ServiceNewsletter, "INFO",
				// The size is the *payload of one submission*, and the count is the
				// number of submissions. Saying "one message of N bytes" left the
				// arithmetic ambiguous in the worst place: a reader could conclude a
				// single SMTP transaction carried the campaign, when the wire shows
				// 12 400 of them - which is what actually filled the spool.
				fmt.Sprintf("Campaign %s started: %d recipients, %d bytes per submission",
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
		// The disclosure report and the CAB meeting are the *incident's* events, so
		// they exist only when the campaign actually leaked the recipients. Emitting
		// them unconditionally is the KI-30 bug: a control week whose brief says
		// nothing broke then contains a confirmed data-protection incident, and an
		// investigator is right to conclude the data contradicts itself.
		if at == e.world.phaseStart("cab-detection") &&
			e.res.Axes.RecipientDisclosure != scenario.DisclosureBCC {
			add(model.ServiceMail01, "INFO",
				"Mail von externer Adresse an <security@rudisautotei.li>: Newsletter-Verteiler offengelegt (gesendet Montagabend)",
				emit.Attrs("mailbox", "security@rudisautotei.li", "mail.direction", "inbound"))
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
				// The aftermath has to leave something behind: a statement that
				// takes an exclusive lock on a table the shop is reading has to
				// say so, or the outage has a trigger and no mechanism.
				add(model.ServicePostgres, "WARN",
					"lock wait: process 22914 still waiting for AccessExclusiveLock on relation "+
						"newsletter_recipients (transaction 8831) after 1180.421 ms",
					emit.Attrs("lock.type", "AccessExclusiveLock", "db.table", "newsletter_recipients",
						"db.statement", desc, "db.duration_ms", 1180))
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
	case "outage-unnoticed":
		// The database is where the outage happens, so the database log has to
		// describe it. Without these lines the audit line names the trigger and
		// nothing names the consequence: no statement duration, no connection
		// storm, no slow query - only the client's counters.
		if at == e.world.phaseStart("outage-unnoticed") && e.world.restoreNeeded() {
			add(model.ServicePostgres, "ERROR",
				"ERROR: canceling statement due to statement timeout after 30000 ms",
				emit.Attrs("db.statement", "SELECT r.id, r.email FROM newsletter_recipients r WHERE r.campaign_id = $1 ORDER BY r.id",
					"db.duration_ms", 30000, "error.type", "QueryCanceled"))
			add(model.ServicePostgres, "INFO",
				"duration: 30012.418 ms statement: SELECT r.id, r.email FROM newsletter_recipients r "+
					"WHERE r.campaign_id = $1 ORDER BY r.id",
				emit.Attrs("db.statement", "SELECT r.id, r.email FROM newsletter_recipients r WHERE r.campaign_id = $1 ORDER BY r.id",
					"db.duration_ms", 30012))
			add(model.ServicePostgres, "WARN",
				"connection storm: 96 clients waiting for a backend slot, 0 idle in transaction; "+
					"remaining connection slots are reserved for non-replication superuser connections",
				emit.Attrs("db.clients_waiting", 96, "db.clients_idle", 0))
			add(model.ServicePostgres, "ERROR",
				"could not receive data from client: Connection reset by peer",
				emit.Attrs("error.type", "connection_reset", "db.system", "postgresql"))
		}
	case "outage-noticed":
		// A failed rebuild and a failed rollback are part of the response to an
		// outage, so a variant in which the shop never went down must not produce
		// them. The phases exist in every variant - timings never change - which is
		// exactly why the *events* have to be gated on the fault.
		if at == e.world.phaseStart("outage-noticed") && e.world.restoreNeeded() {
			// The attempted rollback: a pipeline that fails on its own terms.
			// Nothing here says "rollback is impossible"; the job just fails.
			add(model.ServiceDelivery, "INFO",
				fmt.Sprintf("[job:rebuild] $ git log --oneline -1 %s", e.sc.Cast.PreviousVersion),
				emit.Attrs("delivery.stage", "build", "delivery.version", e.sc.Cast.PreviousVersion))
			add(model.ServiceDelivery, "ERROR",
				fmt.Sprintf("fatal: ambiguous argument '%s': unknown revision or path not in the working tree", e.sc.Cast.PreviousVersion),
				emit.Attrs("delivery.stage", "build", "delivery.version", e.sc.Cast.PreviousVersion))
			add(model.ServiceDelivery, "ERROR",
				"ERROR: job failed: exit status 128 (job:rebuild, pipeline #1189)",
				emit.Attrs("delivery.stage", "build", "delivery.pipeline", 1189, "error.type", "BuildFailed"))
		}
	case "artifact-rescue":
		if at == e.world.phaseStart("artifact-rescue") && e.world.restoreNeeded() {
			add(model.ServiceDelivery, "INFO",
				fmt.Sprintf("[job:rollback] $ crane manifest registry.rudisautotei.li/shop/newsletter-worker:%s", e.sc.Cast.PreviousVersion),
				emit.Attrs("delivery.stage", "deploy", "delivery.version", e.sc.Cast.PreviousVersion))
			add(model.ServiceDelivery, "ERROR",
				"job:rollback MANIFEST_UNKNOWN: manifest unknown (tag not found, last gc: 2024-11-08)",
				emit.Attrs("delivery.stage", "deploy", "delivery.version", e.sc.Cast.PreviousVersion,
					"error.type", "ImageNotFound"))
			add(model.ServiceDelivery, "ERROR",
				"ERROR: job failed: exit status 1 (job:rollback, pipeline #1190)",
				emit.Attrs("delivery.stage", "deploy", "delivery.pipeline", 1190, "error.type", "DeployFailed"))
		}
	case "restore":
		if !e.world.restoreNeeded() {
			// The shop never went down in this variant, so there is nothing to
			// restore and nothing to report.
			break
		}
		start := e.world.phaseStart("restore")
		switch at {
		case start:
			add(model.ServicePostgres, "WARN",
				fmt.Sprintf("Restore from backup %s started (pg_restore, 42 GB)", e.sc.Cast.BackupLabel),
				emit.Attrs("backup.label", e.sc.Cast.BackupLabel))
		case start + 40*time.Minute:
			add(model.ServiceShopWeb, "INFO", "Onlineshop wieder erreichbar, Datenstand Freitagabend",
				emit.Attrs("deployment.version", e.sc.Cast.PreviousVersion))
		}
	}

	// A crash-looping shop-api keeps logging while it is down.
	if !cur.ShopUp && (at%time.Minute)%5 == 0 {
		add(model.ServiceShopAPI, "ERROR", panicText(e.rng, at), emit.Attrs("error.type", "PanicError"))
	}
}

// orderSeqBase puts order numbers in the range a shop that has been running for
// years would use, so a rewound sequence looks like a real regression.
const orderSeqBase = 210000

// orderSyncEvery is how often the checkout connector compares its order
// sequence with the ERP.
const orderSyncEvery = 30 * time.Minute

// accountCheckout folds one minute of shop activity into the hourly report
// accumulators. It runs for collapsed idle minutes too, because the shop keeps
// selling at night and the next morning's report must include it.
func (e *engine) accountCheckout(cur Snapshot) {
	// A restore rewinds the counters, so only positive movement is somebody's
	// order; a rewind is not a negative hour.
	if d := cur.Orders - e.lastOrders; d > 0 {
		e.hourOrders += d
	}
	if d := cur.Revenue - e.lastRevenue; d > 0 {
		e.hourRevenue += d
	}
	if d := cur.CartsAbandoned - e.lastCarts; d > 0 {
		e.hourCarts += d
	}
	if cur.Orders > e.orderPeak {
		e.orderPeak = cur.Orders
	}
	e.lastOrders, e.lastRevenue, e.lastCarts = cur.Orders, cur.Revenue, cur.CartsAbandoned
}

// closeReportingHour closes the current sales hour at a wall-of-story hour
// boundary and returns the report line. It runs on every boundary, active or
// collapsed, so a night that emits nothing never inflates the next morning's
// numbers. The second return value is false when the boundary does not apply.
func (e *engine) closeReportingHour(at time.Duration) (ticketLine, bool) {
	if at <= 0 || at%time.Hour != 0 {
		return ticketLine{}, false
	}
	line := ticketLine{
		// The body carries no wall-clock label: the record's own timestamp is
		// the window, and the content must not depend on how the story was
		// compressed.
		body: fmt.Sprintf("Stundenbericht: %d Bestellungen, %.2f CHF Umsatz, %d abgebrochene Warenkörbe",
			int(math.Round(e.hourOrders)), e.hourRevenue, int(math.Round(e.hourCarts))),
		severity: "INFO",
		attrs: emit.Attrs("orders.count", int(math.Round(e.hourOrders)),
			"revenue.chf", math.Round(e.hourRevenue*100)/100,
			"carts.abandoned", int(math.Round(e.hourCarts))),
	}
	e.hourOrders, e.hourRevenue, e.hourCarts = 0, 0, 0
	return line, true
}

// checkoutLogs writes the shop's business-facing lines: the hourly sales report
// and the order-sequence check against the ERP. Both are output a real shop
// emits, and neither says that anything was lost — the numbers do.
func (e *engine) checkoutLogs(at time.Duration, ts time.Time, cur Snapshot, report ticketLine, hasReport bool, ev *tickEvents) {
	if hasReport {
		ev.logs = append(ev.logs, emit.Log{
			Service: model.ServiceCheckout, Time: ts, Severity: report.severity, Body: report.body, Attrs: report.attrs,
		})
	}

	if at <= 0 || at%orderSyncEvery != 0 {
		return
	}
	// The ERP knows the highest order number the shop ever reported. A restore
	// rewinds the shop's own sequence below that peak, and only new orders close
	// the gap; a healthy variant never diverges.
	local := orderSeqBase + int(cur.Orders)
	erp := orderSeqBase + int(e.orderPeak)
	severity := "INFO"
	if local < erp {
		severity = "WARN"
	}
	ev.logs = append(ev.logs, emit.Log{
		Service: model.ServiceCheckout, Time: ts, Severity: severity,
		Body: fmt.Sprintf("order-sync: local_seq=%d erp_seq=%d divergence=%d", local, erp, erp-local),
		Attrs: emit.Attrs("orders.local_seq", local, "orders.erp_seq", erp,
			"orders.divergence", erp-local),
	})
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
	// Both families of one service carry the same dimensions. A count without
	// http.request.method or server.address cannot be joined with the duration,
	// and a join that silently drops series is worse than no join at all.
	for _, key := range sortedKeys(ev.httpDur) {
		route, status, _ := cut3(key)
		out = append(out, emit.Metric{
			Service: model.ServiceShopWeb, Name: "http.server.request.duration",
			Unit: "s", Instrument: model.Histogram,
			Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs:     e.serverAttrs(model.ServiceShopWeb, route, status),
			Histogram: ev.httpDur[key],
		})
	}
	for _, key := range sortedKeys(ev.httpCount) {
		e.cumHTTP[key] += ev.httpCount[key]
	}
	for _, key := range sortedKeys(e.cumHTTP) {
		route, status, _ := cut3(key)
		out = append(out, emit.Metric{
			Service: model.ServiceShopWeb, Name: "http.server.request.count",
			Unit: "{request}", Instrument: model.Counter,
			Time: ts, Start: e.runStart, Value: e.cumHTTP[key],
			Attrs: e.serverAttrs(model.ServiceShopWeb, route, status),
		})
	}
	if m, ok := e.errorBudget(story, ts); ok {
		out = append(out, m)
	}
	if rate, ok := e.burnRate(story); ok {
		out = append(out, emit.Metric{
			Service: model.ServiceShopWeb, Name: "slo.burn_rate", Unit: "1",
			Instrument: model.Gauge, Time: ts, Value: rate,
			Attrs: map[string]string{
				"slo": "shop-availability", "slo.target": sloTargetName,
				"slo.window": "30d", "host.name": e.sc.Cast.ShopFQDN,
			},
		})
	}

	// Client latency is keyed internally by upstream *and* status, so both have
	// to reach the wire: emitting only the address collapsed three distinct
	// series into one label set and produced several points per timestamp, which
	// no Prometheus would accept and which hid the 5xx dimension of the latency.
	// Saturation for every HTTP tier, from Little's law: the requests in flight are
	// the arrival rate times the time each one takes. Latency alone cannot say
	// whether a tier is queueing behind its own work or waiting on a dependency;
	// this can, and it goes up while throughput goes down.
	for _, service := range []string{model.ServiceShopWeb, model.ServiceShopAPI,
		model.ServiceCatalog, model.ServiceCart} {
		out = append(out, emit.Metric{
			Service: service, Name: "http.server.active_requests", Unit: "{request}",
			Instrument: model.Gauge, Time: ts,
			Value: e.activeRequests(service, cur),
			Attrs: map[string]string{"server.address": e.serverAddress(service)},
		})
	}

	// The same pair, exported by every tier that handles the request: shop-api and
	// the services it calls. Identical label sets, so the two can be joined.
	for _, key := range sortedKeys(ev.serverDur) {
		service, route, status, _ := cut4(key)
		out = append(out, emit.Metric{
			Service: service, Name: "http.server.request.duration", Unit: "s",
			Instrument: model.Histogram, Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs: e.serverAttrs(service, route, status), Histogram: ev.serverDur[key],
		})
	}
	for _, key := range sortedKeys(ev.serverCount) {
		e.cumServer[key] += ev.serverCount[key]
	}
	for _, key := range sortedKeys(e.cumServer) {
		service, route, status, _ := cut4(key)
		out = append(out, emit.Metric{
			Service: service, Name: "http.server.request.count", Unit: "{request}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: e.cumServer[key],
			Attrs: e.serverAttrs(service, route, status),
		})
	}

	// The batch job and the pipelines report themselves: a CI/CD system and a
	// batch worker are services an operator alerts on, not only things they open
	// afterwards. SCENARIO §4 promises both families.
	for _, key := range sortedKeys(ev.jobDur) {
		job, outcome, _ := cut3(key)
		out = append(out, emit.Metric{
			Service: model.ServiceNewsletter, Name: "newsletter.job.duration", Unit: "s",
			Instrument: model.Histogram, Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs:     map[string]string{"newsletter.id": job, "outcome": outcome},
			Histogram: ev.jobDur[key],
		})
	}
	for _, key := range sortedKeys(ev.pipelineDur) {
		out = append(out, emit.Metric{
			Service: model.ServiceDelivery, Name: "delivery.pipeline.duration", Unit: "s",
			Instrument: model.Histogram, Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs:     map[string]string{"delivery.result": key},
			Histogram: ev.pipelineDur[key],
		})
	}
	e.cumPipelineFailures += ev.pipelineFailures
	if e.cumPipelineFailures > 0 {
		out = append(out, emit.Metric{
			Service: model.ServiceDelivery, Name: "delivery.build.failures", Unit: "{pipeline}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: e.cumPipelineFailures,
			Attrs: map[string]string{"delivery.stage": "deploy"},
		})
	}

	for _, key := range sortedKeys(ev.clientDur) {
		upstream, status, _ := cut3(key)
		out = append(out, emit.Metric{
			Service: model.ServiceShopAPI, Name: "http.client.request.duration",
			Unit: "s", Instrument: model.Histogram, Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs: map[string]string{"server.address": upstream + ".internal",
				"http.response.status_code": status},
			Histogram: ev.clientDur[key],
		})
	}
	for _, outcome := range sortedKeys(ev.campaignDur) {
		out = append(out, emit.Metric{
			Service: model.ServiceNewsletter, Name: "newsletter.message.submit.duration",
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
	// Rows and errors: what the database did, not only how long it took. The row
	// count is the one signal that separates a destructive statement from an
	// ordinary one, and the error classes say why a query failed.
	//
	// Every class and every operation is reported from the first scrape, with 0
	// if nothing has happened yet. Skipping the zeros until a class first fires is
	// the KI-23 bug in a cheaper disguise: `syntax` then appears six story minutes
	// into the outage already holding 2 160 accumulated errors, so its first point
	// carries a total that the preceding 103 scrapes never accounted for and
	// `increase()` over the series starts from a number nobody measured. A
	// cumulative counter reports what it has counted since it started, and these
	// are a fixed enumeration - unlike a reply code, which only exists once a
	// message has produced it.
	for i, op := range DBOpNames {
		out = append(out, emit.Metric{
			Service: model.ServicePostgres, Name: "db.client.rows_affected_total",
			Unit: "{row}", Instrument: model.Counter, Time: ts, Start: e.runStart,
			Value: cur.DBRowsAffected[i],
			Attrs: map[string]string{"db.operation.name": op, "db.system": "postgresql"},
		})
	}
	for i, class := range DBErrorTypes {
		out = append(out, emit.Metric{
			Service: model.ServicePostgres, Name: "db.client.query.errors_total",
			Unit: "{error}", Instrument: model.Counter, Time: ts, Start: e.runStart,
			Value: cur.DBQueryErrors[i],
			Attrs: map[string]string{"error.type": class, "db.system": "postgresql"},
		})
	}

	// Opt-in traps are named as literals here for the same reason as the rest of
	// the trap set: this package is imported by the CLI, so it cannot import it
	// back to share a constant.
	if e.nasty[nastyRedHerrings] {
		out = append(out, e.redHerrings(ts, cur)...)
	}

	// A connection is a whole connection, and the two series partition the pool:
	// rounding them separately would make used+idle one connection short of the
	// maximum, so the idle side is the remainder.
	poolMax := 40.0
	used := math.Floor(math.Min(poolMax, float64(cur.QueueActive)/40+6))
	// Waiting requests are what a slow shop looks like before the pool pins:
	// it has to track the shop's own latency, not the mail queue's depth.
	waiting := math.Floor(2 + 24*(cur.ShopLatency-1))
	if !cur.ShopUp {
		used = poolMax // the pool is exhausted while the API crash-loops
		waiting = 96   // and everything that arrives after it queues for a slot
	}
	out = append(out,
		emit.Metric{Service: model.ServicePostgres, Name: "db.client.connections.usage", Unit: "{connection}",
			Instrument: model.Gauge, Time: ts, Value: used,
			Attrs: map[string]string{"state": "used", "db.system": "postgresql"}},
		emit.Metric{Service: model.ServicePostgres, Name: "db.client.connections.max", Unit: "{connection}",
			Instrument: model.Gauge, Time: ts, Value: poolMax,
			Attrs: map[string]string{"db.system": "postgresql"}},
		emit.Metric{Service: model.ServicePostgres, Name: "db.client.connections.waiting", Unit: "{connection}",
			Instrument: model.Gauge, Time: ts, Value: waiting,
			Attrs: map[string]string{"state": "waiting", "db.system": "postgresql"}},
		emit.Metric{Service: model.ServicePostgres, Name: "db.client.connections.usage", Unit: "{connection}",
			Instrument: model.Gauge, Time: ts, Value: poolMax - used,
			Attrs: map[string]string{"state": "idle", "db.system": "postgresql"}},
	)

	// --- business -------------------------------------------------------------
	out = append(out,
		emit.Metric{Service: model.ServiceCheckout, Name: "shop.orders.completed", Unit: "{order}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: cur.Orders,
			Attrs: map[string]string{"channel": "web"}},
		emit.Metric{Service: model.ServiceCheckout, Name: "shop.revenue.total", Unit: "",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: cur.Revenue,
			Attrs: map[string]string{"currency": "CHF"}},
		// No `reason` label. The only value it ever carried was
		// `reason="checkout_failed"`, which is never true: carts accrue only while
		// the shop is up, and while the shop is up checkout succeeds. A label whose
		// single value is a lie is worse than no label - a student filtering on it
		// concludes checkouts are failing during a healthy baseline.
		emit.Metric{Service: model.ServiceCart, Name: "shop.cart.abandoned", Unit: "{cart}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: cur.CartsAbandoned,
			Attrs: map[string]string{}},
	)

	// --- newsletter -----------------------------------------------------------
	// The outcomes are terminal fates, not stages, so they partition the campaign:
	// delivered + blocked + bounced + pending == subscribers. A `sent` outcome -
	// how many messages were handed over - was a superset of the other three and
	// made the family sum to twice the campaign size, so it is gone: the number is
	// still on the campaign span and derivable as subscribers - pending.
	//
	// `pending` is the work the worker still has to hand over. It falls to zero
	// every time a campaign completes, so it is a gauge with its own name: a
	// counter family carries exactly one instrument, and a value that falls does
	// not belong in it.
	// A recipient is a whole person, so the fates are counted in whole recipients
	// and `pending` is what is left over rather than an independent number.
	// Rounding the four separately would leave the family a recipient short of
	// the campaign, which is exactly the drift a reader notices first.
	// Rounded, not floored: these are whole people, and the integrator carries
	// them as the float sum of per-step deliveries, which drifts by a few ten-
	// thousandths over seven thousand steps. Flooring that turned a *completed*
	// campaign into "12 399 of 12 400 delivered, one recipient pending forever" -
	// the off-by-one a reader notices first, and it was there in every round.
	blocked := math.Round(cur.Recipients[recipBlocked])
	delivered := math.Round(cur.Recipients[recipDelivered])
	bounced := math.Round(cur.Recipients[recipBounced])
	// The family describes *the campaign*, and `delivered` is every delivery the
	// MTA made - which in a bounce variant includes the backscattered DSNs the
	// rejection itself created. Capping the campaign's share at what the campaign
	// can still account for keeps the fates a partition without pretending those
	// deliveries did not happen; the clamp never raises a number, so it cannot
	// overstate progress.
	if ceiling := float64(e.sc.Cast.Subscribers) - blocked - bounced -
		math.Ceil(cur.CampaignLeft); delivered > ceiling {
		delivered = ceiling
	}
	if delivered < 0 {
		delivered = 0
	}
	pending := float64(e.sc.Cast.Subscribers) - blocked - delivered - bounced
	if pending < 0 {
		pending = 0
	}
	outcomes := []struct {
		name  string
		value float64
	}{
		{"blocked", blocked},
		{"delivered", delivered},
		{"bounced", bounced},
	}
	for _, o := range outcomes {
		out = append(out, emit.Metric{
			Service: model.ServiceNewsletter, Name: "newsletter.recipients", Unit: "{recipient}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: o.value,
			Attrs: map[string]string{"outcome": o.name, "newsletter.id": e.sc.Cast.NewsletterID},
		})
	}
	out = append(out, emit.Metric{
		Service: model.ServiceNewsletter, Name: "newsletter.campaign.pending", Unit: "{recipient}",
		Instrument: model.Gauge, Time: ts, Value: pending,
		Attrs: map[string]string{"newsletter.id": e.sc.Cast.NewsletterID},
	})

	// The disclosure as a series, so "refuse a campaign addressed to more than N
	// recipients" is a rule and not a query somebody has to remember. Before the
	// campaign the last message the worker built is the developer's own test
	// send, which has one recipient; from the campaign on it carries whatever
	// the variant does with the recipient list.
	headerRecipients := 1
	if story >= e.world.phaseStart("campaign") &&
		e.res.Axes.RecipientDisclosure == scenario.DisclosureToField {
		headerRecipients = e.sc.Cast.Subscribers
	}
	out = append(out, emit.Metric{
		Service: model.ServiceNewsletter, Name: "newsletter.message.header_recipients",
		Unit: "{recipient}", Instrument: model.Gauge, Time: ts, Value: float64(headerRecipients),
		Attrs: map[string]string{
			"newsletter.id":   e.sc.Cast.NewsletterID,
			"newsletter.mode": e.res.Axes.RecipientDisclosure,
		},
	})

	// --- relay: the shop's ordinary mail --------------------------------------
	// Every series the relay has ever reported is exported on every scrape, the
	// way a cumulative instrument behaves. A counter that disappears while its
	// sibling keeps going is indistinguishable from "no traffic" or from a
	// dropped scrape, and it makes rate() reset.
	for _, key := range sortedKeys(ev.relayCount) {
		e.cumRelay[key] += ev.relayCount[key]
	}
	for _, key := range sortedKeys(e.cumRelay) {
		kind, outcome, _ := cut3(key)
		out = append(out, emit.Metric{
			Service: model.ServiceMailRelay, Name: "messaging.client.messages.sent", Unit: "{message}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: e.cumRelay[key],
			Attrs: map[string]string{
				"messaging.email.kind": kind,
				"smtp.outcome":         outcome,
				"server.address":       e.sc.Cast.MailHost,
			},
		})
	}
	for _, key := range sortedKeys(ev.relayDur) {
		kind, outcome, _ := cut3(key)
		out = append(out, emit.Metric{
			Service: model.ServiceMailRelay, Name: "messaging.client.send.duration", Unit: "s",
			Instrument: model.Histogram, Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs: map[string]string{
				"messaging.email.kind": kind,
				"smtp.outcome":         outcome,
				"server.address":       e.sc.Cast.MailHost,
			},
			Histogram: ev.relayDur[key],
		})
	}

	// --- helpdesk -------------------------------------------------------------
	// The other half of the detection gap: the mail and shop signals say when the
	// machines knew, this says when a human did. It is the world's own count, so
	// it does not depend on how many ticket records the log chose to keep.
	out = append(out, emit.Metric{
		Service: model.ServiceTicketing, Name: "ticketing.tickets.created_total", Unit: "{ticket}",
		Instrument: model.Counter, Time: ts, Start: e.runStart, Value: cur.Tickets,
		Attrs: map[string]string{"helpdesk": "zammad", "host.name": e.sc.Cast.ShopFQDN},
	})

	// --- MTA ------------------------------------------------------------------
	// The shop's own relay submits on the same port as the campaign, so the two are
	// one stream on the wire and two streams in the accounting.
	submissionTotal := float64(cur.Submission) + e.relaySubmissions
	out = append(out,
		// The headline queue depth: everything in the queue, not only what is in
		// flight. A student who queries this one gets the queue, not a zero.
		// `mailq`'s own split, and the one that makes the mistake visible: the
		// deferred queue is what is stuck, the active queue is what is moving, and
		// the two together are the newsletter's backlog. A single total cannot say
		// which, and it cannot show that the campaign's deferred messages are what
		// starve the shop's submissions.
		//
		// There is deliberately *no* unlabelled total in this family. A total next
		// to its own parts is the overlap KI-03 removed from the newsletter
		// outcomes: `sum(postfix_qmgr_messages)` then reports a number no queue ever
		// held, and the sum doubles during exactly the incident it is watched for.
		// `sum by ()` over the labels *is* the total, and `messages_deferred` is gone
		// for the same reason - it was `queue="deferred"` under another name.
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.messages", Unit: "{message}",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.QueueByQueue[queueActive]),
			Attrs: map[string]string{"queue": Queues[queueActive], "host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.messages", Unit: "{message}",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.QueueByQueue[queueDeferred]),
			Attrs: map[string]string{"queue": Queues[queueDeferred], "host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.messages", Unit: "{message}",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.QueueByQueue[queueIncoming]),
			Attrs: map[string]string{"queue": Queues[queueIncoming], "host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.queue_bytes", Unit: "By",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.QueueBytes),
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.spool_used_bytes", Unit: "By",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.SpoolUsed),
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost, "spool": "/var/spool/postfix"}},
		// The limit itself, so fullness is a division of two series rather than
		// a constant copied out of the scenario.
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.spool_max_bytes", Unit: "By",
			Instrument: model.Gauge, Time: ts, Value: float64(e.spoolMaxBytes()),
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost, "spool": "/var/spool/postfix"}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.qmgr.queue_age_seconds", Unit: "s",
			Instrument: model.Gauge, Time: ts, Value: cur.QueueAge,
			Attrs: map[string]string{"queue": "deferred", "host.name": e.sc.Cast.MailHost}},
	)

	// One counter per reply code, and one per message fate. Both label sets are
	// mutually exclusive, so they sum to a meaningful denominator: an operator can
	// put 250 next to 450 and 550 and divide, which is the whole point of the
	// metric. A per-domain label is deliberately absent - an MTA cannot report it
	// without unbounded cardinality, and which domains refused the mail is a
	// question for the log.
	for i, code := range ReplyCodes {
		if v := cur.Replies[i]; v >= 0 {
			out = append(out, emit.Metric{
				Service: model.ServiceMail01, Name: "smtp.delivery.attempts_total", Unit: "{attempt}",
				Instrument: model.Counter, Time: ts, Start: e.runStart, Value: v,
				Attrs: map[string]string{"code": code, "host.name": e.sc.Cast.MailHost},
			})
		}
	}
	// The same attempts, labelled by what kind of receiver answered them. This is
	// the dimension the aggregate deliberately cannot carry (a per-domain counter
	// has unbounded cardinality) and the one an operator needs: a hard block and a
	// greylist are the same 5xx/4xx rate and completely different pages. Each
	// class reports from the first scrape - a class that appears only once it has
	// fired arrives holding a total nobody measured.
	for c := 0; c < numProviderClasses; c++ {
		class := ProviderClasses[c]
		out = append(out,
			emit.Metric{Service: model.ServiceMail01, Name: "smtp.delivery.provider_attempts_total",
				Unit: "{attempt}", Instrument: model.Counter, Time: ts, Start: e.runStart,
				Value: cur.AttemptsByClass[c],
				Attrs: map[string]string{"provider.class": class, "host.name": e.sc.Cast.MailHost}},
			// Rejections that mean "not you": IP reputation or sender policy.
			emit.Metric{Service: model.ServiceMail01, Name: "smtp.delivery.provider_permfail_total",
				Unit: "{attempt}", Instrument: model.Counter, Time: ts, Start: e.runStart,
				Value: cur.PermByClass[c],
				Attrs: map[string]string{"provider.class": class, "host.name": e.sc.Cast.MailHost}},
			// 4xx answers. A greylisting hold and a full mailbox both land here, and
			// neither is reputation damage - which is exactly why they are counted
			// apart from the permanent failures.
			emit.Metric{Service: model.ServiceMail01, Name: "smtp.delivery.provider_tempfail_total",
				Unit: "{attempt}", Instrument: model.Counter, Time: ts, Start: e.runStart,
				Value: cur.TempByClass[c],
				Attrs: map[string]string{"provider.class": class, "host.name": e.sc.Cast.MailHost}},
		)
	}
	// One outcome per message, plus the queue it is sitting in. The `queue` label
	// is what makes the counter comparable with the gauge: the deferred gauge
	// counts the messages a permanent error stopped, so those are counted under
	// queue="deferred" instead of being mixed with greylisting and local defers.
	for i, outcome := range DeliveryOutcomes {
		if i == outcomeDeferred {
			for _, q := range []struct {
				queue string
				value float64
			}{
				{"deferred", cur.Outcomes[i]},
				{"incoming", cur.DeferredTransient},
			} {
				out = append(out, emit.Metric{
					Service: model.ServiceMail01, Name: "smtp.delivery.result_total", Unit: "{message}",
					Instrument: model.Counter, Time: ts, Start: e.runStart, Value: q.value,
					Attrs: map[string]string{"outcome": outcome, "queue": q.queue,
						"host.name": e.sc.Cast.MailHost},
				})
			}
			continue
		}
		if v := cur.Outcomes[i]; v >= 0 {
			out = append(out, emit.Metric{
				Service: model.ServiceMail01, Name: "smtp.delivery.result_total", Unit: "{message}",
				Instrument: model.Counter, Time: ts, Start: e.runStart, Value: v,
				Attrs: map[string]string{"outcome": outcome, "host.name": e.sc.Cast.MailHost},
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
	out = append(out,
		emit.Metric{Service: model.ServiceMail01, Name: "dovecot.imap.login.attempts", Unit: "{attempt}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: e.loginAttempts,
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "dovecot.imap.login.failures", Unit: "{failure}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: e.loginFailures,
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost}},

		// What arrived and what reached a mailbox. The incident's headline symptom
		// is that delivery stops while mail keeps arriving, and without these two
		// that is only inferable from a queue that does not move.
		//
		// Split by origin, because the two streams share nothing but the MTA: a
		// submission comes from the shop's own relay on 587, inbound mail from the
		// outside world on 25. A delivery policy aimed at the campaign hits the
		// first one, and the shop's order confirmations stop with it - which is
		// invisible in an aggregate count.
		// The three series partition rather than overlap: submission + inbound is
		// the whole acceptance stream, so a student can add them up and get the
		// aggregate back. A total that is not the sum of its parts is worse than no
		// total, because it makes the split look decorative.
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.smtpd.messages_received_total",
			Unit: "{message}", Instrument: model.Counter, Time: ts, Start: e.runStart,
			Value: submissionTotal + float64(cur.InboundMTA),
			Attrs: map[string]string{"origin": "all", "host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.smtpd.messages_received_total",
			Unit: "{message}", Instrument: model.Counter, Time: ts, Start: e.runStart,
			Value: submissionTotal,
			Attrs: map[string]string{"origin": "submission", "host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.smtpd.messages_received_total",
			Unit: "{message}", Instrument: model.Counter, Time: ts, Start: e.runStart,
			Value: float64(cur.InboundMTA),
			Attrs: map[string]string{"origin": "inbound", "host.name": e.sc.Cast.MailHost}},
		// Local delivery has two fates, and they partition what it was asked to
		// do: `sent` is a mailbox write, `deferred` is one that could not happen.
		// A success ratio is a division of these two, which is what makes "no new
		// mail since Saturday" a number instead of a flatline.
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.local.status_total", Unit: "{message}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: cur.LocalDelivered,
			Attrs: map[string]string{"status": "sent", "host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "postfix.local.status_total", Unit: "{message}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: cur.LocalDeferred,
			Attrs: map[string]string{"status": "deferred", "host.name": e.sc.Cast.MailHost}},
	)

	// --- node -----------------------------------------------------------------
	// The shape a real node_exporter exports, because the lab cluster runs one:
	// one CPU series per core and mode, one filesystem series per mountpoint, and
	// no per-process labelling (the process collector reports the exporter's own
	// descriptors, not another process'). What keeps these apart from the
	// cluster's own series is the `instance` label, which the collector derives
	// from the resource's service.instance.id.
	for cpu := 0; cpu < numCPUs; cpu++ {
		for mode := 0; mode < numCPUModes; mode++ {
			out = append(out, emit.Metric{
				Service: model.ServiceMail01, Name: "node_cpu_seconds_total", Unit: "s",
				Instrument: model.Counter, Time: ts, Start: e.runStart,
				Value: cur.CPUSecondsByCore[cpu][mode],
				Attrs: map[string]string{
					"cpu":       strconv.Itoa(cpu),
					"mode":      CPUModes[mode],
					"host.name": e.sc.Cast.MailHost,
				},
			})
		}
	}
	// The counter's slope depends on how much story time a scrape covers, so in a
	// compressed replay rate() over it implies dozens of cores. The ratio does
	// not: it is the share of all cores spent in a mode over this step, it sums
	// to 1, and it reads the same at 1x and at 22x.
	for mode := 0; mode < numCPUModes; mode++ {
		out = append(out, emit.Metric{
			Service: model.ServiceMail01, Name: "node_cpu_utilization_ratio", Unit: "1",
			Instrument: model.Gauge, Time: ts, Value: cur.CPUUtil[mode],
			Attrs: map[string]string{
				"mode":      CPUModes[mode],
				"host.name": e.sc.Cast.MailHost,
			},
		})
	}
	for _, fs := range e.filesystems(cur) {
		attrs := map[string]string{
			"mountpoint": fs.mountpoint, "device": fs.device, "fstype": fs.fstype,
			"host.name": e.sc.Cast.MailHost,
		}
		// The four series node_exporter reports for one mountpoint. `avail` is the
		// unprivileged view and the one an alert belongs on; `free` includes the
		// root reserve, which is why the disk can be full for Postfix while a
		// gigabyte is still unallocated. Without `size` the ratio "how full" is
		// not computable from the data at all, only quotable from the answer key.
		out = append(out,
			emit.Metric{Service: model.ServiceMail01, Name: "node_filesystem_avail_bytes",
				Unit: "By", Instrument: model.Gauge, Time: ts, Value: float64(fs.avail),
				Attrs: attrs},
			emit.Metric{Service: model.ServiceMail01, Name: "node_filesystem_free_bytes",
				Unit: "By", Instrument: model.Gauge, Time: ts, Value: float64(fs.free()),
				Attrs: attrs},
			emit.Metric{Service: model.ServiceMail01, Name: "node_filesystem_size_bytes",
				Unit: "By", Instrument: model.Gauge, Time: ts, Value: float64(fs.size),
				Attrs: attrs},
			emit.Metric{Service: model.ServiceMail01, Name: "node_filesystem_files",
				Unit: "{inode}", Instrument: model.Gauge, Time: ts, Value: float64(fs.files),
				Attrs: attrs},
			emit.Metric{Service: model.ServiceMail01, Name: "node_filesystem_files_free",
				Unit: "{inode}", Instrument: model.Gauge, Time: ts, Value: float64(fs.filesFree),
				Attrs: attrs},
		)
	}
	out = append(out,
		// The process collector reads the exporter's *own* /proc entry, so these
		// are the exporter's descriptors out of its own limit. Reporting Postfix's
		// numbers under this name is the thing node_exporter cannot do, and it was
		// the reason a student could not tell whose exhaustion they were looking at.
		emit.Metric{Service: model.ServiceMail01, Name: "process_open_fds", Unit: "{file_descriptor}",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.ExporterOpenFDs),
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "process_max_fds", Unit: "{file_descriptor}",
			Instrument: model.Gauge, Time: ts, Value: float64(cur.ExporterFDMax),
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost}},
	)

	// --- account area ---------------------------------------------------------
	// Sign-in is the one place a shopper interacts with the shop by name, and it is
	// the shop-side surface of the mail outage: while reset mail cannot be
	// delivered, people retry the password they remember and the failure rate
	// climbs. Attempts are exported alongside failures so the two form a rate.
	out = append(out,
		emit.Metric{Service: model.ServiceCustomerAccount, Name: "customer.account.login.attempts",
			Unit: "{attempt}", Instrument: model.Counter, Time: ts, Start: e.runStart,
			Value: e.acctLoginAttempts,
			Attrs: map[string]string{"host.name": e.sc.Cast.ShopFQDN}},
		emit.Metric{Service: model.ServiceCustomerAccount, Name: "customer.account.login.failures",
			Unit: "{failure}", Instrument: model.Counter, Time: ts, Start: e.runStart,
			Value: e.acctLoginFailures,
			Attrs: map[string]string{"host.name": e.sc.Cast.ShopFQDN}},
		emit.Metric{Service: model.ServiceCustomerAccount,
			Name: "customer.account.password_reset.requested",
			Unit: "{request}", Instrument: model.Counter, Time: ts, Start: e.runStart,
			Value: e.acctPasswordResets,
			Attrs: map[string]string{"host.name": e.sc.Cast.ShopFQDN}},
	)

	// --- cluster --------------------------------------------------------------
	// The pod layer is emitted next to the host layer because both are always
	// present: a shop that runs in a cluster emits container metrics even on a
	// day when nothing breaks, and their absence is the tell that the dataset was
	// built for one incident rather than for a system.
	out = append(out, e.podMetrics(ts, cur)...)

	// --- postfix --------------------------------------------------------------
	// One series per daemon, because that is what a process collector reports and
	// because "which process is running out of descriptors" is the question. qmgr
	// is the one that climbs with the queue; master stays boring, and that
	// contrast is the signal.
	for p := 0; p < numPostfixProcs; p++ {
		name := PostfixProcesses[p]
		out = append(out,
			emit.Metric{Service: model.ServiceMail01, Name: "postfix.process.open_fds",
				Unit: "{file_descriptor}", Instrument: model.Gauge, Time: ts,
				Value: float64(cur.PostfixOpenFDs[p]),
				Attrs: map[string]string{"postfix.process": name, "host.name": e.sc.Cast.MailHost}},
			emit.Metric{Service: model.ServiceMail01, Name: "postfix.process.max_fds",
				Unit: "{file_descriptor}", Instrument: model.Gauge, Time: ts,
				Value: float64(cur.PostfixFDMax),
				Attrs: map[string]string{"postfix.process": name, "host.name": e.sc.Cast.MailHost}},
			emit.Metric{Service: model.ServiceMail01, Name: "postfix.process.uptime_seconds",
				Unit: "s", Instrument: model.Gauge, Time: ts,
				Value: cur.PostfixUptime[p],
				Attrs: map[string]string{"postfix.process": name, "host.name": e.sc.Cast.MailHost}},
		)
	}

	return wholeCounts(out)
}

// accountNetwork advances the red-herring receive counter one story minute. It
// runs per story minute, not per tick, so the total does not depend on how the
// story was compressed. The MTA stops accepting at RCPT once the spool is full,
// so the counter flattens *after* the queue started growing: a consequence, and
// one whose order a student can check.
func (e *engine) accountNetwork(cur Snapshot) {
	if cur.SpoolFull {
		e.netBytes += 60 // rejected at RCPT: almost nothing is received
		return
	}
	e.netBytes += 6100 // inbound mail and IMAP traffic
}

// spoolPath is where Postfix writes its queue, and it is also the mountpoint of
// the volume that fills: the spool is a dedicated filesystem on this host. Using
// one constant for both is what makes the log-to-metric join a lookup instead of
// a guess - the ENOSPC line's `filesystem.path` and the gauge's `mountpoint` are
// the same string, so a student who greps the error finds the series that agrees
// with it and not one of the other filesystems on the host.
const spoolPath = "/var/spool/postfix"

// nastyRedHerrings is the trap name shared with the --nasty flag.
const nastyRedHerrings = "redherrings"

// redHerrings emits the opt-in metrics that correlate with the incident without
// explaining it. Every one of them is resolvable from the data that is always
// present, which is the point: a student who alerts on any of them pages for the
// wrong reason, and can prove it afterwards.
func (e *engine) redHerrings(ts time.Time, cur Snapshot) []emit.Metric {
	out := make([]emit.Metric, 0, 8)

	// Locks: a bulk DELETE takes locks, so they spike with it and clear at once.
	waiting := 0.0
	if e.world.dbCommandAt >= 0 && cur.Story >= e.world.dbCommandAt &&
		cur.Story < e.world.dbCommandAt+2*time.Minute {
		waiting = 12
		e.lockWaits += 12
	}
	if !cur.ShopUp {
		waiting = 1
		e.lockWaits += 0.4
	}
	out = append(out,
		emit.Metric{Service: model.ServicePostgres, Name: "db.locks.waiting", Unit: "{lock}",
			Instrument: model.Gauge, Time: ts, Value: waiting,
			Attrs: map[string]string{"db.system": "postgresql", "lock.mode": "RowExclusiveLock"}},
		emit.Metric{Service: model.ServicePostgres, Name: "db.locks.waited_total", Unit: "{lock}",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: e.lockWaits,
			Attrs: map[string]string{"db.system": "postgresql", "lock.mode": "RowExclusiveLock"}},
	)

	// The DELETE itself: the fastest query in the incident window, which is
	// exactly why it looks harmless next to a 4 s IMAP fetch.
	if e.world.dbCommandAt >= 0 && cur.Story >= e.world.dbCommandAt {
		h := emit.NewHistogram(dbBuckets())
		h.Observe(0.041)
		out = append(out, emit.Metric{
			Service: model.ServicePostgres, Name: "db.client.query.duration",
			Unit: "s", Instrument: model.Histogram, Time: ts, Start: ts.Add(-e.in.Interval),
			Attrs:     map[string]string{"db.operation.name": "DELETE", "db.system": "postgresql"},
			Histogram: h,
		})
	}

	// Host pressure on the mail server. The spike is real and it is the *restart*
	// that causes it: rewriting the queue is CPU- and page-cache-heavy for the
	// minutes the rewrite runs. That is what makes it resolvable - it is
	// transient, and the queue it was supposed to fix is unchanged afterwards.
	relief := graceRestart(cur.Story, e.world.restartAt, e.world.res.Axes.Recovery)
	load := 0.4
	memAvail := int64(21 * 1024 * 1024 * 1024)
	if cur.SpoolFull {
		load = 0.7
	}
	if relief {
		load = 3.6
		memAvail = 6 * 1024 * 1024 * 1024
	}
	out = append(out,
		emit.Metric{Service: model.ServiceMail01, Name: "node_load1", Unit: "1",
			Instrument: model.Gauge, Time: ts, Value: load,
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "node_memory_available_bytes", Unit: "By",
			Instrument: model.Gauge, Time: ts, Value: float64(memAvail),
			Attrs: map[string]string{"host.name": e.sc.Cast.MailHost}},
		emit.Metric{Service: model.ServiceMail01, Name: "node_network_receive_bytes_total", Unit: "By",
			Instrument: model.Counter, Time: ts, Start: e.runStart, Value: e.netBytes,
			Attrs: map[string]string{"device": "eth0", "host.name": e.sc.Cast.MailHost}},
	)

	// The cache: a failed request never reaches it, so the hit ratio follows the
	// 5xx rate and returns the moment the 5xx stop. It is an effect that moves
	// with its cause rather than before it - the opposite of a leading indicator.
	hitRatio := 0.94
	if !cur.ShopUp {
		hitRatio = 0.68
	} else if cur.SpoolFull {
		hitRatio = 0.91
	}
	out = append(out, emit.Metric{
		Service: model.ServiceShopWeb, Name: "shop.cache.hit_ratio", Unit: "1",
		Instrument: model.Gauge, Time: ts, Value: hitRatio,
		Attrs: map[string]string{"cache": "varnish", "host.name": e.sc.Cast.ShopFQDN},
	})
	return out
}

// wholeCounts rounds counters of discrete things down to whole units.
//
// A message, a recipient, an order and an SMTP attempt are counted one at a
// time; a cumulative counter that reads 6606.4451 recipients is a rate stored
// where a total belongs, and any increase() over it accumulates the drift. The
// rule is the unit: a dimensionless `{thing}` count is an integer, while seconds
// and currency legitimately have fractions - a CPU really does accumulate 0.4 s
// in a 15 s scrape, and CHF really has cents.
func wholeCounts(in []emit.Metric) []emit.Metric {
	for i := range in {
		m := &in[i]
		if m.Instrument == model.Histogram {
			continue
		}
		if !strings.HasPrefix(m.Unit, "{") {
			continue
		}
		// Concurrency is a mean, not a stock: Little's law gives "0.3 requests in
		// flight" for a shop doing 3.2 rps at 85 ms, and rounding that to zero
		// would erase the signal it exists to carry. The same goes for a share of a
		// core: 0.22 cores is the measurement, and flooring it leaves every pod at
		// zero, which reads as "nothing runs here".
		if m.Name == "http.server.active_requests" || m.Name == "container.cpu.usage" {
			continue
		}
		m.Value = math.Floor(m.Value)
	}
	return in
}

// mountFS is one filesystem of the mail host, in the shape node_exporter
// reports it. Only the spool matters to the incident; the others exist so the
// host looks like a host and so a query for "the disk" has to say which one it
// means.
type mountFS struct {
	mountpoint string
	device     string
	fstype     string
	// size is the whole device, reserved blocks included.
	size int64
	// avail is what an unprivileged process may still write.
	avail int64
	// files and filesFree are the inode counts. The incident fills the spool on
	// bytes, not on inodes, and both series have to exist for that to be a
	// statement instead of an opinion.
	files     int64
	filesFree int64
}

// reserve is the ext4 root reserve: five percent of the device that only root
// may use. It is why the spool is full for Postfix while `free_bytes` still
// shows a gigabyte, and why an alert on "no space left" must be written on
// `avail_bytes` rather than on `free_bytes`.
func (m mountFS) reserve() int64 { return m.size / 20 }

// free is what the device reports as unallocated, reserve included.
func (m mountFS) free() int64 { return m.avail + m.reserve() }

// filesystems lists the mountpoints the node exporter would report. The spool is
// the one that fills; the rest have room to spare.
func (e *engine) filesystems(cur Snapshot) []mountFS {
	const gib = int64(1024 * 1024 * 1024)
	// The spool volume is sized so that the space Postfix may use is exactly the
	// documented 20 GiB: the reserve sits on top of it, the way an operator sizes
	// a volume and then keeps a root reserve.
	size := e.spoolMaxBytes() * 20 / 19
	// Files, not bytes: one queue file per message plus a few thousand system
	// files. A campaign of 12 400 messages is half a percent of the inodes.
	files := int64(1310720)
	queueFiles := int64(cur.QueueTotal) + 1024

	// The other two filesystems are *not* frozen. A host that wrote 45 000 log
	// lines during an incident has a /var/log that moves, and a value pinned to an
	// exact power of two across every scrape is the same "this is a formula" tell
	// the descriptor count had. The drift is the real direction - logs grow, the
	// root volume churns - plus a per-scrape wobble, all of it a hash of the story
	// step so a seed still reproduces byte for byte.
	step := int64(cur.Story / worldStep)
	wobble := func(salt int64, span int64) int64 {
		return int64(float64(span)*(fdNoise(step*17+salt)-0.5)) * 2
	}
	// 6 GiB volume, log rotation keeps roughly 2 GiB in use: avail sits near 4 GiB
	// and falls while a burst is being written.
	logUsed := int64(1900*gib/1000) + int64(float64(cur.Story.Hours())*float64(gib)/140.0)
	if cur.LocalBlocked {
		logUsed += int64(40 * gib / 1000) // the ENOSPC and deferral storm
	}
	logAvail := 6*gib - logUsed + wobble(3, 96*gib/1000)

	rootAvail := 17*gib - int64(float64(cur.Story.Hours())*float64(gib)/900.0) + wobble(11, 220*gib/1000)
	if rootAvail < gib {
		rootAvail = gib
	}
	return []mountFS{
		{spoolPath, "/dev/vdb1", "ext4", size, cur.FilesystemAvail,
			files, files - queueFiles},
		{"/", "/dev/vda1", "ext4", 20 * gib, rootAvail,
			1310720, 1310720 - 58000 - step*3},
		{"/var/log", "/dev/vdc1", "ext4", 6 * gib, logAvail,
			393216, 393216 - 12000 - step*4},
	}
}

// spoolMaxBytes is the space Postfix itself may use.
func (e *engine) spoolMaxBytes() int64 { return e.world.Facts().SpoolMax }

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// eventTime spreads an event over the wall interval its story granularity maps
// to, so a log line stays inside the minute (or second) it belongs to. A fixed
// wall jitter would be wrong in both extremes: in a 45-minute instant window a
// story minute is a few dozen milliseconds, and at 1x a story second is one
// wall second, so the whole stream would be shuffled by up to a minute.
func (e *engine) eventTime(at, gran time.Duration, r *rng.Source, kind string, sec int64, idx string) time.Time {
	base := e.clock.Timestamp(at)
	span := e.granSpan(at, gran)
	if span <= 0 {
		return base
	}
	offset := time.Duration(r.Float("offset", kind, strconv.FormatInt(sec, 10), idx) * float64(span))
	return e.atMost(base, offset)
}

// active reports whether signals are emitted at the story instant.
func (e *engine) active(at time.Duration) bool {
	seg, _ := e.in.Timeline.SegmentAt(at)
	return seg.Active()
}

// logScale keeps the per-minute caps meaningful when --volume is low.
func (e *engine) logScale() float64 { return math.Max(0.05, e.volume) }

// mailLogStride is how many campaign messages share one MTA log line. A global
// stride, rather than a per-minute cap, keeps a message's presence in the log
// independent of the compression window and of its position in its minute, so a
// retry line can name a message whose "queued as" line really exists.
func (e *engine) mailLogStride() int {
	if e.volume >= 1 {
		return 1
	}
	n := int(math.Round(1 / e.logScale()))
	if n < 1 {
		n = 1
	}
	return n
}

// atMost returns t+d, clamped to the story instant the current tick reached, so
// a timestamp derived by addition can never overshoot the wall clock.
func (e *engine) atMost(t time.Time, d time.Duration) time.Time {
	out := t.Add(d)
	if limit := e.clock.Timestamp(e.tickEnd); out.After(limit) {
		return limit
	}
	return out
}

// stepSpan is the wall duration of one story minute, as far as this tick has
// reached. Log lines are spread inside it so their order stays readable without
// leaving the minute they were produced in, whatever the compression.
func (e *engine) stepSpan(at time.Duration) time.Duration { return e.granSpan(at, worldStep) }

// granSpan maps one granularity of story time (a second, a minute) onto wall
// time, clamped to the story instant the current tick reached. The clamp is what
// keeps a live run honest: a story minute is a wall minute at 1x, but the tick
// that first crosses it is only 15 seconds in, and a record claiming to be 45
// seconds in the future is not something a real system can emit.
func (e *engine) granSpan(at, gran time.Duration) time.Duration {
	end := at + gran
	if e.tickEnd > at && e.tickEnd < end {
		end = e.tickEnd
	}
	span := e.in.Mapping.Offset(end) - e.in.Mapping.Offset(at)
	if span < 0 {
		return 0
	}
	return span
}

// queueID renders a Postfix-style queue id: ten uppercase hex characters that
// look arbitrary but are derived from the story instant, so they stay
// reproducible. Encoded names ("NL-2024-11" spelled in hex) would give the
// simulation away at first glance.
func (e *engine) queueID(at time.Duration, seq int) string {
	b := e.rng.Bytes(5, "queueid", strconv.FormatInt(int64(at/time.Minute), 10), strconv.Itoa(seq))
	return strings.ToUpper(hexID(b))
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

func httpBuckets() []float64 {
	return []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 10}
}

func dbBuckets() []float64 {
	return []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}
}

// pipelineBuckets covers a CI pipeline: a few story seconds in a compressed
// replay, minutes at 1x, and no pipeline that takes an hour.
func pipelineBuckets() []float64 {
	return []float64{5, 15, 30, 60, 120, 300, 600, 1800, 3600}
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

// cut4 splits a four-part key "a|b|c|d"; the last part may itself contain bars.
func cut4(key string) (string, string, string, string) {
	a, b, rest := cut3(key)
	c, d, _ := cut3(rest)
	return a, b, c, d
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

// ladderDelayFor renders the real time a message has been in the queue, the way
// Postfix prints it: 8h0m0s, 15m0s, 1h30m0s.
func ladderDelayFor(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Truncate(time.Minute)
	h := d / time.Hour
	m := (d % time.Hour) / time.Minute
	return fmt.Sprintf("%dh%dm0s", h, m)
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

// panicText is what a panicking shop-api logs. Every line has to be consistent
// with the error-class counter, which reports connection failures and nothing
// else: a `pq: syntax error` here would put a bad-SQL story in the logs that the
// metric contradicts, and reconciling the two is the exercise.
func panicText(r *rng.Source, at time.Duration) string {
	lines := []string{
		`panic: runtime error: invalid memory address or nil pointer dereference`,
		`pq: terminating connection due to administrator command`,
		`pq: canceling statement due to statement timeout`,
		`FATAL: password authentication failed for user "shop"`,
		`http: superfluous response.WriteHeader call`,
	}
	return lines[r.Intn(len(lines), "panic", strconv.FormatInt(int64(at/time.Minute), 10))]
}

// failureText is what a healthy shop's occasional 500 looks like: a dependency
// that timed out, a connection that was reset, an upstream that answered 503.
// None of it names the incident, because during a healthy period there is none.
func failureText(r *rng.Source, sec int64, idx string) string {
	lines := []string{
		`upstream catalog: context deadline exceeded after 2000ms`,
		`GET /api/v1/cart: connection reset by peer`,
		`upstream cart responded 503 Service Unavailable`,
		`postgres: pq: canceling statement due to statement timeout`,
	}
	return lines[r.Intn(len(lines), "failure", strconv.FormatInt(sec, 10), idx)]
}

func panicLine(snap Snapshot, r *rng.Source, sec int64, idx string) string {
	return panicText(r, time.Duration(sec)*time.Second)
}
