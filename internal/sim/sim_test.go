package sim

import (
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rudisstein/shop-sim/internal/clock"
	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
	"github.com/rudisstein/shop-sim/internal/scenario"
	"github.com/rudisstein/shop-sim/internal/timeline"
)

// recorder keeps everything a run produced.
type recorder struct {
	metrics []emit.Metric
	logs    []emit.Log
	spans   []emit.Span
}

func (r *recorder) Metrics(_ context.Context, b []emit.Metric) error {
	r.metrics = append(r.metrics, b...)
	return nil
}
func (r *recorder) Logs(_ context.Context, b []emit.Log) error {
	r.logs = append(r.logs, b...)
	return nil
}
func (r *recorder) Spans(_ context.Context, b []emit.Span) error {
	r.spans = append(r.spans, b...)
	return nil
}
func (r *recorder) Close(context.Context) error { return nil }

// tickWatcher checks, for every tick, that nothing claims to be from the future.
// The metric timestamps of a batch are the tick instant, so they are the
// reference for the logs and spans that follow in the same tick.
type tickWatcher struct {
	recorder
	next time.Time
	t    *testing.T
}

func (w *tickWatcher) Metrics(ctx context.Context, b []emit.Metric) error {
	for _, m := range b {
		if m.Time.After(w.next) {
			w.next = m.Time
		}
	}
	return w.recorder.Metrics(ctx, b)
}

func (w *tickWatcher) Logs(ctx context.Context, b []emit.Log) error {
	for _, l := range b {
		if l.Time.After(w.next) {
			w.t.Fatalf("log at %s is ahead of the tick instant %s: %q", l.Time, w.next, l.Body)
		}
	}
	return w.recorder.Logs(ctx, b)
}

func (w *tickWatcher) Spans(ctx context.Context, b []emit.Span) error {
	for _, s := range b {
		// A producer span is reported when its job starts and carries the
		// duration the batch will take, so its end may be in the future; its
		// start may not.
		if s.Start.After(w.next) {
			w.t.Fatalf("span %q starts at %s, ahead of the tick instant %s", s.Name, s.Start, w.next)
		}
	}
	return w.recorder.Spans(ctx, b)
}

// TestNothingIsEmittedFromTheFuture keeps a live run honest: at 1x a story
// minute lasts a wall minute, but the tick that first crosses it is only a few
// seconds in, so spreading an event over the whole minute would emit records
// timestamped ahead of the wall clock. A backend either rejects those or shows a
// log line from the future.
func TestNothingIsEmittedFromTheFuture(t *testing.T) {
	sc, err := scenario.Load("newsletter-leak")
	if err != nil {
		t.Fatalf("load scenario: %v", err)
	}
	res, err := sc.Resolve(scenario.ResolveOptions{Variant: "leak-to-field", Seed: sc.Metadata.Seed})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	tl, err := timeline.Build(sc)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	// The mapping of a real-time run, but with a short clip so the test is
	// fast: the clamp is a property of the mapping, not of the duration.
	clipped, err := tl.Clip(0, 3*time.Hour)
	if err != nil {
		t.Fatalf("clip: %v", err)
	}
	mapping, err := timeline.NewMapping(clipped, 1, false)
	if err != nil {
		t.Fatalf("mapping: %v", err)
	}
	fixed := time.Date(2024, 12, 4, 16, 0, 0, 0, time.UTC)
	clk, err := clock.New(clock.Options{Mapping: mapping, Mode: clock.ModeInstant, Now: func() time.Time { return fixed }})
	if err != nil {
		t.Fatalf("clock: %v", err)
	}
	w := &tickWatcher{t: t, next: fixed.Add(-time.Hour)}
	if _, err := Run(context.Background(), Input{
		Scenario: sc, Resolution: res, Timeline: clipped, Mapping: mapping, Clock: clk,
		Interval: sc.Volume.MetricInterval.Duration, Volume: 0.2, Seed: sc.Metadata.Seed,
	}, w); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(w.logs) == 0 {
		t.Fatal("no logs to check")
	}
}

type runConfig struct {
	variant string
	set     []string
	window  time.Duration
	volume  float64
	seed    uint64
	nasty   map[string]bool
}

// runScenario executes a run in instant mode with a fixed wall clock, so the
// produced data is comparable across runs.
func runScenario(t *testing.T, cfg runConfig) (*recorder, Stats) {
	t.Helper()
	sc, err := scenario.Load("newsletter-leak")
	if err != nil {
		t.Fatalf("load scenario: %v", err)
	}
	seed := cfg.seed
	if seed == 0 {
		seed = sc.Metadata.Seed
	}
	res, err := sc.Resolve(scenario.ResolveOptions{Variant: cfg.variant, Set: cfg.set, Seed: seed})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	tl, err := timeline.Build(sc)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	window := cfg.window
	if window == 0 {
		window = 45 * time.Minute
	}
	scale, err := timeline.WindowScale(tl, window)
	if err != nil {
		t.Fatalf("scale: %v", err)
	}
	mapping, err := timeline.NewMapping(tl, scale, false)
	if err != nil {
		t.Fatalf("mapping: %v", err)
	}
	fixed := time.Date(2024, 12, 4, 16, 0, 0, 0, time.UTC)
	clk, err := clock.New(clock.Options{
		Mapping: mapping,
		Mode:    clock.ModeInstant,
		Now:     func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatalf("clock: %v", err)
	}
	volume := cfg.volume
	if volume == 0 {
		volume = 0.2
	}
	in := Input{
		Scenario: sc, Resolution: res, Timeline: tl, Mapping: mapping,
		Clock: clk, Interval: sc.Volume.MetricInterval.Duration,
		Volume: volume, Seed: seed, Nasty: cfg.nasty,
	}
	rec := &recorder{}
	stats, err := Run(context.Background(), in, rec)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return rec, stats
}

func metricDigest(ms []emit.Metric) string {
	var b strings.Builder
	for _, m := range ms {
		fmt.Fprintf(&b, "%s|%s|%s|%d|%.6f", m.Service, m.Name, attrString(m.Attrs), m.Time.UnixNano(), m.Value)
		if m.Histogram != nil {
			fmt.Fprintf(&b, "|%d|%.6f|%v", m.Histogram.Count, m.Histogram.Sum, m.Histogram.Counts)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func logDigest(ls []emit.Log) string {
	var b strings.Builder
	for _, l := range ls {
		fmt.Fprintf(&b, "%s|%d|%s|%s|%s|%s\n", l.Service, l.Time.UnixNano(), l.Severity, l.Body,
			hex.EncodeToString(l.TraceID), attrListString(l.Attrs))
	}
	return b.String()
}

func spanDigest(ss []emit.Span) string {
	var b strings.Builder
	for _, s := range ss {
		fmt.Fprintf(&b, "%s|%s|%s|%s|%s|%d|%d\n", s.Service, s.Name,
			hex.EncodeToString(s.TraceID), hex.EncodeToString(s.SpanID),
			hex.EncodeToString(s.ParentSpanID), s.Start.UnixNano(), s.End.UnixNano())
	}
	return b.String()
}

// contentDigest compares the multiset of log records without their timestamps:
// the timestamps necessarily move when the story is compressed differently, but
// every event must still exist exactly once.
func contentDigest(ls []emit.Log) string {
	lines := make([]string, 0, len(ls))
	for _, l := range ls {
		lines = append(lines, fmt.Sprintf("%s|%s|%s|%s", l.Service, l.Severity, l.Body, attrListString(l.Attrs)))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// contentSpanDigest compares spans without their timestamps. Trace and span
// ids must match: they are part of the identity of the incident, not of the
// compression.
func contentSpanDigest(ss []emit.Span) string {
	lines := make([]string, 0, len(ss))
	for _, s := range ss {
		lines = append(lines, fmt.Sprintf("%s|%s|%s|%s|%s|%d",
			s.Service, s.Name, hex.EncodeToString(s.TraceID),
			hex.EncodeToString(s.SpanID), hex.EncodeToString(s.ParentSpanID), s.Status))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func attrString(m map[string]string) string {
	keys := sortedKeys(m)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(m[k])
		b.WriteByte(',')
	}
	return b.String()
}

func attrListString(as []emit.Attr) string {
	var b strings.Builder
	for _, a := range as {
		fmt.Fprintf(&b, "%s=%v,", a.Key, a.Val)
	}
	return b.String()
}

// TestDeterministic is the non-negotiable property: the same seed and the same
// variant produce the same data, including ordering, on every run.
func TestDeterministic(t *testing.T) {
	first, statsA := runScenario(t, runConfig{})
	second, statsB := runScenario(t, runConfig{})

	if statsA.Ticks != statsB.Ticks {
		t.Fatalf("tick count differs: %d vs %d", statsA.Ticks, statsB.Ticks)
	}
	if got, want := metricDigest(second.metrics), metricDigest(first.metrics); got != want {
		t.Fatalf("metric stream differs between identical runs (%d vs %d points)", len(first.metrics), len(second.metrics))
	}
	if got, want := logDigest(second.logs), logDigest(first.logs); got != want {
		t.Fatalf("log stream differs between identical runs (%d vs %d lines)", len(first.logs), len(second.logs))
	}
	if got, want := spanDigest(second.spans), spanDigest(first.spans); got != want {
		t.Fatalf("span stream differs between identical runs (%d vs %d spans)", len(first.spans), len(second.spans))
	}
	if len(first.metrics) == 0 || len(first.logs) == 0 || len(first.spans) == 0 {
		t.Fatalf("empty run: %d metrics, %d logs, %d spans", len(first.metrics), len(first.logs), len(first.spans))
	}
}

// TestEventsIndependentOfWindow is the weaker but still important guarantee:
// changing how the story is compressed (tick spacing) must not change which
// events happen, only how they are grouped into samples.
func TestEventsIndependentOfWindow(t *testing.T) {
	a, _ := runScenario(t, runConfig{window: 45 * time.Minute})
	b, _ := runScenario(t, runConfig{window: 90 * time.Minute})

	if got, want := contentDigest(b.logs), contentDigest(a.logs); got != want {
		t.Fatalf("log stream depends on the compression window (%d vs %d lines)", len(a.logs), len(b.logs))
	}
	if got, want := contentSpanDigest(b.spans), contentSpanDigest(a.spans); got != want {
		t.Fatalf("span stream depends on the compression window (%d vs %d spans)", len(a.spans), len(b.spans))
	}

	// Metric series must exist with the same labels, and cumulative counters must
	// reach the same final value.
	if got, want := seriesKeySet(b.metrics), seriesKeySet(a.metrics); got != want {
		t.Fatalf("metric series set differs with a 90m window:\n got %d series\nwant %d", seriesCount(got), seriesCount(want))
	}
	if got, want := finalCounters(b.metrics), finalCounters(a.metrics); got != want {
		t.Fatalf("cumulative counters depend on the compression window:\n got %s\nwant %s", got, want)
	}
}

func seriesKeySet(ms []emit.Metric) string {
	set := map[string]bool{}
	for _, m := range ms {
		set[m.Name+"|"+attrString(m.Attrs)] = true
	}
	keys := sortedKeys(set)
	return strings.Join(keys, "\n")
}

func seriesCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func finalCounters(ms []emit.Metric) string {
	last := map[string]float64{}
	for _, m := range ms {
		if m.Instrument != "counter" {
			continue
		}
		last[m.Name+"|"+attrString(m.Attrs)] = m.Value
	}
	keys := sortedKeys(last)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%.3f\n", k, last[k])
	}
	return b.String()
}

func findSeries(rec *recorder, name string, attrs map[string]string) []emit.Metric {
	var out []emit.Metric
	for _, m := range rec.metrics {
		if m.Name != name {
			continue
		}
		match := true
		for k, v := range attrs {
			if m.Attrs[k] != v {
				match = false
				break
			}
		}
		if match {
			out = append(out, m)
		}
	}
	return out
}

func lastValue(rec *recorder, name string, attrs map[string]string) (float64, bool) {
	s := findSeries(rec, name, attrs)
	if len(s) == 0 {
		return 0, false
	}
	return s[len(s)-1].Value, true
}

// TestSpoolExhaustionStopsLocalMail is the causal core of the incident: permanent
// 550s that are retried keep the spool full, and a full spool is why the local
// mailboxes receive nothing from Saturday on.
func TestSpoolExhaustionStopsLocalMail(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	spool := findSeries(rec, "postfix.qmgr.spool_used_bytes", nil)
	if len(spool) == 0 {
		t.Fatal("no spool series")
	}
	maxSpool := spool[0].Value
	for _, m := range spool {
		if m.Value > maxSpool {
			maxSpool = m.Value
		}
	}
	if maxSpool < 20*1024*1024*1024 {
		t.Fatalf("spool never filled: peak %.0f bytes", maxSpool)
	}

	// Deferred queue never drains in this variant.
	deferred := findSeries(rec, "postfix.qmgr.messages_deferred", nil)
	if len(deferred) == 0 || deferred[len(deferred)-1].Value == 0 {
		t.Fatal("deferred queue drained, but retry_on_550 should keep it non-empty")
	}

	// The reply-code counters add up to the transaction count, and the 550s
	// dominate: that is the error ratio an operator would alert on. Which domains
	// refused is a log question, not a metric one.
	ok250, present250 := lastValue(rec, "smtp.delivery.attempts_total", map[string]string{"code": "250"})
	ok550, present550 := lastValue(rec, "smtp.delivery.attempts_total", map[string]string{"code": "550"})
	if !present550 || ok550 < 100 {
		t.Fatalf("expected many 550 attempts, got %v (present=%v)", ok550, present550)
	}
	if !present250 || ok250 == 0 {
		t.Fatalf("expected accepted transactions too, got %v (present=%v)", ok250, present250)
	}
	if ratio := ok550 / (ok250 + ok550); ratio < 0.5 {
		t.Fatalf("550 share of transactions = %.2f, want the failures to dominate", ratio)
	}

	// The local mailboxes saw nothing while the spool was full.
	var quiet, errored bool
	for _, l := range rec.logs {
		if strings.Contains(l.Body, "No space left on device") && strings.Contains(l.Body, "jobs@rudisauto.ch") {
			quiet = true
		}
		if strings.Contains(l.Body, "fatal:") && strings.Contains(l.Body, "No space left on device") {
			errored = true
		}
	}
	if !quiet || !errored {
		t.Fatalf("local delivery starvation not visible in logs (quiet=%v errored=%v)", quiet, errored)
	}
}

// TestOutageIsSilentForAnHour checks the detection gap: the shop is down, 5xx is
// at 100 percent, and no helpdesk ticket exists yet.
func TestOutageIsSilentForAnHour(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	// Orders stop moving at some point and never recover within the run.
	orders := findSeries(rec, "shop.orders.completed", nil)
	if len(orders) < 10 {
		t.Fatal("not enough order samples")
	}
	plateau := 0
	for i := 1; i < len(orders); i++ {
		if orders[i].Value == orders[i-1].Value {
			plateau++
		}
	}
	if plateau < 30 {
		t.Fatalf("orders did not plateau during the outage (%d flat steps)", plateau)
	}

	// There is a window of exactly one hour of story time where the shop answers
	// 5xx and no ticket is created. At the 45m window one wall minute is about 22
	// story minutes, so the silent window is roughly 2.75 wall minutes long.
	var outage500 bool
	for _, m := range rec.metrics {
		if m.Name == "http.server.request.count" && m.Attrs["http.response.status_code"] == "500" && m.Value > 500 {
			outage500 = true
			break
		}
	}
	if !outage500 {
		t.Fatal("no sustained 5xx series found for the outage")
	}

	// Reconstruct the outage start from the audit log line.
	var outageStart time.Time
	for _, l := range rec.logs {
		if strings.Contains(l.Body, "AUDIT statement executed") {
			outageStart = l.Time
		}
	}
	if outageStart.IsZero() {
		t.Fatal("no audit line for the destructive statement")
	}
	quietUntil := outageStart.Add(2 * time.Minute) // ~44 story minutes
	for _, l := range rec.logs {
		if !strings.Contains(l.Body, "New ticket #") {
			continue
		}
		if !l.Time.Before(outageStart) && l.Time.Before(quietUntil) {
			t.Fatalf("ticket at %s is inside the undetected window starting %s", l.Time, outageStart)
		}
	}
	// And tickets do start once the hour is over.
	var late bool
	for _, l := range rec.logs {
		if strings.Contains(l.Body, "Onlineshop nicht erreichbar") && l.Time.After(quietUntil) {
			late = true
		}
	}
	if !late {
		t.Fatal("the outage was never noticed by the helpdesk")
	}
}

// TestRestoreResetsCounters: the backup predates the deploy, so the order
// counter drops when the restore completes. Students must recognise a reset.
func TestRestoreResetsCounters(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	orders := findSeries(rec, "shop.orders.completed", nil)
	if len(orders) < 5 {
		t.Fatal("not enough order samples")
	}
	resets := 0
	for i := 1; i < len(orders); i++ {
		if orders[i].Value < orders[i-1].Value {
			resets++
		}
	}
	if resets == 0 {
		t.Fatal("the restored backup did not reset the order counter")
	}
	if resets > 1 {
		t.Fatalf("%d counter resets, expected exactly 1", resets)
	}
}

// TestVariantBounceStorm: honouring the 550 drains the queue and produces
// backscatter instead of a stuck spool.
func TestVariantBounceStorm(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "bounce-storm"})

	bounced, ok := lastValue(rec, "smtp.delivery.result_total", map[string]string{"outcome": "bounced"})
	if !ok || bounced < 100 {
		t.Fatalf("bounce-storm produced %v bounces (present=%v)", bounced, ok)
	}
	spool := findSeries(rec, "postfix.qmgr.spool_used_bytes", nil)
	if len(spool) == 0 {
		t.Fatal("no spool series")
	}
	if end := spool[len(spool)-1].Value; end > 2*1024*1024*1024 {
		t.Fatalf("spool never recovered in bounce-storm: %.0f bytes at the end", end)
	}
	deferred := findSeries(rec, "postfix.qmgr.messages_deferred", nil)
	if len(deferred) == 0 {
		t.Fatal("no deferred queue series")
	}
	if end := deferred[len(deferred)-1].Value; end != 0 {
		t.Fatalf("deferred queue still holds %.0f messages at the end of bounce-storm", end)
	}
}

// TestVariantCleanRun: the control group has no 550 at all and the shop never
// goes down.
func TestVariantCleanRun(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "clean-run"})

	if v, ok := lastValue(rec, "smtp.delivery.attempts_total", map[string]string{"code": "550"}); ok && v > 0 {
		t.Fatalf("clean-run has 550 attempts: %v", v)
	}
	orders := findSeries(rec, "shop.orders.completed", nil)
	if len(orders) < 2 {
		t.Fatal("no order samples")
	}
	if orders[len(orders)-1].Value <= orders[0].Value {
		t.Fatal("orders did not grow in the clean run")
	}
	// Nothing broke, so nothing is restored and the order counter never resets.
	for i := 1; i < len(orders); i++ {
		if orders[i].Value < orders[i-1].Value {
			t.Fatalf("order counter reset at %s although the shop never went down", orders[i].Time)
		}
	}
	for _, l := range rec.logs {
		if strings.Contains(l.Body, "AUDIT statement executed") {
			t.Fatal("clean-run executed a destructive statement")
		}
		if strings.Contains(l.Body, "Restore from backup") {
			t.Fatalf("clean-run restored a backup: %q", l.Body)
		}
		// The response to an outage is not part of a week without one. These lines
		// were emitted unconditionally because the phase exists in every variant,
		// and a black-box run over the control capture found them: a failed
		// rebuild and a MANIFEST_UNKNOWN rollback in a week where nothing broke.
		if strings.Contains(l.Body, "job:rebuild") || strings.Contains(l.Body, "MANIFEST_UNKNOWN") {
			t.Fatalf("clean-run contains an outage response: %q", l.Body)
		}
	}
	if v, ok := lastValue(rec, "delivery.build.failures", nil); ok && v > 0 {
		t.Fatalf("clean-run reports %.0f failed pipelines: %v", v, "nothing broke")
	}
	for _, sp := range rec.spans {
		if sp.Service == model.ServiceDelivery && sp.Status == emit.StatusError {
			t.Fatalf("clean-run has a failed %q pipeline", sp.Name)
		}
	}
}

// TestFeatureFlagVariantKeepsShopUp: doing the remediation correctly removes the
// shop outage but not the mail incident.
func TestFeatureFlagVariantKeepsShopUp(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "spam-block-loop"})

	orders := findSeries(rec, "shop.orders.completed", nil)
	if len(orders) < 2 {
		t.Fatal("no order samples")
	}
	if orders[len(orders)-1].Value <= orders[0].Value {
		t.Fatal("orders stalled although the feature was disabled with a flag")
	}
	if v, ok := lastValue(rec, "smtp.delivery.attempts_total", map[string]string{"code": "550"}); !ok || v == 0 {
		t.Fatalf("spam-block-loop should still produce 550 attempts, got %v", v)
	}
	// Local mail is still starved, because the spool still fills.
	deferred := findSeries(rec, "postfix.qmgr.messages_deferred", nil)
	if len(deferred) == 0 || maxValue(deferred) == 0 {
		t.Fatal("expected a deferred queue in spam-block-loop")
	}
	// The shop never went down, so the ERP never sees a divergence: the
	// order-sync line must not invent one.
	for _, l := range logsOf(rec, model.ServiceCheckout) {
		if strings.HasPrefix(l.Body, "order-sync:") && l.Severity != "INFO" {
			t.Fatalf("divergence without a data loss: %q", l.Body)
		}
	}
}

// TestTrapsAreOptIn: the trap signals must be absent by default and measurably
// present when enabled.
func TestTrapsAreOptIn(t *testing.T) {
	clean, _ := runScenario(t, runConfig{})

	for _, m := range clean.metrics {
		if m.Name == "shop.request.info" {
			t.Fatal("the cardinality trap is on by default")
		}
	}
	for _, l := range clean.logs {
		if l.Severity == "DEBUG" && l.Service == model.ServiceShopWeb {
			t.Fatal("the log spam trap is on by default")
		}
	}

	noisy, _ := runScenario(t, runConfig{nasty: map[string]bool{"cardinality": true, "spam": true}})
	if len(noisy.metrics) <= len(clean.metrics) {
		t.Fatalf("cardinality trap did not increase the series count (%d vs %d)", len(noisy.metrics), len(clean.metrics))
	}
	if len(noisy.logs) <= len(clean.logs) {
		t.Fatalf("spam trap did not increase the log volume (%d vs %d)", len(noisy.logs), len(clean.logs))
	}

	// noisy-events removes the markers a student would otherwise find for free.
	muted, _ := runScenario(t, runConfig{nasty: map[string]bool{"noisy-events": true}})
	for _, l := range muted.logs {
		if strings.Contains(l.Body, "AUDIT statement executed") || strings.Contains(l.Body, "Campaign NL-2024-11 started") {
			t.Fatalf("noisy-events still emitted a marker line: %q", l.Body)
		}
	}

	// uncorrelated strips the trace id from the application error logs.
	plain, _ := runScenario(t, runConfig{nasty: map[string]bool{"uncorrelated": true}})
	var correlated, stripped int
	for _, l := range plain.logs {
		if l.Service != model.ServiceShopAPI || l.Severity != "ERROR" {
			continue
		}
		if len(l.TraceID) == 0 {
			stripped++
		} else {
			correlated++
		}
	}
	if correlated != 0 || stripped == 0 {
		t.Fatalf("uncorrelated trap: %d correlated, %d stripped", correlated, stripped)
	}
}

// TestTicketRateStaysPlausible guards the helpdesk model itself: a rate high
// enough to look like a second incident would make the silent hour and the
// human reaction times implausible.
func TestTicketRateStaysPlausible(t *testing.T) {
	sc, err := scenario.Load("newsletter-leak")
	if err != nil {
		t.Fatalf("load scenario: %v", err)
	}
	res, err := sc.Resolve(scenario.ResolveOptions{Variant: "leak-to-field", Seed: sc.Metadata.Seed})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	tl, err := timeline.Build(sc)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	w := NewWorld(sc, res, tl)

	var quiet time.Duration
	for at := time.Duration(0); at < tl.Story; at += worldStep {
		rate := w.At(at).TicketRate
		if rate > 3.5 {
			t.Fatalf("%.1f tickets/minute at %s: a helpdesk would escalate on volume alone", rate, at)
		}
		if rate > 0 && at > quiet {
			quiet = at
		}
	}
	if quiet == 0 {
		t.Fatal("no ticket was ever filed")
	}
	if total := w.At(tl.Story).Tickets; total < 20 || total > 800 {
		t.Fatalf("%.0f tickets over the whole story", total)
	}
	// The silent hour must exist: the shop is down and nobody writes a ticket.
	for at := w.phaseStart("outage-unnoticed"); at < w.phaseStart("outage-noticed"); at += worldStep {
		if r := w.At(at).TicketRate; r != 0 {
			t.Fatalf("%.1f tickets/minute during the silent hour at %s", r, at)
		}
	}
}

func maxValue(ms []emit.Metric) float64 {
	best := 0.0
	for _, m := range ms {
		if m.Value > best {
			best = m.Value
		}
	}
	return best
}

// logsOf returns the lines one service emitted, in emission order.
func logsOf(rec *recorder, service string) []emit.Log {
	var out []emit.Log
	for _, l := range rec.logs {
		if l.Service == service {
			out = append(out, l)
		}
	}
	return out
}

func attrOf(l emit.Log, key string) (any, bool) {
	for _, a := range l.Attrs {
		if a.Key == key {
			return a.Val, true
		}
	}
	return nil, false
}

// TestMailLogsStartWithEverydayTraffic is about the reader's first minute with
// the data: mail01 must show ordinary mail before the first rejected one, so
// the incident can be told apart from normal operation.
func TestMailLogsStartWithEverydayTraffic(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	lines := logsOf(rec, model.ServiceMail01)
	if len(lines) == 0 {
		t.Fatal("mail01 emitted nothing")
	}

	firstRejection := -1
	firstCampaign := -1
	for i, l := range lines {
		if firstRejection < 0 && strings.Contains(l.Body, " 550 ") {
			firstRejection = i
		}
		if firstCampaign < 0 && strings.Contains(l.Body, "size=3250586") {
			firstCampaign = i
		}
	}
	if firstRejection < 0 || firstCampaign < 0 {
		t.Fatal("expected both a rejection and the campaign flood")
	}

	var baseline int
	for _, l := range lines[:firstCampaign] {
		if strings.Contains(l.Body, "postfix/smtpd") || strings.Contains(l.Body, "postfix/local") {
			baseline++
		}
	}
	if baseline < 20 {
		t.Fatalf("only %d everyday mail lines before the campaign, want a real baseline", baseline)
	}
	if firstRejection < firstCampaign {
		t.Fatal("a 550 appears before the campaign even started")
	}

	// Baseline must contain a delivery, not only accept lines, and one IMAP
	// session at least: that is what "normal" looks like.
	var sent, imap bool
	for _, l := range lines[:firstCampaign] {
		if strings.Contains(l.Body, "status=sent") {
			sent = true
		}
		if strings.Contains(l.Body, "dovecot") {
			imap = true
		}
	}
	if !sent || !imap {
		t.Fatalf("baseline incomplete (sent=%v imap=%v)", sent, imap)
	}
}

// TestTicketLogsLookLikeATicketSystem pins the shape and the volume of the
// helpdesk log: creation records named as such, varied subjects, and a rate a
// real helpdesk could work through.
func TestTicketLogsLookLikeATicketSystem(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	lines := logsOf(rec, model.ServiceTicketing)
	if len(lines) < 20 {
		t.Fatalf("only %d ticketing lines", len(lines))
	}

	subjects := map[string]bool{}
	creations := 0
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l.Body, "New ticket #"):
			creations++
			if l.Severity != "INFO" {
				t.Fatalf("ticket creation logged as %s: %q", l.Severity, l.Body)
			}
			parts := strings.SplitN(l.Body, ": ", 2)
			if len(parts) != 2 || !strings.HasPrefix(parts[0], "New ticket #") {
				t.Fatalf("ticket body not in 'New ticket #N created: <subject>' form: %q", l.Body)
			}
			subjects[parts[1]] = true
			if err := ticketIDMatches(parts[0]); err != nil {
				t.Fatalf("%v in %q", err, l.Body)
			}
			if _, ok := attrOf(l, "ticket.priority"); !ok {
				t.Fatalf("ticket without priority: %q", l.Body)
			}
		case strings.Contains(l.Body, "Datenverlust"):
			t.Fatalf("editorial line in the ticket log: %q", l.Body)
		}
	}
	if creations < 15 {
		t.Fatalf("only %d tickets created", creations)
	}
	// A four-digit ticket flood would be an incident of its own.
	if creations > 600 {
		t.Fatalf("%d tickets created, that is a storm the shop would notice", creations)
	}
	if len(subjects) < 5 {
		t.Fatalf("only %d distinct subjects, the helpdesk needs variety: %v", len(subjects), subjects)
	}
}

// ticketIDMatches checks the "New ticket #<number> created" prefix has a number.
func ticketIDMatches(prefix string) error {
	rest := strings.TrimPrefix(prefix, "New ticket #")
	rest = strings.TrimSuffix(rest, " created")
	if rest == "" {
		return fmt.Errorf("empty ticket number")
	}
	for _, r := range rest {
		if r < '0' || r > '9' {
			return fmt.Errorf("ticket number %q is not numeric", rest)
		}
	}
	return nil
}

// TestCheckoutReportsBusinessNumbers replaces the old plaintext confession: the
// data loss has to be visible in numbers a shop really logs, and nothing may
// spell out the diagnosis.
func TestCheckoutReportsBusinessNumbers(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	lines := logsOf(rec, model.ServiceCheckout)
	if len(lines) == 0 {
		t.Fatal("checkout emitted nothing")
	}

	var reports, syncs, diverged int
	var zeroReport bool
	for _, l := range lines {
		if strings.Contains(l.Body, "Datenverlust") || strings.Contains(l.Body, "data.loss") {
			t.Fatalf("answer-revealing line: %q", l.Body)
		}
		if _, ok := attrOf(l, "data.loss.window"); ok {
			t.Fatalf("answer-revealing attribute on %q", l.Body)
		}
		switch {
		case strings.HasPrefix(l.Body, "Stundenbericht:"):
			reports++
			if strings.Contains(l.Body, "Stundenbericht: 0 Bestellungen") {
				zeroReport = true
			}
		case strings.HasPrefix(l.Body, "order-sync:"):
			syncs++
			if l.Severity == "WARN" {
				diverged++
			}
		}
	}
	if reports < 3 || !zeroReport {
		t.Fatalf("%d hourly reports, zero-order hour present=%v", reports, zeroReport)
	}
	if syncs == 0 || diverged == 0 {
		t.Fatalf("%d order-sync lines, %d with a divergence", syncs, diverged)
	}
	// Before the restore the sequence must agree with the ERP, otherwise the
	// divergence is not an event but noise.
	var healthy int
	for _, l := range lines {
		if strings.HasPrefix(l.Body, "order-sync:") && l.Severity == "INFO" &&
			strings.HasSuffix(l.Body, "divergence=0") {
			healthy++
		}
	}
	if healthy == 0 {
		t.Fatal("no healthy order-sync line to compare against")
	}
}

// TestDeliveryLogsArePipelineOutput keeps the CI/CD log plausible: stages with
// real tooling output, and no sentence that hands the student the conclusion.
func TestDeliveryLogsArePipelineOutput(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})
	lines := logsOf(rec, model.ServiceDelivery)
	if len(lines) < 8 {
		t.Fatalf("only %d delivery lines", len(lines))
	}
	var build, deploy, rebuild, rollback bool
	for _, l := range lines {
		if len(l.Body) < 15 {
			t.Fatalf("suspiciously short pipeline line %q", l.Body)
		}
		switch {
		case strings.Contains(l.Body, "artifact kept"):
			t.Fatalf("answer-revealing deploy line: %q", l.Body)
		case strings.Contains(l.Body, "[job:build]"):
			build = true
		case strings.Contains(l.Body, "[job:deploy]") || strings.Contains(l.Body, "rolled out"):
			deploy = true
		case strings.Contains(l.Body, "[job:rebuild]"):
			rebuild = true
		case strings.Contains(l.Body, "[job:rollback]"):
			rollback = true
		}
	}
	if !build || !deploy || !rebuild || !rollback {
		t.Fatalf("pipeline stages missing (build=%v deploy=%v rebuild=%v rollback=%v)",
			build, deploy, rebuild, rollback)
	}
}
