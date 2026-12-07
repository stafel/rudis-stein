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
	"encoding/binary"
	"fmt"
	"hash/fnv"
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
}

// Client implements emit.Sink over OTLP.
type Client struct {
	ep        Endpoint
	cfg       Config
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
		c := &Client{cfg: cfg, resources: buildResources(cfg), active: ex}
		return c, nil
	}

	ep, err := ParseEndpointFor(cfg.Endpoint, cfg.TLSMode, cfg.Protocol)
	if err != nil {
		return nil, err
	}

	c := &Client{ep: ep, cfg: cfg, resources: buildResources(cfg)}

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
		req := buildLogs(c.resources, batch[:n])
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
		req := buildSpans(c.resources, batch[:n])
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

// buildResources attaches the identity attributes to every service so that a
// student can tell synthetic data from anything else in the cluster.
//
// Only the identity of the run is attached. The simulator's own build stamp
// used to be here as well; it answers nothing about the incident and is exactly
// the kind of hint that shortcuts the analysis, so it is not emitted.
//
// service.instance.id matters more than it looks: the collector's Prometheus
// exporter maps it onto the `instance` label and *owns* that label, so a
// datapoint attribute called "instance" is silently dropped. Without it the
// mail server's node_exporter-style series (node_filesystem_avail_bytes,
// node_cpu_seconds_total, process_open_fds) would be indistinguishable from the
// lab cluster's own node_exporter inside a sum() or a Grafana panel.
func buildResources(cfg Config) map[string]*resourcepb.Resource {
	env := cfg.Environment
	if env == "" {
		env = "otel-lab"
	}
	base := []*commonpb.KeyValue{kv("deployment.environment.name", env)}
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

	resources := make(map[string]*resourcepb.Resource, len(model.Services()))
	for _, svc := range model.Services() {
		attrs := append(append([]*commonpb.KeyValue{}, base...),
			kv("service.name", svc),
			kv("service.instance.id", instanceID(cfg.Seed, svc)),
		)
		resources[svc] = &resourcepb.Resource{Attributes: attrs}
	}
	return resources
}

// instanceID is a stable per-service instance identifier: the mail server is a
// host, everything else is a pod, so the id looks like the pod name a
// Kubernetes deployment produces. Deriving it from the seed keeps a run
// reproducible.
func instanceID(seed uint64, service string) string {
	if service == model.ServiceMail01 {
		return "mail01.rudisauto.ch"
	}
	h := fnv.New32a()
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], seed)
	_, _ = h.Write(b[:])
	_, _ = h.Write([]byte(service))
	return fmt.Sprintf("%s-%x", service, h.Sum32())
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

	grouped := map[string]map[string]*metricspb.Metric{} // service -> series key -> metric
	order := map[string][]string{}
	for _, m := range batch {
		bySeries, ok := grouped[m.Service]
		if !ok {
			bySeries = map[string]*metricspb.Metric{}
			grouped[m.Service] = bySeries
		}
		key := m.Name + "\x00" + m.Unit + "\x00" + string(m.Instrument) + "\x00" + attrKey(m.Attrs)
		mt, ok := bySeries[key]
		if !ok {
			mt = newProtoMetric(m)
			bySeries[key] = mt
			order[m.Service] = append(order[m.Service], key)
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
	services := make([]string, 0, len(grouped))
	for svc := range grouped {
		services = append(services, svc)
	}
	sortStrings(services)
	for _, svc := range services {
		sm := &metricspb.ScopeMetrics{Scope: scope("shop-sim")}
		for _, key := range order[svc] {
			sm.Metrics = append(sm.Metrics, grouped[svc][key])
		}
		req.ResourceMetrics = append(req.ResourceMetrics, &metricspb.ResourceMetrics{
			Resource:     resourceOf(c.resources, svc),
			ScopeMetrics: []*metricspb.ScopeMetrics{sm},
		})
	}
	return req
}

func newProtoMetric(m emit.Metric) *metricspb.Metric {
	out := &metricspb.Metric{Name: m.Name, Unit: m.Unit}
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

func buildLogs(resources map[string]*resourcepb.Resource, batch []emit.Log) *collogspb.ExportLogsServiceRequest {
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
	services := make([]string, 0, len(grouped))
	for svc := range grouped {
		services = append(services, svc)
	}
	sortStrings(services)
	for _, svc := range services {
		req.ResourceLogs = append(req.ResourceLogs, &logspb.ResourceLogs{
			Resource: resourceOf(resources, svc),
			ScopeLogs: []*logspb.ScopeLogs{{
				Scope:      scope("shop-sim"),
				LogRecords: grouped[svc],
			}},
		})
	}
	return req
}

func buildSpans(resources map[string]*resourcepb.Resource, batch []emit.Span) *coltracerb.ExportTraceServiceRequest {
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
	services := make([]string, 0, len(grouped))
	for svc := range grouped {
		services = append(services, svc)
	}
	sortStrings(services)
	for _, svc := range services {
		req.ResourceSpans = append(req.ResourceSpans, &tracepb.ResourceSpans{
			Resource: resourceOf(resources, svc),
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: scope("shop-sim"),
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
