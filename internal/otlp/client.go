// Package otlp ships neutral telemetry records to an OTLP collector.
//
// It does not use the OpenTelemetry SDK: the simulator fabricates every
// timestamp, so the SDK's batching and clock behaviour would only get in the
// way. Records are converted to OTLP protobuf directly and the order they are
// handed to the client is preserved, which backdated loading depends on.
//
// OTLP/gRPC is the primary transport; OTLP/HTTP exists because a collector
// behind an ingress often exposes nothing else, and an auto run falls back to it
// when the endpoint answers HTTP but not gRPC.
package otlp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracerb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Chunk sizes keep individual requests small enough for a modest collector.
const (
	maxMetricsPerRequest = 2000
	maxLogsPerRequest    = 4000
	maxSpansPerRequest   = 1500
)

// Config identifies the run and the endpoint.
type Config struct {
	// Endpoint is what the user typed: host:port, http://host:port or
	// https://host:port. ParseEndpoint normalises it.
	Endpoint string
	// Protocol selects the transport; ProtocolAuto dials gRPC and falls back to
	// OTLP/HTTP when the endpoint does not serve gRPC.
	Protocol Protocol
	// TLSMode overrides the transport derived from Endpoint (--otlp-tls).
	TLSMode TLSMode
	// CAFile is a PEM bundle that verifies the collector certificate; empty
	// means the system roots.
	CAFile string
	// InsecureSkipVerify accepts any collector certificate. Lab only.
	InsecureSkipVerify bool
	DialTimeout        time.Duration
	Timeout            time.Duration
	// Notify reports a transport switch to the operator; nil discards it.
	Notify func(string)
	// Identity attributes, attached to every resource so that a student can
	// tell synthetic data from anything else in the cluster.
	Scenario    string
	Variant     string
	Seed        uint64
	Environment string
	// SimTags keeps the shop_sim.* identity attributes on every resource. It is
	// off by default: an evaluation agent must not be able to read the variant
	// off a resource attribute instead of investigating the data. `--simtags`
	// turns it back on for the classroom.
	SimTags bool
	// CaptureDir, when set, records the OTLP requests as JSONL instead of
	// sending them. A capture needs no collector, no network and no stack, and
	// holds exactly the messages a backend would have received.
	CaptureDir string
	// VersionAt resolves the running version of a service at an instant. It is
	// how a deploy becomes visible to a metric query: the resource carries
	// service.version, so every series of that service changes its version at the
	// same scrape instead of the fact being buried in a span attribute. Nil means
	// a single fixed version for the whole run.
	VersionAt func(service string, at time.Time) string
}

// sdkVersion is what telemetry.sdk.version reports. A plausible recent OTel Go
// release: the attribute exists to look like a real SDK, and an implausible
// version is as much of a tell as a missing attribute.
const sdkVersion = "1.31.0"

// Client implements emit.Sink over OTLP.
type Client struct {
	ep   Endpoint
	cfg  Config
	base []*commonpb.KeyValue
	// resources is keyed service + "\x00" + version, so a deploy produces a new
	// resource instead of mutating the old one.
	resources map[string]*resourcepb.Resource

	mu           sync.Mutex
	active       exporter
	httpFallback bool

	// hist accumulates histogram series between exports, because Prometheus
	// rejects delta histograms.
	histMu sync.Mutex
	hist   map[string]*histogramState

	SentMetrics atomic.Int64
	SentLogs    atomic.Int64
	SentSpans   atomic.Int64
	Failed      atomic.Int64
}

// New prepares the exporter for the endpoint.
func New(ctx context.Context, cfg Config) (*Client, error) {
	// Capture mode is deliberately first: it must work with no endpoint at all,
	// so that the evaluator runs on a machine with no container runtime and no
	// collector.
	if cfg.CaptureDir != "" {
		ex, err := newCaptureExporter(cfg.CaptureDir)
		if err != nil {
			return nil, err
		}
		c := &Client{cfg: cfg, base: resourceBase(cfg), active: ex}
		return c, nil
	}

	ep, err := ParseEndpointFor(cfg.Endpoint, cfg.TLSMode, cfg.Protocol)
	if err != nil {
		return nil, err
	}

	c := &Client{ep: ep, cfg: cfg, base: resourceBase(cfg)}

	protocol := cfg.Protocol
	if protocol == ProtocolAuto && ep.Path != "" {
		// A path prefix is an OTLP/HTTP mount point; gRPC cannot use it.
		protocol = ProtocolHTTP
	}
	switch protocol {
	case ProtocolHTTP:
		ex, err := newHTTPExporter(ep, cfg)
		if err != nil {
			return nil, err
		}
		// Fail at startup on a bad address, like the gRPC path does, instead of
		// on the first tick.
		if err := probe(ctx, ep, cfg.DialTimeout); err != nil {
			return nil, err
		}
		c.active = ex
	case ProtocolGRPC:
		ex, err := dialGRPC(ctx, ep, cfg)
		if err != nil {
			return nil, err
		}
		c.active = ex
	default:
		ex, err := dialGRPC(ctx, ep, cfg)
		if err != nil {
			return nil, err
		}
		c.active = ex
		c.httpFallback = true
	}
	return c, nil
}

// Metrics converts and sends metric data points, preserving order.
func (c *Client) Metrics(ctx context.Context, batch []emit.Metric) error {
	for len(batch) > 0 {
		n := min(len(batch), maxMetricsPerRequest)
		req := c.buildMetrics(batch[:n])
		if err := c.do(ctx, func(ex exporter) error { return ex.metrics(ctx, req) }); err != nil {
			c.Failed.Add(1)
			return c.classify("metrics", err)
		}
		c.SentMetrics.Add(int64(n))
		batch = batch[n:]
	}
	return nil
}

// Logs converts and sends log records, preserving order.
func (c *Client) Logs(ctx context.Context, batch []emit.Log) error {
	for len(batch) > 0 {
		n := min(len(batch), maxLogsPerRequest)
		req := c.buildLogs(batch[:n])
		if err := c.do(ctx, func(ex exporter) error { return ex.logs(ctx, req) }); err != nil {
			c.Failed.Add(1)
			return c.classify("logs", err)
		}
		c.SentLogs.Add(int64(n))
		batch = batch[n:]
	}
	return nil
}

// Spans converts and sends spans, preserving order.
func (c *Client) Spans(ctx context.Context, batch []emit.Span) error {
	for len(batch) > 0 {
		n := min(len(batch), maxSpansPerRequest)
		req := c.buildSpans(batch[:n])
		if err := c.do(ctx, func(ex exporter) error { return ex.traces(ctx, req) }); err != nil {
			c.Failed.Add(1)
			return c.classify("traces", err)
		}
		c.SentSpans.Add(int64(n))
		batch = batch[n:]
	}
	return nil
}

// do runs one send against the active transport and, on an auto run, switches
// to OTLP/HTTP once when the endpoint turns out not to speak gRPC. The batch is
// replayed on the new transport, so a transport mismatch never loses data.
func (c *Client) do(ctx context.Context, send func(exporter) error) error {
	c.mu.Lock()
	ex := c.active
	c.mu.Unlock()

	err := send(ex)
	if err == nil || !c.canFallback(err) {
		return err
	}

	httpEx, herr := newHTTPExporter(c.ep, c.cfg)
	if herr != nil {
		return err
	}

	c.mu.Lock()
	if c.active != ex {
		// Another signal switched already: retry on the current transport.
		ex = c.active
		c.mu.Unlock()
		return send(ex)
	}
	c.active = httpEx
	c.httpFallback = false
	c.mu.Unlock()

	_ = ex.close()
	c.notify("endpoint answered HTTP but not gRPC: switching to OTLP/HTTP %s", c.ep)
	return send(httpEx)
}

func (c *Client) canFallback(err error) bool {
	c.mu.Lock()
	allowed := c.httpFallback
	c.mu.Unlock()
	return allowed && isHTTPMismatch(err)
}

// isHTTPMismatch reports whether the endpoint answered HTTP instead of gRPC,
// which is the one failure a different transport can fix.
func isHTTPMismatch(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "unexpected HTTP status code") ||
		strings.Contains(msg, "unexpected content-type")
}

// Describe renders the transport and the resolved endpoint for logs, so a run
// prints what it negotiated rather than an echo of the flag.
func (c *Client) Describe() string {
	c.mu.Lock()
	ex := c.active
	c.mu.Unlock()
	return ex.describe() + " " + c.ep.String()
}

// Secure reports whether the connection uses TLS, so the CLI can tell the
// operator when a TLS-only flag has no effect.
func (c *Client) Secure() bool { return c.ep.TLS }

// Close tears down the connection.
func (c *Client) Close(context.Context) error {
	c.mu.Lock()
	ex := c.active
	c.mu.Unlock()
	return ex.close()
}

func (c *Client) notify(format string, args ...any) {
	if c.cfg.Notify != nil {
		c.cfg.Notify(fmt.Sprintf(format, args...))
	}
}

// Identity attributes.
//
// service.instance.id matters more than it looks: the collector's Prometheus
// exporter maps it onto the `instance` label and *owns* that label, so a
// datapoint attribute called "instance" is silently dropped. Without it the
// mail server's node_exporter-style series (node_filesystem_avail_bytes,
// node_cpu_seconds_total, process_open_fds) would be indistinguishable from the
// lab cluster's own node_exporter inside a sum() or a Grafana panel.
//
// service.version belongs here rather than on each span for the same reason the
// instance id does: a deploy is a fact about the process, not about one request,
// and a version that only exists as a span attribute cannot be joined to a
// metric change. The simulator's own build stamp is deliberately absent - it
// answers nothing about the incident and is exactly the kind of hint that
// shortcuts the analysis.

// resourceBase is the run-wide part of every resource: the deployment identity,
// the SDK that produced the telemetry, and - only in a classroom run - the
// shop_sim.* block that says the data is synthetic.
func resourceBase(cfg Config) []*commonpb.KeyValue {
	env := cfg.Environment
	if env == "" {
		env = "otel-lab"
	}
	base := []*commonpb.KeyValue{
		kv("deployment.environment.name", env),
		// The SDK identity every OTel-instrumented service reports. Without it the
		// data claims to come from nowhere, which is the cheapest possible tell.
		kv("telemetry.sdk.name", "opentelemetry"),
		kv("telemetry.sdk.language", "go"),
		kv("telemetry.sdk.version", sdkVersion),
	}
	if cfg.SimTags {
		// The identity block is what tells a classroom that the data is
		// synthetic. It also names the variant, which is why an evaluation run
		// leaves it off: the checker has to derive the fault from the signals.
		base = append(base,
			kv("shop_sim.synthetic", true),
			kv("shop_sim.scenario", cfg.Scenario),
			kv("shop_sim.variant", cfg.Variant),
			kv("shop_sim.seed", int64(cfg.Seed)),
		)
	}
	return base
}

// assembleResource completes the run-wide attributes with the identity of one
// service at one version, plus - for a service that runs in the cluster - the
// Kubernetes identity a collector's k8sattributes processor would resolve.
//
// It belongs on the resource because it describes the process, and because a
// namespace, a node and a pod are what every other cluster signal is joined on.
// A dataset that runs `kubectl` in its deploy log and never carries a single
// k8s.* attribute describes a cluster that does not exist.
func assembleResource(base []*commonpb.KeyValue, service, version string) *resourcepb.Resource {
	attrs := append([]*commonpb.KeyValue{}, base...)
	attrs = append(attrs,
		kv("service.name", service),
		kv("service.version", version),
		kv("service.instance.id", instanceIDFor(service, version)),
	)
	for _, a := range model.KubernetesAttrs(service, version) {
		attrs = append(attrs, kv(a.Key, a.Val))
	}
	return &resourcepb.Resource{Attributes: attrs}
}

// resourceFor returns the resource for a service at an instant, building it on
// first use. A version change therefore produces a new resource rather than
// rewriting the old one: a pod that was replaced is a different instance.
func (c *Client) resourceFor(service string, at time.Time) *resourcepb.Resource {
	version := c.versionOf(service, at)
	key := service + "\x00" + version
	if r, ok := c.resourceCache(key); ok {
		return r
	}
	r := assembleResource(c.base, service, version)
	c.mu.Lock()
	if c.resources == nil {
		c.resources = map[string]*resourcepb.Resource{}
	}
	c.resources[key] = r
	c.mu.Unlock()
	return r
}

func (c *Client) resourceCache(key string) (*resourcepb.Resource, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.resources[key]
	return r, ok
}

// versionOf resolves a service's version, falling back to the initial build.
func (c *Client) versionOf(service string, at time.Time) string {
	if c.cfg.VersionAt != nil && !at.IsZero() {
		if v := c.cfg.VersionAt(service, at); v != "" {
			return v
		}
	}
	if r, ok := c.resourceCache(service); ok {
		for _, a := range r.Attributes {
			if a.Key == "service.version" {
				return a.Value.GetStringValue()
			}
		}
	}
	return "unknown"
}

// instanceID is a stable per-service instance identifier: the mail server is a
// host, everything else is a pod, so the id looks like the pod name a
// Kubernetes deployment produces. Deriving it from the seed keeps a run
// reproducible.
func instanceIDFor(service, version string) string {
	switch service {
	case model.ServiceMail01:
		// A host, not a pod: its instance is the hostname node_exporter runs on.
		return "mail01.rudisautoteile.ch"
	case model.ServiceTicketing:
		// A bought SaaS: the tenant, not a workload of the shop's.
		return "zammad.rudisautoteile.ch"
	}
	// A pod's instance is its pod name, which is what an operator greps for and
	// what the k8s.pod.name attribute says. A version change produces a new pod,
	// so keeping the id across a deploy would claim the same process changed its
	// own binary.
	return model.PodName(service, version)
}

func resourceOf(resources map[string]*resourcepb.Resource, service string) *resourcepb.Resource {
	if r, ok := resources[service]; ok {
		return r
	}
	return &resourcepb.Resource{Attributes: []*commonpb.KeyValue{kv("service.name", service)}}
}

// histogramState accumulates one histogram series across exports.
//
// Prometheus only accepts cumulative histograms over OTLP: a delta histogram is
// rejected outright with "invalid temporality and type combination". The engine
// produces one histogram per scrape, which is the natural shape for a simulator,
// so the conversion belongs here - it is the same job an SDK's exporter does.
type histogramState struct {
	bounds []float64
	counts []uint64
	count  uint64
	sum    float64
	start  time.Time
}

// buildMetrics converts one batch into a request. Histograms are accumulated
// per series and exported as cumulative, so a data point always carries the
// whole story of that series up to its own timestamp.
func (c *Client) buildMetrics(batch []emit.Metric) *colmetricpb.ExportMetricsServiceRequest {
	// The accumulation happens once per batch, before any transport attempt, so
	// an OTLP/HTTP fallback that replays the request cannot double count.
	c.histMu.Lock()
	defer c.histMu.Unlock()

	// Grouped by resource *and* instrumentation scope, because one service
	// reports through several libraries: its HTTP middleware, its database
	// driver and its own business instruments are different scopes on the same
	// resource, which is exactly what an OTel SDK produces.
	grouped := map[string]map[string]*metricspb.Metric{} // service|scope -> series key -> metric
	order := map[string][]string{}
	scopes := map[string]*commonpb.InstrumentationScope{}
	for _, m := range batch {
		sk := m.Service + "\x00" + scopeForMetric(m.Name)
		bySeries, ok := grouped[sk]
		if !ok {
			bySeries = map[string]*metricspb.Metric{}
			grouped[sk] = bySeries
			scopes[sk] = scope(scopeForMetric(m.Name))
		}
		key := m.Name + "\x00" + m.Unit + "\x00" + string(m.Instrument) + "\x00" + attrKey(m.Attrs)
		mt, ok := bySeries[key]
		if !ok {
			mt = newProtoMetric(m)
			bySeries[key] = mt
			order[sk] = append(order[sk], key)
		}
		point := c.dataPoint(m)
		if point == nil {
			continue
		}
		switch data := mt.Data.(type) {
		case *metricspb.Metric_Sum:
			data.Sum.DataPoints = append(data.Sum.DataPoints, point.(*metricspb.NumberDataPoint))
		case *metricspb.Metric_Gauge:
			data.Gauge.DataPoints = append(data.Gauge.DataPoints, point.(*metricspb.NumberDataPoint))
		case *metricspb.Metric_Histogram:
			data.Histogram.DataPoints = append(data.Histogram.DataPoints, point.(*metricspb.HistogramDataPoint))
		}
	}

	req := &colmetricpb.ExportMetricsServiceRequest{}
	keys := make([]string, 0, len(grouped))
	for sk := range grouped {
		keys = append(keys, sk)
	}
	sortStrings(keys)
	at := batchInstant(len(batch), func(i int) time.Time { return batch[i].Time })
	for _, sk := range keys {
		svc, scopeName, _ := cutKey(sk)
		sm := &metricspb.ScopeMetrics{Scope: scope(scopeName)}
		for _, key := range order[sk] {
			sm.Metrics = append(sm.Metrics, grouped[sk][key])
		}
		req.ResourceMetrics = append(req.ResourceMetrics, &metricspb.ResourceMetrics{
			Resource:     c.resourceFor(svc, at),
			ScopeMetrics: []*metricspb.ScopeMetrics{sm},
		})
	}
	return req
}

// cutKey splits a "service\x00scope" grouping key.
func cutKey(k string) (service, scopeName string, ok bool) {
	for i := 0; i < len(k); i++ {
		if k[i] == 0 {
			return k[:i], k[i+1:], true
		}
	}
	return k, "", false
}

// batchInstant is the instant a batch belongs to: the first record's timestamp,
// or the zero time for an empty batch.
func batchInstant(n int, at func(int) time.Time) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return at(0)
}

func newProtoMetric(m emit.Metric) *metricspb.Metric {
	// The description travels with the metric: the collector forwards it as
	// Prometheus HELP metadata, which is what Grafana shows in the metric
	// browser and on a panel's query editor. Without it every series appears
	// type-less and undocumented, which reads as "generated data" more loudly
	// than any missing label.
	out := &metricspb.Metric{Name: m.Name, Unit: m.Unit, Description: model.Help(m.Name)}
	switch m.Instrument {
	case model.Counter:
		out.Data = &metricspb.Metric_Sum{Sum: &metricspb.Sum{
			AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
			IsMonotonic:            true,
		}}
	case model.Histogram:
		// Cumulative, because that is the only temporality Prometheus accepts
		// for histograms. The counts below are accumulated in dataPoint.
		out.Data = &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
			AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
		}}
	default:
		out.Data = &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{}}
	}
	return out
}

// dataPoint renders one data point of the instrument the batch entry belongs to.
func (c *Client) dataPoint(m emit.Metric) any {
	attrs := attrSet(m.Attrs)
	switch m.Instrument {
	case model.Counter:
		return &metricspb.NumberDataPoint{
			Attributes:        attrs,
			StartTimeUnixNano: uint64(m.Start.UnixNano()),
			TimeUnixNano:      uint64(m.Time.UnixNano()),
			Value:             &metricspb.NumberDataPoint_AsDouble{AsDouble: m.Value},
		}
	case model.Histogram:
		return c.histogramPoint(m, attrs)
	default:
		return &metricspb.NumberDataPoint{
			Attributes:   attrs,
			TimeUnixNano: uint64(m.Time.UnixNano()),
			Value:        &metricspb.NumberDataPoint_AsDouble{AsDouble: m.Value},
		}
	}
}

// histogramPoint folds one scrape into the series' running total and returns a
// cumulative data point. The counts are copied, because the next scrape mutates
// the state behind it.
func (c *Client) histogramPoint(m emit.Metric, attrs []*commonpb.KeyValue) *metricspb.HistogramDataPoint {
	if m.Histogram == nil {
		return nil
	}
	if c.hist == nil {
		c.hist = map[string]*histogramState{}
	}
	key := m.Service + "\x00" + m.Name + "\x00" + attrKey(m.Attrs)
	st, ok := c.hist[key]
	if !ok || !sameBounds(st.bounds, m.Histogram.Bounds) {
		// A new series, or one whose bucket layout changed: both mean the old
		// cumulative state cannot be continued.
		st = &histogramState{
			bounds: append([]float64(nil), m.Histogram.Bounds...),
			counts: make([]uint64, len(m.Histogram.Bounds)+1),
			start:  m.Start,
		}
		if st.start.IsZero() || !st.start.Before(m.Time) {
			st.start = m.Time
		}
		c.hist[key] = st
	}
	for i, n := range m.Histogram.Counts {
		if i < len(st.counts) {
			st.counts[i] += n
		}
	}
	st.count += m.Histogram.Count
	st.sum += m.Histogram.Sum

	return &metricspb.HistogramDataPoint{
		Attributes:        attrs,
		StartTimeUnixNano: uint64(st.start.UnixNano()),
		TimeUnixNano:      uint64(m.Time.UnixNano()),
		Count:             st.count,
		Sum:               ptr(st.sum),
		ExplicitBounds:    append([]float64(nil), st.bounds...),
		BucketCounts:      append([]uint64(nil), st.counts...),
	}
}

func sameBounds(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (c *Client) buildLogs(batch []emit.Log) *collogspb.ExportLogsServiceRequest {
	grouped := map[string][]*logspb.LogRecord{}
	for _, l := range batch {
		rec := &logspb.LogRecord{
			TimeUnixNano:   uint64(l.Time.UnixNano()),
			SeverityNumber: severityNumber(l.Severity),
			SeverityText:   l.Severity,
			Body:           &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: l.Body}},
			Attributes:     attrsOf(l.Attrs),
			TraceId:        l.TraceID,
			SpanId:         l.SpanID,
		}
		grouped[l.Service] = append(grouped[l.Service], rec)
	}

	req := &collogspb.ExportLogsServiceRequest{}
	at := batchInstant(len(batch), func(i int) time.Time { return batch[i].Time })
	services := make([]string, 0, len(grouped))
	for svc := range grouped {
		services = append(services, svc)
	}
	sortStrings(services)
	for _, svc := range services {
		req.ResourceLogs = append(req.ResourceLogs, &logspb.ResourceLogs{
			Resource: c.resourceFor(svc, at),
			ScopeLogs: []*logspb.ScopeLogs{{
				Scope:      scope(scopeForLogs(svc)),
				LogRecords: grouped[svc],
			}},
		})
	}
	return req
}

func (c *Client) buildSpans(batch []emit.Span) *coltracerb.ExportTraceServiceRequest {
	grouped := map[string][]*tracepb.Span{}
	for _, s := range batch {
		grouped[s.Service] = append(grouped[s.Service], &tracepb.Span{
			TraceId:           s.TraceID,
			SpanId:            s.SpanID,
			ParentSpanId:      s.ParentSpanID,
			Name:              s.Name,
			Kind:              tracepb.Span_SpanKind(s.Kind),
			StartTimeUnixNano: uint64(s.Start.UnixNano()),
			EndTimeUnixNano:   uint64(s.End.UnixNano()),
			Attributes:        attrsOf(s.Attrs),
			Status:            spanStatus(s),
		})
	}

	req := &coltracerb.ExportTraceServiceRequest{}
	at := batchInstant(len(batch), func(i int) time.Time { return batch[i].Start })
	services := make([]string, 0, len(grouped))
	for svc := range grouped {
		services = append(services, svc)
	}
	sortStrings(services)
	for _, svc := range services {
		req.ResourceSpans = append(req.ResourceSpans, &tracepb.ResourceSpans{
			Resource: c.resourceFor(svc, at),
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: scope(scopeForTraces(svc)),
				Spans: grouped[svc],
			}},
		})
	}
	return req
}

func spanStatus(s emit.Span) *tracepb.Status {
	switch s.Status {
	case emit.StatusError:
		return &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: s.StatusMsg}
	case emit.StatusOK:
		return &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK}
	default:
		return nil
	}
}

func (c *Client) classify(signal string, err error) error {
	base := fmt.Errorf("otlp %s: %w", signal, err)
	if c.cfg.CaptureDir != "" {
		// A capture failure is a filesystem error; the TLS/transport hints below
		// would only mislead.
		return base
	}
	if st, ok := status.FromError(err); ok &&
		(st.Code() == codes.Unavailable || st.Code() == codes.ResourceExhausted ||
			st.Code() == codes.DeadlineExceeded) {
		base = fmt.Errorf("otlp %s: collector unavailable or overloaded: %w", signal, err)
	}
	return transportError(base, c.ep)
}

// transportError appends the most likely fix to a connection-level failure.
func transportError(err error, ep Endpoint) error {
	if h := hint(ep, err); h != "" {
		return fmt.Errorf("%w; %s", err, h)
	}
	return err
}

// hint names the usual causes of a failure that survived the dial. Every branch
// is an error operators actually hit when they point shop-sim at something that
// is not a plain OTLP/gRPC port.
func hint(ep Endpoint, err error) string {
	msg := err.Error()
	switch {
	case isHTTPMismatch(err):
		return fmt.Sprintf(
			"%s answered HTTP but not gRPC/OTLP: it is an OTLP/HTTP endpoint, so use --otlp-protocol http, "+
				"or point at the collector's gRPC port", ep.Target())
	case strings.Contains(msg, "first record does not look like a TLS handshake"):
		return fmt.Sprintf("%s speaks plaintext: use http://%s", ep.Target(), ep.Target())
	case strings.Contains(msg, "certificate signed by unknown authority"),
		strings.Contains(msg, "certificate is not trusted"),
		strings.Contains(msg, "failed to verify certificate"):
		return "the collector certificate is not signed by a trusted CA: pass --otlp-ca with the CA bundle, " +
			"or --otlp-skip-verify for a lab collector"
	case strings.Contains(msg, "not valid for"), strings.Contains(msg, "cannot validate certificate for"):
		return fmt.Sprintf("the certificate does not cover %s: use the name it was issued for, or "+
			"--otlp-skip-verify for a lab collector", ep.Host)
	case strings.Contains(msg, "context deadline exceeded"):
		if ep.TLS {
			return fmt.Sprintf("no TLS/gRPC session came up on %s: check that the collector serves TLS on that port "+
				"and that nothing in between terminates it", ep.Target())
		}
		return fmt.Sprintf("no gRPC session came up on %s: an HTTPS front end (port 443 usually) needs TLS, "+
			"so use https://%s or --otlp-tls", ep.Target(), ep.Target())
	}
	return ""
}

func severityNumber(text string) logspb.SeverityNumber {
	switch text {
	case "TRACE":
		return logspb.SeverityNumber_SEVERITY_NUMBER_TRACE
	case "DEBUG":
		return logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG
	case "WARN":
		return logspb.SeverityNumber_SEVERITY_NUMBER_WARN
	case "ERROR":
		return logspb.SeverityNumber_SEVERITY_NUMBER_ERROR
	default:
		return logspb.SeverityNumber_SEVERITY_NUMBER_INFO
	}
}

func scope(name string) *commonpb.InstrumentationScope {
	return &commonpb.InstrumentationScope{Name: name}
}

// Instrumentation scopes.
//
// A single "shop-sim" scope on every signal is the cheapest tell in a dataset:
// an OTel SDK names the library that created the instrument, and that name is
// the answer to "which middleware measured this?". The scopes below are what the
// stack the resource claims to be would actually produce - one per library, not
// one per service, because a service reports through several of them.
const (
	scopeOTelHTTP   = "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	scopeOTelSQL    = "github.com/XSAM/otelsql"
	scopePostfix    = "github.com/rudisstein/postfix_exporter"
	scopeNodeExport = "github.com/prometheus/node_exporter"
	scopeSlog       = "log/slog"
	scopeOTelTracer = "go.opentelemetry.io/otel/sdk/trace"
	scopeCI         = "gitlab.com/gitlab-org/ci-exporter"
	scopeHelpdesk   = "github.com/rudisstein/helpdesk-bridge"
)

// scopeForMetric names the library that would have created an instrument of this
// family. The prefix is the giveaway: everything the shop hands to OTel uses the
// semconv libraries, and everything the mail server reports comes from an
// exporter that speaks Prometheus names.
func scopeForMetric(name string) string {
	switch {
	case strings.HasPrefix(name, "http.server."), strings.HasPrefix(name, "http.client."):
		return scopeOTelHTTP
	case strings.HasPrefix(name, "db."):
		return scopeOTelSQL
	case strings.HasPrefix(name, "node_"), strings.HasPrefix(name, "process_"),
		strings.HasPrefix(name, "postfix."), strings.HasPrefix(name, "dovecot."),
		strings.HasPrefix(name, "smtp."):
		return scopePostfix
	case strings.HasPrefix(name, "messaging."):
		return "github.com/rudisstein/mail-relay/internal/smtp"
	case strings.HasPrefix(name, "newsletter."):
		return "github.com/rudisstein/newsletter-worker/internal/batch"
	case strings.HasPrefix(name, "delivery."):
		return scopeCI
	case strings.HasPrefix(name, "ticketing."):
		return scopeHelpdesk
	case strings.HasPrefix(name, "slo."):
		return "github.com/rudisstein/shop-web/internal/slo"
	default: // shop.* business metrics
		return "github.com/rudisstein/shop-checkout/internal/orders"
	}
}

// scopeForLogs is the logging library. The shop's services log through slog with
// an OTel bridge; the mail server's lines are read from its own files.
func scopeForLogs(service string) string {
	switch service {
	case model.ServiceMail01, model.ServicePostgres:
		return "github.com/rudisstein/filelog-receiver"
	case model.ServiceTicketing:
		return scopeHelpdesk
	case model.ServiceDelivery:
		return scopeCI
	default:
		return scopeSlog
	}
}

// scopeForTraces is the tracer name: the package that opened the span, which is
// how a real tracer registry reads.
func scopeForTraces(service string) string {
	switch service {
	case model.ServicePostgres:
		return scopeOTelSQL
	case model.ServiceDelivery:
		return scopeCI
	default:
		return "github.com/rudisstein/" + service + "/internal/http"
	}
}

func kv(key string, val any) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: anyValue(val)}
}

func anyValue(val any) *commonpb.AnyValue {
	switch v := val.(type) {
	case string:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}
	case bool:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: v}}
	case int:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(v)}}
	case int64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}
	case float64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: v}}
	case []string:
		vals := make([]*commonpb.AnyValue, 0, len(v))
		for _, s := range v {
			vals = append(vals, anyValue(s))
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{
			ArrayValue: &commonpb.ArrayValue{Values: vals},
		}}
	default:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: fmt.Sprint(v)}}
	}
}

func attrsOf(attrs []emit.Attr) []*commonpb.KeyValue {
	out := make([]*commonpb.KeyValue, 0, len(attrs))
	for _, a := range attrs {
		out = append(out, kv(a.Key, a.Val))
	}
	return out
}

func attrSet(m map[string]string) []*commonpb.KeyValue {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	out := make([]*commonpb.KeyValue, 0, len(keys))
	for _, k := range keys {
		out = append(out, kv(k, m[k]))
	}
	return out
}

// attrKey renders a label set as a stable map key.
func attrKey(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	out := make([]byte, 0, len(m)*16)
	for _, k := range keys {
		out = append(out, k...)
		out = append(out, '=')
		out = append(out, m[k]...)
		out = append(out, 0)
	}
	return string(out)
}

func sortStrings(s []string) {
	if len(s) < 2 {
		return
	}
	// Insertion sort: the slices are tiny and this keeps the code dependency free
	// while preserving a stable order.
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func ptr(v float64) *float64 { return &v }

// EndpointFromEnv resolves the collector endpoint from the standard variable,
// falling back to the explicit value.
func EndpointFromEnv(explicit, env string) string {
	if explicit != "" {
		return explicit
	}
	return env
}
