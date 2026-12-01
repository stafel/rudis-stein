// Package otlp ships neutral telemetry records to an OTLP/gRPC collector.
//
// It does not use the OpenTelemetry SDK: the simulator fabricates every
// timestamp, so the SDK's batching and clock behaviour would only get in the
// way. Records are converted to OTLP protobuf directly and the order they are
// handed to the client is preserved, which backdated loading depends on.
package otlp

import (
	"context"
	"crypto/tls"
	"fmt"
	"strconv"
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
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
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
	Endpoint    string
	TLS         bool
	DialTimeout time.Duration
	Timeout     time.Duration
	// Identity attributes, attached to every resource so that a student can
	// tell synthetic data from anything else in the cluster.
	Scenario    string
	Variant     string
	Seed        uint64
	Build       string
	Environment string
}

// Client implements emit.Sink over OTLP/gRPC.
type Client struct {
	conn      *grpc.ClientConn
	metrics   colmetricpb.MetricsServiceClient
	logs      collogspb.LogsServiceClient
	traces    coltracerb.TraceServiceClient
	timeout   time.Duration
	resources map[string]*resourcepb.Resource

	SentMetrics atomic.Int64
	SentLogs    atomic.Int64
	SentSpans   atomic.Int64
	Failed      atomic.Int64
}

// New dials the collector.
func New(ctx context.Context, cfg Config) (*Client, error) {
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("otlp: endpoint is required")
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout == 0 {
		dialTimeout = 5 * time.Second
	}
	var creds grpc.DialOption = grpc.WithTransportCredentials(insecure.NewCredentials())
	if cfg.TLS {
		creds = grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12}))
	}

	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := grpc.DialContext(dialCtx, cfg.Endpoint,
		creds,
		grpc.WithBlock(),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallSendMsgSize(32<<20),
			grpc.MaxCallRecvMsgSize(8<<20),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("otlp: dial %s: %w", cfg.Endpoint, err)
	}

	env := cfg.Environment
	if env == "" {
		env = "otel-lab"
	}
	base := []*commonpb.KeyValue{
		kv("deployment.environment.name", env),
		kv("shop_sim.synthetic", true),
		kv("shop_sim.scenario", cfg.Scenario),
		kv("shop_sim.variant", cfg.Variant),
		kv("shop_sim.seed", int64(cfg.Seed)),
	}
	if cfg.Build != "" {
		base = append(base, kv("shop_sim.build", cfg.Build))
	}

	resources := make(map[string]*resourcepb.Resource, len(model.Services()))
	for _, svc := range model.Services() {
		attrs := append(append([]*commonpb.KeyValue{}, base...), kv("service.name", svc))
		resources[svc] = &resourcepb.Resource{Attributes: attrs}
	}

	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 20 * time.Second
	}
	return &Client{
		conn:      conn,
		metrics:   colmetricpb.NewMetricsServiceClient(conn),
		logs:      collogspb.NewLogsServiceClient(conn),
		traces:    coltracerb.NewTraceServiceClient(conn),
		timeout:   timeout,
		resources: resources,
	}, nil
}

// Metrics converts and sends metric data points, preserving order.
func (c *Client) Metrics(ctx context.Context, batch []emit.Metric) error {
	for len(batch) > 0 {
		n := min(len(batch), maxMetricsPerRequest)
		if err := c.sendMetrics(ctx, batch[:n]); err != nil {
			c.Failed.Add(1)
			return err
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
		if err := c.sendLogs(ctx, batch[:n]); err != nil {
			c.Failed.Add(1)
			return err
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
		if err := c.sendSpans(ctx, batch[:n]); err != nil {
			c.Failed.Add(1)
			return err
		}
		c.SentSpans.Add(int64(n))
		batch = batch[n:]
	}
	return nil
}

// Close tears down the connection.
func (c *Client) Close(context.Context) error { return c.conn.Close() }

func (c *Client) resource(service string) *resourcepb.Resource {
	if r, ok := c.resources[service]; ok {
		return r
	}
	return &resourcepb.Resource{Attributes: []*commonpb.KeyValue{kv("service.name", service)}}
}

func (c *Client) call(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.timeout)
}

func (c *Client) sendMetrics(ctx context.Context, batch []emit.Metric) error {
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
		addDataPoint(mt, m)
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
			Resource:     c.resource(svc),
			ScopeMetrics: []*metricspb.ScopeMetrics{sm},
		})
	}

	callCtx, cancel := c.call(ctx)
	defer cancel()
	if _, err := c.metrics.Export(callCtx, req); err != nil {
		return classify("metrics", err)
	}
	return nil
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
		out.Data = &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
			AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA,
		}}
	default:
		out.Data = &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{}}
	}
	return out
}

func addDataPoint(mt *metricspb.Metric, m emit.Metric) {
	attrs := attrSet(m.Attrs)
	switch data := mt.Data.(type) {
	case *metricspb.Metric_Sum:
		data.Sum.DataPoints = append(data.Sum.DataPoints, &metricspb.NumberDataPoint{
			Attributes:        attrs,
			StartTimeUnixNano: uint64(m.Start.UnixNano()),
			TimeUnixNano:      uint64(m.Time.UnixNano()),
			Value:             &metricspb.NumberDataPoint_AsDouble{AsDouble: m.Value},
		})
	case *metricspb.Metric_Gauge:
		data.Gauge.DataPoints = append(data.Gauge.DataPoints, &metricspb.NumberDataPoint{
			Attributes:   attrs,
			TimeUnixNano: uint64(m.Time.UnixNano()),
			Value:        &metricspb.NumberDataPoint_AsDouble{AsDouble: m.Value},
		})
	case *metricspb.Metric_Histogram:
		if m.Histogram == nil {
			return
		}
		data.Histogram.DataPoints = append(data.Histogram.DataPoints, &metricspb.HistogramDataPoint{
			Attributes:        attrs,
			StartTimeUnixNano: uint64(m.Start.UnixNano()),
			TimeUnixNano:      uint64(m.Time.UnixNano()),
			Count:             m.Histogram.Count,
			Sum:               ptr(m.Histogram.Sum),
			ExplicitBounds:    m.Histogram.Bounds,
			BucketCounts:      m.Histogram.Counts,
		})
	}
}

func (c *Client) sendLogs(ctx context.Context, batch []emit.Log) error {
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
			Resource: c.resource(svc),
			ScopeLogs: []*logspb.ScopeLogs{{
				Scope:      scope("shop-sim"),
				LogRecords: grouped[svc],
			}},
		})
	}

	callCtx, cancel := c.call(ctx)
	defer cancel()
	if _, err := c.logs.Export(callCtx, req); err != nil {
		return classify("logs", err)
	}
	return nil
}

func (c *Client) sendSpans(ctx context.Context, batch []emit.Span) error {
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
			Resource: c.resource(svc),
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: scope("shop-sim"),
				Spans: grouped[svc],
			}},
		})
	}

	callCtx, cancel := c.call(ctx)
	defer cancel()
	if _, err := c.traces.Export(callCtx, req); err != nil {
		return classify("traces", err)
	}
	return nil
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

func classify(signal string, err error) error {
	st, ok := status.FromError(err)
	if ok && (st.Code() == codes.Unavailable || st.Code() == codes.ResourceExhausted ||
		st.Code() == codes.DeadlineExceeded) {
		return fmt.Errorf("otlp %s: collector unavailable or overloaded: %w", signal, err)
	}
	return fmt.Errorf("otlp %s: %w", signal, err)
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

// Describe renders the client target for logs.
func (c *Client) Describe() string {
	return "otlp/gRPC " + strconv.Itoa(int(c.SentMetrics.Load())) + " metric points sent"
}
