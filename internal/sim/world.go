package sim

import (
	"math"
	"time"

	"github.com/rudisstein/shop-sim/internal/model"
	"github.com/rudisstein/shop-sim/internal/scenario"
	"github.com/rudisstein/shop-sim/internal/timeline"
)

// worldStep is the story-time resolution of the state integration. It is fixed
// and independent of the run mode: a --speed 1 run and a --window 45m run
// integrate the same one-minute steps and therefore produce the same state
// sequence. Everything else (timestamps, tick spacing) is derived from it.
const worldStep = time.Minute

// Facts are the story constants the integrator needs.
type Facts struct {
	Subscribers    int
	Blocked        int
	MessageBytes   int64
	LocalMailBytes int64
	SpoolMax       int64
	OwnDomain      string
	Domains        []string // external domains, own domain is separate
}

// NewFacts derives the facts from the scenario cast.
func NewFacts(sc *scenario.Scenario) Facts {
	return Facts{
		Subscribers:    sc.Cast.Subscribers,
		Blocked:        sc.Cast.BlockedRecipients,
		MessageBytes:   sc.Cast.MessageBytes,
		LocalMailBytes: 18 * 1024,
		SpoolMax:       sc.Cast.SpoolMaxBytes,
		OwnDomain:      "rudisautotei.li",
		Domains:        append([]string{}, sc.Cast.ExternalDomains...),
	}
}

// retryLadder is the MTA retry schedule after the first failure: the classic
// 15m/30m/1h/2h/4h/8h/16h ladder. It is why one bad campaign keeps producing
// log lines for days.
var retryLadder = []time.Duration{
	15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour,
	4 * time.Hour, 8 * time.Hour, 16 * time.Hour,
}

// Domain coordinates. They are used to pick a plausible remote domain for a log
// line; they are deliberately *not* a dimension of any metric, because an MTA
// counter broken down by remote domain would have unbounded cardinality in
// production and is not something an exporter can report.
const (
	domainOther  = 0 // any external domain that accepts
	domainBlockA = 1 // the first blocking domain
	domainBlockB = 2 // the second blocking domain
	domainOwn    = 3
	numDomains   = 4
)

// Reply codes. Every SMTP transaction ends in exactly one of them, so the three
// counters are mutually exclusive and add up to the total: that is what makes an
// error ratio possible. The index is the label value; the enhanced DSN class
// (2.x.x/4.x.x/5.x.x) follows from the first digit and is not repeated as a
// second label.
// NodeCPU describes the host the collector runs on: four cores, and the modes a
// real node_exporter reports for each of them. Sliced this way the CPU counter
// can be joined with the cluster's own node_exporter instead of colliding with it.
const numCPUs = 4

// greyShare is the share of deliveries a receiver greylists on the first
// attempt. Real greylisting hits a few percent of a cold sender, and it is the
// reason a healthy mail queue is not empty.
const greyShare = 0.012

// greyHoldSteps is how many story minutes a greylisted message waits before its
// next attempt: the classic five-minute window.
const greyHoldSteps = 5

// averageOrderValue is what the shop books per completed order, in CHF. It is
// the whole relationship between shop.orders.completed and shop.revenue.total:
// the two are exported as separate counters, and this is the only thing that
// keeps their ratio meaningful.
const averageOrderValue = 94.5

// Postfix queue names, in `mailq` order. The split matters because they are not
// interchangeable: an active queue is work in progress, a deferred queue is work
// that has failed at least once, and incoming is mail that has not been routed.
// A single "messages" number cannot tell a stalled server from a busy one.
const (
	queueActive = iota
	queueDeferred
	queueIncoming
	numQueues
)

// Queues are the label values for postfix.qmgr.messages{queue}.
var Queues = [numQueues]string{"active", "deferred", "incoming"}

// Provider classes. This is the only dimension the delivery counters may carry
// about the *remote* side, and it is deliberately a closed three-value enum
// rather than a domain label: a per-domain counter has unbounded cardinality in
// production and no exporter reports it. The label exists because the four
// blocking outcomes are not interchangeable - a hard block and a greylist look
// identical in an aggregate rate and completely different in an alert, which is
// the mistake the delivery counters have to make possible.
const (
	providerBlocklist = iota // refuses this sender's IP outright, 550 on every attempt
	providerGreylist         // says 4xx first and means "come back later", then blocks
	providerOpen             // accepts
	numProviderClasses
)

// ProviderClasses are the label values for provider.class.
var ProviderClasses = [numProviderClasses]string{"blocklist", "greylist", "open"}

// greylistCode is what a greylisting receiver answers on the first contact: a
// 4xx with a DSN class that says "temporary", not "policy". It is the exact
// counter-example to "every 4xx from a provider is reputation damage".
const greylistCode = "450 4.2.0 Greylisted, try again later"

// mailboxFullCode is a per-recipient condition: the mailbox is over quota, which
// is neither this sender's reputation nor a permanent policy decision.
const mailboxFullCode = "452 4.2.2 Mailbox full"

// Postfix daemons whose descriptor table the postfix exporter reads. A real
// exporter reports each process group separately, because their limits and their
// usage differ by an order of magnitude: master holds sockets, qmgr holds a
// descriptor per queued file, local holds one per mailbox write in progress.
const (
	procMaster = iota
	procQMGR
	procLocal
	numPostfixProcs
)

// PostfixProcesses are the label values for postfix.process.*.
var PostfixProcesses = [numPostfixProcs]string{"master", "qmgr", "local"}

// CPU modes, in the order node_exporter and every dashboard built on it
// displays them. A host that reports only `user` is the first tell that the
// series was invented: `idle` is what makes `1 - rate(idle)` a utilisation, and
// `iowait` is what separates "busy" from "waiting for the disk" - which is the
// distinction this incident turns on.
const (
	cpuUser = iota
	cpuNice
	cpuSystem
	cpuIdle
	cpuIOWait
	cpuIrq
	cpuSoftirq
	cpuSteal
	numCPUModes
)

// CPUModes are the label values for node_cpu_seconds_total.
var CPUModes = [numCPUModes]string{
	"user", "nice", "system", "idle", "iowait", "irq", "softirq", "steal",
}

const (
	replyOK       = 0 // 250, accepted
	replyTempFail = 1 // 450, try again later
	replyPermFail = 2 // 550, rejected for good
	numReplies    = 3
)

// ReplyCodes are the label values, indexed like the counters above.
var ReplyCodes = [numReplies]string{"250", "450", "550"}

// Delivery outcomes, the message's fate as Postfix logs it.
const (
	outcomeDelivered = 0
	outcomeDeferred  = 1
	outcomeBounced   = 2
	numOutcomes      = 3
)

// DeliveryOutcomes are the label values for smtp.delivery.result_total.
var DeliveryOutcomes = [numOutcomes]string{"delivered", "deferred", "bounced"}

// Database statement kinds whose row counts are reported. A statement is
// counted one row at a time, which is what makes "this DELETE touched 12 400
// rows" a number an alert can fire on - and what makes the ordinary one-row
// housekeeping deletes invisible by comparison.
const (
	dbOpSelect = iota
	dbOpInsert
	dbOpUpdate
	dbOpDelete
	numDBRows
)

// DBOpNames are the label values for db.client.rows_affected_total.
var DBOpNames = [numDBRows]string{"SELECT", "INSERT", "UPDATE", "DELETE"}

// Query error classes. `timeout` is the background trickle of a healthy
// database; the other two only appear once the application is broken.
const (
	dbErrTimeout = iota
	dbErrConnection
	dbErrSyntax
	numDBErrors
)

// DBErrorTypes are the label values for db.client.query.errors_total. All three
// are reported from the first scrape, because this is a fixed enumeration and a
// class that only appears once it has fired arrives holding a total nobody
// measured. `syntax` reading 0 for the whole story is the answer to "is this a
// bad query", and it is only an answer because the series is there.
var DBErrorTypes = [numDBErrors]string{"timeout", "connection_reset", "syntax"}

// Recipient outcome indexes. These are terminal fates plus the work that is
// still pending, so the four partition the campaign.
const (
	recipBlocked = iota
	recipDelivered
	recipBounced
	recipPending
	numRecipients
)

// Snapshot is the world state at a story instant. All counters are cumulative;
// the engine derives per-tick deltas from them.
type Snapshot struct {
	Story time.Duration
	Phase string

	// Shop
	ShopUp         bool
	ShopLoad       float64 // request multiplier; users retry during an outage
	ShopLatency    float64 // latency multiplier
	ShopErrorRate  float64 // share of 5xx
	Orders         float64 // cumulative
	Revenue        float64 // cumulative, CHF
	CartsAbandoned float64 // cumulative

	// Mail
	QueueActive   int
	QueueDeferred int
	// QueueTotal is what `postqueue -p` prints first: every message in the queue,
	// in flight or waiting. The active count alone reads as "queue empty" while
	// thousands of messages are stuck.
	QueueTotal int
	// QueueByQueue is `mailq`'s own split by queue name: active messages are being
	// delivered now, deferred ones are waiting for another attempt, incoming is
	// mail that has arrived but has not been routed yet. Without the split, "the
	// queue is 6 600" cannot be turned into the question that matters - is it
	// stuck, or is it moving - and a single aggregate cannot show that the
	// newsletter's queue is starving the transactional one.
	QueueByQueue [numQueues]int
	// Submission and inbound are the two streams the MTA accepts on different
	// ports: submissions come from the shop's own relay and are what a settings
	// change hurts first; inbound is mail from outside. Merging them is how a
	// delivery change gets made "to fix the queue" and quietly stops the shop's
	// order confirmations.
	Submission int
	InboundMTA int
	// QueueAge is how long the oldest deferred message has been waiting, which is
	// the signal that turns "the queue never drains" into an alert.
	QueueAge  float64 // seconds
	SpoolUsed int64
	// QueueBytes is the footprint of the queue files. It is bounded by the spool
	// because the queue lives in it, not the other way round.
	QueueBytes   int64
	SpoolFull    bool
	LocalBlocked bool
	// MailNoticed is true once the story has reached the point where staff
	// realise mail is missing. The ticket subjects are gated on it, not on
	// LocalBlocked: the machines knew on Saturday, the humans only noticed on
	// Monday, and that gap is the incident's central teaching point.
	MailNoticed    bool
	IMAPLatency    float64
	LoginFailure   float64
	CampaignLeft   float64
	Inbound        float64 // cumulative messages handed to the MTA
	LocalDelivered float64 // cumulative messages written to a mailbox
	// LocalDeferred is the complement: local messages that could not be written.
	// Sent + deferred is what local delivery was asked to do, which is the
	// denominator a delivery SLI needs.
	LocalDeferred  float64
	Sends          float64 // cumulative SMTP transactions started
	DeliveredTotal float64 // cumulative
	BouncedTotal   float64 // cumulative
	DeferredTotal  float64 // cumulative
	// DeferredTransient is the greylisting and local-defer population: also
	// outcome="deferred" in Postfix, but a different set of messages from the ones
	// the queue gauge counts.
	DeferredTransient float64
	PermanentErrors   float64 // cumulative 550 answers
	// Attempts and permanent rejections per provider class. The split is what
	// makes "which provider is refusing us, and how" answerable; an aggregate
	// rate cannot tell a greylist from a blocklist.
	AttemptsByClass [numProviderClasses]float64
	PermByClass     [numProviderClasses]float64
	// TempByClass counts the 4xx answers that are *not* reputation: a greylisting
	// hold, or a full mailbox. They are attempts, not fates.
	TempByClass [numProviderClasses]float64

	// Node level
	FilesystemAvail int64
	// ExporterOpenFDs and ExporterFDMax are the node exporter's *own* process
	// collector: a small Go program that holds a handful of descriptors. Postfix's
	// descriptors are a different process and are reported by the postfix
	// exporter below, because node_exporter cannot read another process's table.
	ExporterOpenFDs int
	ExporterFDMax   int
	// PostfixOpenFDs is the descriptor usage of each Postfix daemon, in the order
	// of the process constants. A real exhaustion rises with queued work: every
	// queue file and every active delivery holds a descriptor.
	PostfixOpenFDs [numPostfixProcs]int
	// PostfixFDMax is the hard limit each daemon is started with.
	PostfixFDMax int
	// PostfixUptime is the age of each daemon in seconds. It falls to zero when
	// the service is restarted, which is the only way a restart is visible
	// without grepping for the one log line that announces it.
	PostfixUptime [numPostfixProcs]float64
	CPULoad       float64 // cores busy at this instant
	CPUSeconds    float64 // cumulative CPU seconds, integrated over story time
	// CPUSecondsByCore is the same total broken down the way node_exporter
	// reports it: one cumulative series per cpu and mode, with the cores doing
	// measurably different amounts of work. Sharing one aggregate value across
	// every `cpu` label made four cores move in lockstep, which no host does.
	CPUSecondsByCore [numCPUs][numCPUModes]float64
	// CPUUtil is the instantaneous share of all cores spent in each mode, so it
	// sums to 1. A counter's slope depends on how compressed the replay is; this
	// does not, which is why it exists.
	CPUUtil [numCPUModes]float64

	// Database. Both are cumulative, so a rate over them is an error ratio and a
	// single statement's row count stays visible next to the background.
	DBRowsAffected [numDBRows]float64
	DBQueryErrors  [numDBErrors]float64

	// Tickets
	TicketRate float64 // per minute at this instant
	Tickets    float64 // cumulative

	// Cumulative counters. One reply code per SMTP transaction, so the three add
	// up to the number of transactions; one outcome per message.
	Replies    [numReplies]float64
	Outcomes   [numOutcomes]float64
	Recipients [numRecipients]float64
}

// World integrates the incident once and answers state queries by story time.
type World struct {
	facts   Facts
	res     scenario.Resolution
	tl      *timeline.Timeline
	samples []Snapshot

	campaignStart time.Duration
	restartAt     time.Duration
	dbCommandAt   time.Duration
	restoreAt     time.Duration // the shop returns at this instant
	storyEnd      time.Duration
}

// NewWorld integrates the world state over the (already clipped) timeline.
func NewWorld(sc *scenario.Scenario, res scenario.Resolution, tl *timeline.Timeline) *World {
	w := &World{
		facts:         NewFacts(sc),
		res:           res,
		tl:            tl,
		storyEnd:      tl.Story,
		campaignStart: -1,
		restartAt:     -1,
		dbCommandAt:   -1,
		restoreAt:     -1,
	}
	for _, seg := range tl.Segments {
		switch seg.Phase.ID {
		case "campaign":
			w.campaignStart = seg.Start
		case "mta-restart":
			w.restartAt = seg.Start
		case "db-command":
			w.dbCommandAt = seg.Start
		case "restore":
			// The shop stays broken until 40 percent into the restore.
			w.restoreAt = seg.Start + seg.Duration()*2/5
		}
	}
	w.samples = make([]Snapshot, int(tl.Story/worldStep)+2)
	w.integrate()
	return w
}

// At returns the state at the given story offset.
func (w *World) At(story time.Duration) Snapshot {
	i := int(story / worldStep)
	if i < 0 {
		i = 0
	}
	if i >= len(w.samples) {
		i = len(w.samples) - 1
	}
	return w.samples[i]
}

// StoryEnd is the story length the world covers.
func (w *World) StoryEnd() time.Duration { return w.storyEnd }

// campaignDoneAt is the story instant at which the last newsletter message was
// handed to the MTA, or -1 when the campaign never finished (the spool filling
// up blocks the worker, which is exactly what happens in the incident). It
// bounds the batch job span the newsletter worker reports.
func (w *World) campaignDoneAt() time.Duration {
	if w.campaignStart < 0 {
		return -1
	}
	for i := int(w.campaignStart / worldStep); i < len(w.samples); i++ {
		if w.samples[i].Recipients[recipPending] <= 0 {
			return time.Duration(i) * worldStep
		}
	}
	return -1
}

// lastSubmitAt is the story instant of the last message the worker handed to
// the MTA, or -1 before the campaign starts. In the incident the worker keeps
// submitting past the campaign phase until the spool blocks it, so this is what
// the batch job span has to cover: a job that ends while its own children are
// still starting would be an instrumentation bug, not a signal.
func (w *World) lastSubmitAt() time.Duration {
	if w.campaignStart < 0 {
		return -1
	}
	first := int(w.campaignStart / worldStep)
	last := -1
	for i := first + 1; i < len(w.samples); i++ {
		if w.samples[i].Sends > w.samples[i-1].Sends {
			last = i
		}
	}
	if last < 0 {
		return -1
	}
	return time.Duration(last) * worldStep
}

// Facts exposes the story constants.
func (w *World) Facts() Facts { return w.facts }

// SubmitStory is the story instant at which the campaign message with the given
// sequence number was handed to the MTA. The queue id of a message is derived
// from its submission minute, so this is what lets a later retry line name the
// same queue entry the "queued as" line carried.
func (w *World) SubmitStory(seq int) time.Duration {
	for i := 1; i < len(w.samples); i++ {
		if int(w.samples[i].Sends) > seq {
			return w.samples[i].Story
		}
	}
	return w.samples[len(w.samples)-1].Story
}

// OutcomeRange is the sequence-number range of the campaign messages that
// reached one terminal outcome during the story minute ending at `at`.
// Newsletters are numbered in submission order, so a range is enough to name the
// message an event is about - which is what lets a retry line carry the same
// recipient and queue id as the "queued as" line it belongs to.
func (w *World) OutcomeRange(at time.Duration, outcome int) (first, count int) {
	i := int(at / worldStep)
	if i < 0 || i >= len(w.samples) {
		return 0, 0
	}
	cur := w.samples[i].Recipients[outcome]
	prev := 0.0
	if i > 0 {
		prev = w.samples[i-1].Recipients[outcome]
	}
	return int(prev), int(cur - prev)
}

// Resolution exposes the fault set the world was integrated with.
func (w *World) Resolution() scenario.Resolution { return w.res }

func (w *World) integrate() {
	f := w.facts
	dt := worldStep.Seconds()

	const (
		sendRate = 3.0 // campaign messages per second (3.1 MB each, ~75 Mbit/s of the uplink)
		// Deliveries are bounded by concurrency, not by the sender: four parallel
		// SMTP transactions, each taking ~1.6 s for a 3.1 MB message over a
		// contended uplink. That is ~2.5/s against a 3/s sender, so even a
		// *healthy* campaign builds a backlog and drains it afterwards - which is
		// what a queue is for. Making the two rates equal let every message appear
		// and disappear inside one integration step, so the queue gauge read zero
		// and the spool gauge did not move while 12 755 messages went through them.
		drainConcurrency = 4
		drainResidence   = 1600 * time.Millisecond
		localRate        = 40.0 / 86400.0 // shared mailboxes, messages per second
	)

	blockedShare := 0.0
	if f.Subscribers > 0 {
		blockedShare = float64(f.Blocked) / float64(f.Subscribers)
	}

	var (
		queued        float64 // messages in the spool
		blockedQueued float64 // of those, the ones a 550 will never let go
		// greyRing is the greylisting hold, one slot per story minute: what entered
		// the hold greyHoldSteps minutes ago is released now. It is the only state
		// the transient deferrals need, and being a ring it cannot grow.
		greyRing     [greyHoldSteps]float64
		localQueued  float64
		campaignLeft = float64(f.Subscribers)
		spoolFull    bool
		localBlocked bool

		// attempts and answers per provider class
		attemptsByClass [numProviderClasses]float64
		permByClass     [numProviderClasses]float64
		tempByClass     [numProviderClasses]float64

		// cumulative counters
		cpuSeconds float64
		cpuByCore  [numCPUs][numCPUModes]float64
		sends      float64
		// submissions is what the shop handed over (the campaign); external is what
		// arrived from outside. They come in on different ports from different
		// senders, and a delivery-policy change hurts the first one first.
		submissions float64
		external    float64
		inbound     float64
		delivered   float64
		bounced     float64
		deferred    float64
		perm550     float64
		// deferredStuck counts the messages that are in the deferred queue because a
		// permanent error stopped them. It is the population the queue gauge
		// describes, so the two can be put next to each other; greylisting and
		// local defers are a different population and stay separate.
		deferredStuck float64
		// Terminal campaign outcomes. They are counted where the fate is decided,
		// not derived from a queue depth, so they partition the campaign:
		// delivered + blocked + bounced + pending == subscribers. A queue depth
		// cannot serve that purpose: it is how much is stuck *now*, and drops to
		// zero once the relay honours the 550 and generates the bounce.
		campBlocked float64
		campBounced float64
		tickets     float64
		dbRows      [numDBRows]float64
		dbErrors    [numDBErrors]float64
		orders      float64
		revenue     float64
		carts       float64
		// localDelivered and localDeferred count mailbox fates. The headline
		// symptom is that delivery stops, and a flatline is only a symptom if its
		// complement is visible: the two partition what local delivery was asked
		// to hand over, so their ratio is the delivery SLI.
		localDelivered float64
		localDeferred  float64

		// newly blocked messages per step, needed for the retry ladder
		newBlocked = make([]float64, len(w.samples))

		// firstBlockedAt is when the oldest message still in the queue was given
		// its permanent error.
		firstBlockedAt = time.Duration(-1)
		// firstDeferredAt is when the deferred queue last went from empty to
		// non-empty, whatever put a message there. The age is measured from it.
		firstDeferredAt = time.Duration(-1)

		// The last backup predates the deploy: after the restore, the order counter
		// falls back to this value. That is a real counter reset, not a gap, and it
		// is what the "data loss" exercise has to find.
		backupOrders  float64
		backupRevenue float64
		deployStart   = w.phaseStart("deploy")

		fault   = w.res.Axes.MTAFault
		driver  = w.res.Axes.QueueDriver
		isFlood = driver == scenario.QueueNewsletterFlood
	)

	for i := range w.samples {
		story := time.Duration(i) * worldStep
		phase := w.tl.PhaseAt(story)
		s := Snapshot{Story: story, Phase: phase.ID, ShopUp: true}

		// ---- what feeds the queue ------------------------------------------------------
		// The campaign leaves the newsletter worker only once the story reaches
		// it: before that the MTA carries its everyday mail and nothing else.
		// A clipped timeline that no longer contains the phase keeps the old
		// behaviour, because there the flood is already in flight when the clip
		// starts and the queue must look full from the first sample.
		campaignLive := w.campaignStart < 0 || story >= w.campaignStart
		// What the disk really holds at the start of this step, and therefore how
		// many more messages it can take. The restart's rewrite changes what the
		// filesystem *reports*; it does not make the queued mail smaller, so the
		// admission test uses the real footprint. That is why the campaign stays
		// blocked after the restart, which is the whole point of the false hope.
		spoolNow := int64((queued+localQueued)*float64(f.MessageBytes)) + f.LocalMailBytes
		room := float64(0)
		if free := f.SpoolMax - spoolNow; free > 0 {
			room = float64(free) / float64(f.MessageBytes)
		}
		spoolFull = spoolNow >= f.SpoolMax-(f.MessageBytes*20)

		var sendsThisStep float64
		if campaignLive && campaignLeft > 0 && room > 0 {
			rate := sendRate
			if !isFlood {
				rate = 0.05 // a normal trickle of legitimate mail
			}
			sendsThisStep = rate * dt
			if sendsThisStep > campaignLeft {
				sendsThisStep = campaignLeft
			}
			// A message that does not fit is refused by the MTA, and the worker is
			// blocked until room appears: that stall is the incident.
			if sendsThisStep > room {
				sendsThisStep = room
			}
			nb := sendsThisStep * blockedShare
			queued += sendsThisStep
			blockedQueued += nb
			campaignLeft -= sendsThisStep
			sends += sendsThisStep
			inbound += sendsThisStep
			submissions += sendsThisStep
		}
		newBlocked[i] = blockedQueued
		if firstBlockedAt < 0 && blockedQueued > 0 {
			firstBlockedAt = story
		}

		// ---- the MTA honouring (or ignoring) a permanent 550 ---------------------------
		// Counts the messages that reach a ladder step during this integration step.
		// Analytic, so thousands of stuck messages stay O(steps). The ladder index
		// matters: step 0 is the first retry, which is where a greylisting receiver
		// answers 4xx instead of 5xx.
		retriesThisStep := float64(0)
		firstRetry := float64(0)
		for step, delay := range retryLadder {
			lag := int(delay / worldStep)
			if i-lag-1 < 0 {
				continue
			}
			// Clamped per rung: a variant that honours the rejection clears the
			// blocked set, so a rung's delta can be negative. Negative retries are
			// not a thing, and a counter built from them would fall.
			n := newBlocked[i-lag] - newBlocked[i-lag-1]
			if n < 0 {
				n = 0
			}
			retriesThisStep += n
			if step == 0 {
				firstRetry = n
			}
		}
		// The two blocking domains split the blocked recipients evenly, and they
		// are different kinds of block. Counting them apart is what makes "which
		// provider, and how" answerable; an aggregate rate cannot tell a greylist
		// from a blocklist.
		const half = 0.5
		// Clamped, because a variant that *honours* the rejection empties the
		// blocked set every step: a negative delta there is "the queue was cleared",
		// not negative traffic, and a counter may never go backwards.
		firstSendsThisStep := float64(0)
		if i > 0 {
			if d := newBlocked[i] - newBlocked[i-1]; d > 0 {
				firstSendsThisStep = d
			}
		}
		switch fault {
		case scenario.MTAFaultRetryOn550:
			// The bug: a permanent error does not remove the message. The greylister's
			// first retry is still a 450, so it is not a 550 and must not be counted
			// as one - otherwise the per-class permanent failures and
			// `attempts_total{code="550"}` describe different totals, and reconciling
			// the two is exactly what a student is asked to do.
			attemptsByClass[providerBlocklist] += firstSendsThisStep*half + retriesThisStep*half
			attemptsByClass[providerGreylist] += firstSendsThisStep*half + retriesThisStep*half
			// A greylisting receiver answers the first contact with a 4xx and only
			// refuses on the retry, so its 450 arrives *before* its 550 - the order a
			// dashboard that merges the providers destroys.
			tempByClass[providerGreylist] += firstSendsThisStep * half
			permByClass[providerBlocklist] += retriesThisStep * half
			if perm := retriesThisStep * half; perm > firstRetry*half {
				permByClass[providerGreylist] += perm - firstRetry*half
			}
			perm550 += retriesThisStep - firstRetry*half
			if i > 0 {
				stuck := newBlocked[i] - newBlocked[i-1]
				campBlocked += stuck
				deferredStuck += stuck
			}
		case scenario.MTAFaultBounceAfter5xx:
			// Correct behaviour: the message leaves the queue, a bounce is generated,
			// and the bounce itself arrives as new inbound mail (backscatter). The
			// greylister still holds first, so the 450/550 order survives here too,
			// and both classes end up refusing: the permanent failures partition the
			// blocked messages and their sum is the 550 total.
			attemptsByClass[providerBlocklist] += blockedQueued * half
			attemptsByClass[providerGreylist] += blockedQueued * half
			tempByClass[providerGreylist] += blockedQueued * half
			permByClass[providerBlocklist] += blockedQueued * half
			permByClass[providerGreylist] += blockedQueued * half
			if blockedQueued > 0 {
				perm550 += blockedQueued
				bounced += blockedQueued
				campBounced += blockedQueued
				inbound += blockedQueued
				external += blockedQueued // backscatter arrives from outside
				queued -= blockedQueued
				blockedQueued = 0
			}
		case scenario.MTAFaultNone:
			// Nothing is rejected; the queue drains normally. No permanent failure is
			// ever attributed to a provider class, so a healthy week reports zero
			// rejections instead of the ones a fault variant would have produced.
			blockedQueued = 0
		}

		// ---- deliveries ----------------------------------------------------------------
		// Deliveries always proceed, even when the spool is full: each delivery frees
		// 3.1 MB, which the relay immediately fills again. That sawtooth is what keeps
		// the spool at 100 percent instead of deadlocking.
		deliverable := queued - blockedQueued
		if deliverable < 0 {
			deliverable = 0
		}
		n := float64(drainConcurrency) * dt / drainResidence.Seconds()
		if n > deliverable {
			n = deliverable
		}
		queued -= n
		// A fraction of every batch answers 450 and is tried again later. Those
		// messages spend the hold in the *deferred* queue, which is where Postfix
		// puts them: `postqueue -p` lists a greylisted message under `deferred`
		// whether the reason was a 4xx or a pile of 5xx. Counting the deferral only
		// as a counter and never as a queue stock made the deferred gauge read a
		// flat zero through a control week's 148 tempfails - and the queue-depth
		// alert the exercise asks for could never have fired there.
		grey := n * greyShare
		deferred += grey
		inbound += grey
		external += grey // a greylisted message comes back as inbound mail
		// This is a receiver holding the first contact and accepting on the retry,
		// so it belongs to the open class. The blocking greylister is a different
		// animal - it holds and then refuses, which is counted in the fault switch.
		// Keeping them apart is what makes "4xx that ends in 250" and "4xx that
		// ends in 550" two different readings.
		attemptsByClass[providerOpen] += n
		tempByClass[providerOpen] += grey
		// Nothing is left in a hold when the capture ends: a five-minute retry that
		// would have expired after the last scrape is an artefact of where the
		// window closes, not a fact about the system. Without this the control
		// week's campaign ends a recipient short of complete, and the fates - which
		// partition the campaign by construction - read as a stuck `pending = 1`.
		if w.storyEnd-story <= time.Duration(greyHoldSteps+2)*worldStep {
			delivered += n
			for slot := range greyRing {
				delivered += greyRing[slot]
				greyRing[slot] = 0
			}
		} else {
			delivered += n - grey
			// Whoever entered the hold greyHoldSteps minutes ago is accepted on the
			// re-attempt now, so each message is counted as delivered exactly once -
			// now or after the hold - and only the resulting *stock* is new. That
			// stock is what the deferred gauge reads.
			slot := i % greyHoldSteps
			delivered += greyRing[slot]
			greyRing[slot] = grey
		}
		// Whoever entered the hold greyHoldSteps minutes ago is accepted on the
		// re-attempt now. Each message is therefore counted as delivered exactly
		// once - now or after the hold - so the terminal fate totals are unchanged
		// and only the resulting *stock* is new. That stock is what the deferred
		// gauge reads.
		slot := i % greyHoldSteps
		delivered += greyRing[slot]
		greyRing[slot] = grey
		transientQueued := 0.0
		for _, held := range greyRing {
			transientQueued += held
		}

		// ---- local mail ----------------------------------------------------------------
		// Shared mailboxes receive a normal trickle; the helpdesk flood raises it.
		rate := localRate
		if phase.ID == "imap-degradation" || phase.ID == "cab-detection" {
			rate *= 3
		}
		if localBlocked {
			// Nothing can be written to the spool: every inbound local message defers.
			inbound += rate * dt
			external += rate * dt
			deferred += rate * dt
			localDeferred += rate * dt
		} else {
			inbound += rate * dt
			external += rate * dt
			localDelivered += rate * dt
		}

		// ---- spool ----------------------------------------------------------------------
		// A queue is made of files, so the footprint counts whole ones: half a message
		// in the model is one queue file on disk, and rounding it away made the spool
		// gauge byte-identical across a campaign of 12 755 messages - a disk that
		// never moves while mail flows is the tell that nobody is measuring it.
		queueFiles := math.Ceil(queued + localQueued + transientQueued)
		queueBytes := int64(queueFiles) * f.MessageBytes
		spoolUsed := queueBytes + f.LocalMailBytes
		if spoolUsed >= f.SpoolMax {
			spoolUsed = f.SpoolMax
			spoolFull = true
		}
		if spoolFull && spoolUsed < f.SpoolMax-(f.MessageBytes*20) {
			spoolFull = false
		}
		if graceRestart(story, w.restartAt, w.res.Axes.Recovery) {
			// The false hope. While a message waits for its next attempt the MTA
			// keeps the attempt copy alongside the queue file, and the rewrite
			// collapses every one of those back to a single file - so the
			// filesystem reports room again while every message is still queued,
			// which is why messages_deferred never drops. Without this the spool
			// would stay pinned at 100 % and the restart would be invisible in
			// node_filesystem_avail_bytes and in the smtpd log.
			//
			// The amount is derived from the queue, not from the disk: a value that
			// lands on a round fraction of the spool size reads as a clamp rather
			// than a measurement, and a reader is right to distrust it.
			// The relief follows the number of stuck messages, which is what leaves
			// the copies behind - not the size of the disk, which would put the dip
			// on the same round boundary every run.
			if freed := int64(blockedQueued) * f.MessageBytes / attemptCopyDivisor; freed > 0 {
				if compacted := spoolUsed - freed; compacted > 0 && compacted < spoolUsed {
					spoolUsed = compacted
				}
			}
			spoolFull = false
		}
		// Local delivery needs real room: at 95 percent the mailbox write fails, and it
		// only recovers once a quarter of the spool is free again.
		fullness := float64(spoolUsed) / float64(f.SpoolMax)
		if fullness >= 0.95 {
			localBlocked = true
		} else if fullness < 0.75 {
			localBlocked = false
		}
		if graceRestart(story, w.restartAt, w.res.Axes.Recovery) {
			// The false hope: after the restart the spool compacts enough for a few
			// minutes of local delivery, then everything re-blocks. Nothing was fixed.
			localBlocked = false
		} else if spoolUsed < f.SpoolMax/2 {
			localBlocked = false
		}

		// ---- restart ---------------------------------------------------------------------
		if w.restartAt >= 0 && story == w.restartAt {
			switch w.res.Axes.Recovery {
			case scenario.RecoveryFalseHope:
				// The queue is re-read, so the active queue looks briefly empty while
				// the deferred queue is untouched. Nothing is fixed.
			case scenario.RecoveryTrue:
				bounced += blockedQueued
				queued -= blockedQueued
				blockedQueued = 0
			}
		}

		// ---- shop ------------------------------------------------------------------------
		if deployStart >= 0 && story == deployStart {
			backupOrders, backupRevenue = orders, revenue
		}
		if w.restoreAt >= 0 && story == w.restoreAt && w.restoreNeeded() {
			orders, revenue = backupOrders, backupRevenue
		}
		s.ShopUp = w.shopUp(story)
		if s.ShopUp {
			orderRate := 1.1 / 60.0 // per second
			// Revenue accrues per *whole* order, not per fractional one.
			//
			// `wholeCounts` floors every counter whose unit is a bare count before
			// it is exported - six and a half orders is not a thing - but revenue
			// is money and keeps its cents. Accruing revenue from the unrounded
			// order rate made the two siblings disagree: revenue/order drifted from
			// 103.95 down to 94.62 instead of holding the average order value, so a
			// student dividing the two got a number that changed with the counter.
			priorWhole := math.Floor(orders)
			orders += orderRate * dt
			revenue += (math.Floor(orders) - priorWhole) * averageOrderValue
			carts += 0.6 / 60.0 * dt
		}
		// ---- database ------------------------------------------------------------------
		// Row counts follow the shop: orders write rows, browsing reads them. The
		// destructive DELETE is the only statement that touches more than a handful,
		// which is exactly what makes it alertable.
		if s.ShopUp {
			perStep := 1.1 / 60.0 * dt // orders completed this step
			dbRows[dbOpInsert] += perStep
			dbRows[dbOpUpdate] += perStep * 2
			// Housekeeping deletes one row at a time, and rarely. Keeping the rate
			// low is what lets a threshold separate ordinary housekeeping from a
			// bulk statement - including across a collapsed weekend, where a
			// coarse rate would jump by hundreds of rows at once.
			dbRows[dbOpDelete] += 0.02 / 60.0 * dt
			dbRows[dbOpSelect] += perStep * 8
			dbErrors[dbErrTimeout] += perStep * 0.002
		} else {
			// Every query fails, and the way it fails is a connection problem: the
			// pool has nothing left to hand out and the statements that did get a
			// backend are cancelled. `syntax` stays at zero on purpose - a SQL
			// syntax error is a deterministic bug that does not scale with load, so
			// an error-class mix where it is the second-largest class sends an
			// on-call to look for a bad migration during a disk-full incident.
			dbErrors[dbErrConnection] += 20 * dt
			dbErrors[dbErrTimeout] += 9 * dt
		}
		if w.dbCommandAt >= 0 && story == w.dbCommandAt &&
			w.res.Axes.OperatorAction == scenario.OperatorDBDelete {
			// The whole campaign table in one statement. Everything else the
			// database does in an hour is a rounding error next to this.
			dbRows[dbOpDelete] += float64(f.Subscribers)
		}
		s.DBRowsAffected = dbRows
		s.DBQueryErrors = dbErrors

		if !s.ShopUp {
			s.ShopErrorRate = 1
			s.ShopLatency = 3.5
			s.ShopLoad = 1.4 // users retry, so request volume rises during the outage
		} else if spoolFull {
			s.ShopLatency = 1.15
			s.ShopLoad = 1.05
		} else {
			s.ShopLatency = 1
			s.ShopLoad = 1
		}

		// ---- tickets ---------------------------------------------------------------------
		rate = w.ticketRate(story)
		tickets += rate * dt / 60.0
		s.TicketRate = rate
		s.Tickets = tickets

		// ---- IMAP and node ---------------------------------------------------------------
		s.IMAPLatency = 1 + 18*fullness*fullness*fullness
		if graceRestart(story, w.restartAt, w.res.Axes.Recovery) {
			s.IMAPLatency = 1.1
		}
		if localBlocked {
			s.LoginFailure = 0.11
		} else {
			s.LoginFailure = 0.004
		}
		s.FilesystemAvail = f.SpoolMax - spoolUsed
		// Descriptor pressure belongs to Postfix, and it rises with the queue the
		// way it does on a real MTA: qmgr holds one descriptor per active delivery
		// and one per queue file it is rewriting. At full spool it is close to its
		// hard limit - which is the "too many open files" signature.
		//
		// The trend alone read as scripted (180 -> 240 -> 1020, 17 distinct values
		// over 180 scrapes), because a real process opens and closes descriptors
		// all the time. Two deterministic additions fix that without touching the
		// direction: per-scrape jitter, and a sawtooth that opens a descriptor per
		// queued delivery and closes them in a batch when the batch completes. The
		// noise is a hash of the story step, so the same seed still produces the
		// same capture byte for byte.
		s.PostfixFDMax = 1024
		trend := 180 + int(820*fullness)
		if localBlocked {
			trend += 20
		}
		jitter := int(fdNoise(int64(story/worldStep))*34) - 17
		// A batch of deliveries closes its descriptors every few story minutes,
		// so the count sawtooths down and climbs back instead of ramping.
		const batchPeriod = 6 * time.Minute
		batch := -int(60 * float64(story%batchPeriod) / float64(batchPeriod))
		qmgr := trend + jitter + batch
		if qmgr > s.PostfixFDMax {
			// EMFILE: a process at its limit reports the limit, not more.
			qmgr = s.PostfixFDMax
		}
		if qmgr < 64 {
			qmgr = 64
		}
		s.PostfixOpenFDs[procQMGR] = qmgr
		// master holds its listening sockets and one per child; it is boring on
		// purpose, because a descriptor chart where every process climbs is a
		// chart that hides which process is in trouble.
		s.PostfixOpenFDs[procMaster] = 11 + int(fdNoise(int64(story/worldStep)+7)*4)
		// local opens one descriptor per mailbox write; when the spool is full it
		// holds the failed attempts open instead of retrying them in place.
		localFDs := 34 + int(26*fullness)
		if localBlocked {
			localFDs += 40
		}
		s.PostfixOpenFDs[procLocal] = localFDs + int(fdNoise(int64(story/worldStep)+13)*6)

		// The node exporter's own process collector: a handful of descriptors out
		// of a modern limit. It used to report Postfix's numbers under Postfix's
		// process name, which no exporter can do - the collector reads its own
		// /proc entry and nothing else.
		s.ExporterFDMax = 1 << 20
		s.ExporterOpenFDs = 9 + int(fdNoise(int64(story/worldStep)+21)*5)

		// Process age. A restart is otherwise only announced by one log line, and
		// "the service restarted" has to be observable without a log grep.
		age := story.Seconds()
		if w.restartAt >= 0 && story >= w.restartAt {
			age = (story - w.restartAt).Seconds()
		}
		for p := 0; p < numPostfixProcs; p++ {
			// The daemons were not started by this capture: before the restart they
			// are as old as the host's uptime, which is weeks, not hours.
			s.PostfixUptime[p] = age + 31*24*3600
			if w.restartAt >= 0 && story >= w.restartAt {
				s.PostfixUptime[p] = age
			}
		}
		// CPU load follows the work, and the work follows the phase: a collapsed
		// weekend with a full spool is a *stuck* MTA, not a busy one. Keeping the
		// incident load through 43 hours of collapsed idle time made one scrape
		// carry days of CPU seconds, which is why the counter's slope was
		// physically impossible in a compressed run.
		if phase.Kind == scenario.KindActive {
			s.CPULoad = 0.2 + 3.1*fullness
			if localBlocked {
				s.CPULoad += 0.8
			}
		} else {
			s.CPULoad = 0.15 + 0.55*fullness
		}
		relief := graceRestart(story, w.restartAt, w.res.Axes.Recovery)
		if relief {
			// Rewriting thousands of queue files is the one moment the host is
			// genuinely saturated.
			s.CPULoad = float64(numCPUs) - 0.1
		}
		if s.CPULoad > numCPUs {
			s.CPULoad = numCPUs
		}
		// CPU seconds are a cumulative counter, so they are integrated here, per
		// story step, exactly like every other counter. Publishing load x elapsed
		// time instead made the counter fall when the load fell after the restart.
		cpuSeconds += s.CPULoad * dt
		s.CPUSeconds = cpuSeconds
		// The same seconds, split over the cores and the modes a node reports.
		// Per-core load is the mean with a deterministic per-core bias and a
		// per-scrape wobble, so the series differ from each other and from scrape
		// to scrape the way a measurement does - but no core can ever report more
		// than one second of CPU per second, which is the invariant that keeps
		// rate() sane.
		mean := s.CPULoad / numCPUs
		shares := cpuShares(s.CPULoad)
		busyTotal := 0.0
		for c := 0; c < numCPUs; c++ {
			load := mean * coreBias[c] * (1 + cpuJitter(int64(story/worldStep), c))
			if load > 1 {
				load = 1
			}
			if load < 0 {
				load = 0
			}
			busyTotal += load
			// Busy time is mostly I/O wait while the spool is rewritten: the MTA
			// is not computing, it is waiting for the disk. That ordering is what
			// tells a student the host is I/O bound rather than CPU bound.
			for m := 0; m < numCPUModes; m++ {
				if m == cpuIdle {
					cpuByCore[c][m] += (1 - load) * dt
					continue
				}
				cpuByCore[c][m] += load * dt * shares[m]
			}
		}
		s.CPUSecondsByCore = cpuByCore
		// The scale-invariant view: the share of all four cores spent in each
		// mode over this step. It sums to 1, so it reads the same in a live run
		// and in a 45-minute replay of four days.
		util := [numCPUModes]float64{}
		busyBusy := 0.0
		for m := 0; m < numCPUModes; m++ {
			if m == cpuIdle {
				continue
			}
			util[m] = busyTotal * shares[m] / numCPUs
			busyBusy += util[m]
		}
		util[cpuIdle] = 1 - busyBusy
		s.CPUUtil = util

		// ---- snapshot ---------------------------------------------------------------------
		inFlight := 0
		if deliverable > 0 {
			inFlight = min(4, int(deliverable)) // smtpd destination concurrency
		}
		s.QueueActive = inFlight
		// The deferred queue holds everything that is waiting for another attempt,
		// whatever stopped it: a permanent 550 the MTA refuses to bounce, and the
		// transient 4xx it will retry. Both are `deferred` in `postqueue -p`.
		s.QueueDeferred = max(0, int(math.Ceil(blockedQueued+transientQueued)))
		// `postqueue -p` counts files, so the headline is the number of queued files
		// and not the fractional backlog the integrator carries.
		// The headline can never be smaller than the deferred subset it contains,
		// and rounding the two independently could invert them by one: with every
		// message blocked, ceil(queued) and ceil(blockedQueued) are the same number
		// but ceil(queued + transient) and ceil(blockedQueued + transient) need not
		// be ordered.
		s.QueueTotal = max(s.QueueDeferred, max(0, int(math.Ceil(queued+transientQueued))))
		// `mailq`'s own split. The invariant that keeps it honest: the three queue
		// names partition the total, so a student can add them up and get the
		// headline back - which is what tells them the split is real and not three
		// independent numbers.
		// `mailq`'s own names, and they partition the queue:
		//   active   - everything the qmgr is working, including the messages
		//              waiting for one of the four delivery slots. A backlog that
		//              has not failed yet lives here, which is what makes a healthy
		//              campaign visible as a number instead of as silence.
		//   deferred - messages that failed at least once and wait for a retry.
		//   incoming - arrived, not yet routed.
		s.QueueByQueue[queueDeferred] = s.QueueDeferred
		active := int(math.Ceil(queued - blockedQueued))
		if active < 0 {
			active = 0
		}
		s.QueueByQueue[queueActive] = active
		incoming := 0
		if campaignLeft > 0 && !spoolFull {
			incoming = 1
		}
		s.QueueByQueue[queueIncoming] = incoming
		// The headline is the sum of its parts, not a fourth number: a total next
		// to the split is what makes `sum()` double-count.
		s.QueueTotal = s.QueueByQueue[queueActive] + s.QueueByQueue[queueDeferred] + incoming
		// Two acceptance streams, on different ports, from different senders. The
		// shop's relay submits; the outside world delivers to the MX. A settings
		// change aimed at the campaign hits the first one, and the shop's order
		// confirmations stop with it.
		s.Submission = int(math.Ceil(submissions))
		s.InboundMTA = int(math.Ceil(external))
		// The age belongs to the *queue*, not to one reason for being in it. A
		// message inside a greylisting hold is deferred too, so a non-empty deferred
		// queue reporting an age of zero is a contradiction - and it was one,
		// because the age was measured from the first permanent 550 only.
		if s.QueueDeferred == 0 {
			firstDeferredAt = -1
			s.QueueAge = 0
		} else {
			if firstDeferredAt < 0 {
				firstDeferredAt = story
			}
			s.QueueAge = (story - firstDeferredAt).Seconds()
		}
		s.SpoolUsed = spoolUsed
		// Two views of one disk: the queue files are part of the spool, so the
		// bytes they account for can never exceed what the filesystem holds. After
		// the restart rewrites the queue the spool is compacted while every
		// message is still queued; the footprint follows the rewrite, otherwise
		// the two signals would contradict each other.
		s.QueueBytes = min(queueBytes, spoolUsed)
		s.SpoolFull = spoolFull
		s.LocalBlocked = localBlocked
		s.MailNoticed = w.mailIsNoticed(story)
		s.CampaignLeft = campaignLeft
		s.Inbound = inbound
		s.LocalDelivered = localDelivered
		s.LocalDeferred = localDeferred
		s.Sends = sends
		s.DeliveredTotal = delivered
		s.BouncedTotal = bounced
		s.DeferredTotal = deferred
		s.PermanentErrors = perm550
		s.Orders = orders
		s.Revenue = revenue
		s.CartsAbandoned = carts

		// One SMTP transaction ends in one reply code, and one message ends in one
		// fate. Both are direct totals of the integrator's own state: a metric that
		// is derived by splitting a total over invented proportions cannot be
		// reconciled with the logs, and reconciling the two is the exercise.
		s.Replies[replyOK] = delivered
		s.Replies[replyTempFail] = deferred
		s.Replies[replyPermFail] = perm550
		// An accepted delivery is an attempt that an open receiver answered 250 to,
		// so the class is not empty and the three classes together account for every
		// transaction the MTA made.
		attemptsByClass[providerOpen] = delivered
		s.AttemptsByClass = attemptsByClass
		s.PermByClass = permByClass
		s.TempByClass = tempByClass

		s.Outcomes[outcomeDelivered] = delivered
		// A message's fate: the deferred outcome is the one a permanent error
		// fixed, which is the population the queue gauge counts. Greylisting and
		// local defers are transient and reported separately.
		s.Outcomes[outcomeDeferred] = deferredStuck
		s.DeferredTransient = deferred
		s.Outcomes[outcomeBounced] = bounced

		s.Recipients[recipBlocked] = campBlocked
		s.Recipients[recipDelivered] = delivered
		s.Recipients[recipBounced] = campBounced
		s.Recipients[recipPending] = campaignLeft

		w.samples[i] = s
	}
}

// mailIsNoticed reports whether the humans have noticed the mail outage. It
// starts with the imap-degradation phase (Monday), which is when the helpdesk
// ramp begins; before it, customers do not talk about mail at all, even though
// local delivery has been blocked since Saturday.
func (w *World) mailIsNoticed(story time.Duration) bool {
	if start := w.phaseStart("imap-degradation"); start >= 0 {
		return story >= start
	}
	// A window clipped past that phase never sees it, so everything the window
	// covers is already past the point of noticing - except the phases before it.
	switch w.tl.PhaseAt(story).ID {
	case "pre-deploy", "deploy", "campaign", "spam-loop", "gap-weekend":
		return false
	}
	return true
}

// attemptCopyDivisor sizes the attempt copies a stuck message leaves behind: a
// failed delivery keeps a partial body and its envelope while it waits for the
// next attempt, and the rewrite reclaims them. Measured against the queued
// messages rather than the disk, so the relief does not land on a round fraction
// of the spool size - a value that does reads as a clamp, not a measurement.
const attemptCopyDivisor = 3

// restartRelief is how long the restart's rewrite keeps the disk looking healthy.
//
// It has to be longer than one scrape interval after compression, or the false
// hope is unsampleable and the exercise's subtlest lesson is invisible: at
// --window 45m one wall minute is about 2.7 story minutes, so four story minutes
// of relief fell between two scrapes. Twenty minutes give several samples at the
// default window and a readable plateau at --window 90m.
const restartRelief = 20 * time.Minute

// graceRestart reports whether the false-hope window after the MTA restart is open.
func graceRestart(story, restartAt time.Duration, recovery string) bool {
	if restartAt < 0 || recovery != scenario.RecoveryFalseHope {
		return false
	}
	return story >= restartAt && story < restartAt+restartRelief
}

// phaseStart returns the story offset at which the phase starts, or -1.
func (w *World) phaseStart(id string) time.Duration {
	for _, seg := range w.tl.Segments {
		if seg.Phase.ID == id {
			return seg.Start
		}
	}
	return -1
}

// phaseEnd returns the story offset at which the phase ends, or -1.
func (w *World) phaseEnd(id string) time.Duration {
	for _, seg := range w.tl.Segments {
		if seg.Phase.ID == id {
			return seg.End
		}
	}
	return -1
}

// restoreNeeded reports whether the story ends with a backup restore. Only the
// destructive operator action takes the shop down, so only there is a restore
// needed: the other variants keep their order history, and a counter reset in a
// run where nothing broke would be a contradiction.
func (w *World) restoreNeeded() bool {
	return w.dbCommandAt >= 0 && w.res.Axes.OperatorAction == scenario.OperatorDBDelete
}

// shopUp reports whether the shop serves requests at the story instant.
func (w *World) shopUp(story time.Duration) bool {
	switch w.res.Axes.OperatorAction {
	case scenario.OperatorNone, scenario.OperatorFeatureFlag:
		// Nothing is broken, or the feature flag is flipped safely.
		return true
	default:
		if w.dbCommandAt < 0 || story < w.dbCommandAt {
			return true
		}
		if w.restoreAt < 0 {
			return false
		}
		return story >= w.restoreAt
	}
}

// ticketRate is the helpdesk ticket rate per minute at the story instant.
//
// The most important value in this function is the one that is missing: during
// outage-unnoticed the shop is down and nobody files a ticket for an hour.
//
// The numbers stay inside what a small shop's helpdesk can absorb: a trickle of
// everyday requests, a visible bump when the mailboxes go quiet, and a burst
// when the shop is down. A four-digit ticket flood would be an incident of its
// own and would make the silent hour implausible.
func (w *World) ticketRate(story time.Duration) float64 {
	phase := w.tl.PhaseAt(story)
	switch phase.ID {
	case "pre-deploy", "campaign", "spam-loop":
		return 0.12
	case "imap-degradation":
		start := w.phaseStart("imap-degradation")
		elapsed := (story - start).Minutes()
		switch {
		case elapsed < 0:
			return 0.12
		case elapsed > 60:
			return 0.9
		default:
			return 0.12 + 0.78*elapsed/60
		}
	case "cab-detection":
		return 0.5
	case "mta-restart":
		return 0.7
	case "db-command":
		return 0.2
	case "outage-unnoticed":
		return 0
	case "outage-noticed":
		elapsed := (story - w.phaseStart("outage-noticed")).Minutes()
		if elapsed < 20 {
			return 3.0
		}
		return 1.0
	case "artifact-rescue":
		return 0.8
	case "restore":
		if story < w.phaseStart("restore")+40*time.Minute {
			return 0.6
		}
		return 0.3
	case "recovery-tail":
		return 0.2
	default:
		return 0
	}
}

// cpuShares splits one core's busy time over the modes a node reports, in the
// order of the mode constants. The busy shares sum to 1, because a core spends
// every second of its life in exactly one mode - a split that does not add up
// silently destroys CPU time, and the per-core totals then disagree about how
// long the host has been up.
//
// iowait takes the largest share on purpose: the incident is a queue being
// rewritten on disk, so the host waits on the device far more than it computes.
// A spool-full MTA whose user time dominates would point a reader at the wrong
// resource.
func cpuShares(load float64) [numCPUModes]float64 {
	var shares [numCPUModes]float64
	shares[cpuUser] = 0.22
	shares[cpuNice] = 0.02
	shares[cpuSystem] = 0.15
	shares[cpuIOWait] = 0.48
	shares[cpuIrq] = 0.03
	shares[cpuSoftirq] = 0.04
	// Steal is the hypervisor taking the core away, and it only happens when the
	// host is competing for its own vCPUs. Below that there is nothing to steal,
	// and a permanent few percent of steal would be a second, smaller red herring.
	if load > float64(numCPUs)/2 {
		shares[cpuSteal] = 0.06
	}
	var sum float64
	for m := 0; m < numCPUModes; m++ {
		if m == cpuIdle {
			continue
		}
		sum += shares[m]
	}
	for m := 0; m < numCPUModes; m++ {
		if m == cpuIdle {
			continue
		}
		shares[m] /= sum
	}
	return shares
}

// coreBias keeps the cores from moving in lockstep. A queue manager and the
// network path land on the first core far more often than on the last, so the
// series differ by a stable factor on top of the per-scrape noise. The values
// average to 1, which is what keeps the utilisation ratio honest.
var coreBias = [numCPUs]float64{1.22, 1.05, 0.92, 0.81}

// cpuJitter is the deterministic per-scrape wobble of one core's load, in
// [-0.12, +0.12]. Without it every core's share is a fixed ratio of the total
// and the four series are the same curve scaled, which is a formula, not a
// measurement.
func cpuJitter(step int64, core int) float64 {
	return (fdNoise(step*int64(numCPUs+1)+int64(core+1)) - 0.5) * 0.24
}

// ProviderClass maps a recipient's domain to the class of receiver behind it. The
// two blocking domains are deliberately different kinds of block: one refuses the
// sender's IP on the first attempt, the other greylists first and refuses later.
// Merging them into one rate is what hides the difference.
func ProviderClass(domain string, sc *scenario.Scenario) int {
	blocked := sc.Cast.BlockedDomains
	for i, d := range blocked {
		if d != domain {
			continue
		}
		if i%2 == 1 {
			return providerGreylist
		}
		return providerBlocklist
	}
	return providerOpen
}

// DomainName maps a domain index to a hostname.// DomainName maps a domain index to a hostname.
func (w *World) DomainName(idx int) string {
	f := w.facts
	switch idx {
	case domainBlockA:
		if len(f.Domains) > 0 {
			return f.Domains[0]
		}
		return "gmx.ch"
	case domainBlockB:
		if len(f.Domains) > 1 {
			return f.Domains[1]
		}
		return "bluewin.ch"
	case domainOwn:
		return f.OwnDomain
	default:
		return f.Domains[min(len(f.Domains)-1, 2)]
	}
}

// ServiceVersion returns the service version in effect at the story instant. The
// weekly deploy and the restore both change it, which makes the version label
// worth looking at.
func (w *World) ServiceVersion(sc *scenario.Scenario, story time.Duration) string {
	deployAt := w.phaseStart("deploy")
	restoreAt := w.phaseStart("restore")
	if deployAt >= 0 && story >= deployAt && (restoreAt < 0 || story < restoreAt) {
		return sc.Cast.DeployVersion
	}
	return sc.Cast.PreviousVersion
}

// Untraced reports whether a service emits no spans at all.
func Untraced(service string) bool {
	for _, s := range model.UntracedServices() {
		if s == service {
			return true
		}
	}
	return false
}

// fdNoise is deterministic noise in [0,1). A measurement is not a function: two
// scrapes of a busy process differ. It has to stay reproducible all the same, so
// the value is a hash of the story step rather than a random draw - a re-run of
// the same seed still produces the same capture, byte for byte.
func fdNoise(step int64) float64 {
	x := uint64(step)*0x9E3779B97F4A7C15 + 0xBF58476D1CE4E5B9
	x ^= x >> 30
	x *= 0xBF58476D1CE4E5B9
	x ^= x >> 27
	x *= 0x94D049BB133111EB
	x ^= x >> 31
	return float64(x>>11) / float64(uint64(1)<<53)
}
