package otlp

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracerb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
)

// recorder collects what a real collector would receive.
type recorder struct {
	mu      sync.Mutex
	metrics []*colmetricpb.ExportMetricsServiceRequest
	logs    []*collogspb.ExportLogsServiceRequest
	traces  []*coltracerb.ExportTraceServiceRequest
}

// The three OTLP services all define Export with different signatures, so each
// gets its own small server type sharing one recorder.
type metricsSrv struct {
	colmetricpb.UnimplementedMetricsServiceServer
	rec *recorder
}

func (s metricsSrv) Export(_ context.Context, req *colmetricpb.ExportMetricsServiceRequest) (*colmetricpb.ExportMetricsServiceResponse, error) {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	s.rec.metrics = append(s.rec.metrics, req)
	return &colmetricpb.ExportMetricsServiceResponse{}, nil
}

type logsSrv struct {
	collogspb.UnimplementedLogsServiceServer
	rec *recorder
}

func (s logsSrv) Export(_ context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	s.rec.logs = append(s.rec.logs, req)
	return &collogspb.ExportLogsServiceResponse{}, nil
}

type tracesSrv struct {
	coltracerb.UnimplementedTraceServiceServer
	rec *recorder
}

func (s tracesSrv) Export(_ context.Context, req *coltracerb.ExportTraceServiceRequest) (*coltracerb.ExportTraceServiceResponse, error) {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	s.rec.traces = append(s.rec.traces, req)
	return &coltracerb.ExportTraceServiceResponse{}, nil
}

func startCollector(t *testing.T) (*recorder, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	fc := &recorder{}
	colmetricpb.RegisterMetricsServiceServer(srv, metricsSrv{rec: fc})
	collogspb.RegisterLogsServiceServer(srv, logsSrv{rec: fc})
	coltracerb.RegisterTraceServiceServer(srv, tracesSrv{rec: fc})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return fc, lis.Addr().String()
}

func newClient(t *testing.T, endpoint string) *Client {
	t.Helper()
	c, err := New(context.Background(), Config{
		Endpoint: endpoint, Scenario: "newsletter-leak", Variant: "leak-to-field",
		Seed: 20241201,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func TestMetricsCarryResourceAndOrder(t *testing.T) {
	fc, addr := startCollector(t)
	c := newClient(t, addr)

	base := time.Date(2024, 12, 4, 15, 0, 0, 0, time.UTC)
	var batch []emit.Metric
	for i := 0; i < 3; i++ {
		batch = append(batch, emit.Metric{
			Service: model.ServiceShopWeb, Name: "http.server.request.count",
			Unit: "{request}", Instrument: model.Counter,
			Time: base.Add(time.Duration(i) * 15 * time.Second), Start: base,
			Value: float64(i * 10),
			Attrs: map[string]string{"http.route": "/", "http.response.status_code": "200"},
		})
	}
	if err := c.Metrics(context.Background(), batch); err != nil {
		t.Fatalf("export: %v", err)
	}
	if c.SentMetrics.Load() != 3 {
		t.Fatalf("sent %d points", c.SentMetrics.Load())
	}
	if len(fc.metrics) != 1 {
		t.Fatalf("want 1 request, got %d", len(fc.metrics))
	}

	rm := fc.metrics[0].ResourceMetrics[0]
	attrs := map[string]string{}
	for _, a := range rm.Resource.Attributes {
		attrs[a.Key] = a.Value.GetStringValue()
	}
	if attrs["service.name"] != model.ServiceShopWeb {
		t.Fatalf("service.name = %q", attrs["service.name"])
	}
	if attrs["shop_sim.synthetic"] != "" {
		// it is a bool attribute
	}
	if attrs["deployment.environment.name"] != "otel-lab" {
		t.Fatalf("environment = %q", attrs["deployment.environment.name"])
	}
	if attrs["shop_sim.scenario"] != "newsletter-leak" || attrs["shop_sim.variant"] != "leak-to-field" {
		t.Fatalf("identity attributes missing: %v", attrs)
	}
	// The simulator's own build stamp is not part of the data: it answers
	// nothing about the incident and shortcuts the analysis.
	if _, ok := attrs["shop_sim.build"]; ok {
		t.Fatalf("resource carries the simulator build: %v", attrs)
	}

	m := rm.ScopeMetrics[0].Metrics[0]
	sum := m.GetSum()
	if sum == nil {
		t.Fatal("counter became a non-sum metric")
	}
	if sum.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE {
		t.Fatal("sum is not cumulative")
	}
	if len(sum.DataPoints) != 3 {
		t.Fatalf("want 3 data points, got %d", len(sum.DataPoints))
	}
	// Order must be preserved, because backdated samples are applied in order.
	for i, dp := range sum.DataPoints {
		if got, want := dp.GetAsDouble(), float64(i*10); got != want {
			t.Fatalf("point %d = %v, want %v", i, got, want)
		}
		if dp.TimeUnixNano != uint64(base.Add(time.Duration(i)*15*time.Second).UnixNano()) {
			t.Fatalf("point %d has the wrong timestamp", i)
		}
	}
}

func TestHistogramAndGaugeShape(t *testing.T) {
	fc, addr := startCollector(t)
	c := newClient(t, addr)

	h := emit.NewHistogram([]float64{0.1, 1, 10})
	h.Observe(0.05)
	h.Observe(5)
	now := time.Now().UTC()
	err := c.Metrics(context.Background(), []emit.Metric{
		{
			Service: model.ServiceShopWeb, Name: "http.server.request.duration", Unit: "s",
			Instrument: model.Histogram, Time: now, Start: now.Add(-15 * time.Second),
			Attrs: map[string]string{"http.route": "/"}, Histogram: h,
		},
		{
			Service: model.ServiceMail01, Name: "postfix.qmgr.messages", Unit: "{message}",
			Instrument: model.Gauge, Time: now, Value: 42,
			Attrs: map[string]string{"queue": "active"},
		},
	})
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	var hist, gauge bool
	for _, rm := range fc.metrics[0].ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				switch m.Name {
				case "http.server.request.duration":
					hd := m.GetHistogram()
					if hd == nil || len(hd.DataPoints) != 1 {
						t.Fatal("histogram missing or empty")
					}
					dp := hd.DataPoints[0]
					if dp.Count != 2 {
						t.Fatalf("histogram count = %d", dp.Count)
					}
					if len(dp.BucketCounts) != 4 || dp.BucketCounts[0] != 1 || dp.BucketCounts[2] != 1 {
						t.Fatalf("bucket counts = %v", dp.BucketCounts)
					}
					if len(dp.ExplicitBounds) != 3 {
						t.Fatalf("bounds = %v", dp.ExplicitBounds)
					}
					hist = true
				case "postfix.qmgr.messages":
					g := m.GetGauge()
					if g == nil || len(g.DataPoints) != 1 || g.DataPoints[0].GetAsDouble() != 42 {
						t.Fatal("gauge not preserved")
					}
					gauge = true
				}
			}
		}
	}
	if !hist || !gauge {
		t.Fatalf("histogram=%v gauge=%v", hist, gauge)
	}
}

func TestLogsAndSpans(t *testing.T) {
	fc, addr := startCollector(t)
	c := newClient(t, addr)

	traceID := []byte("0123456789abcdef")
	spanID := []byte("01234567")
	now := time.Now().UTC()

	err := c.Logs(context.Background(), []emit.Log{{
		Service: model.ServiceMail01, Time: now, Severity: "WARN",
		Body:  "smtp[4F2A1B]: status=deferred",
		Attrs: emit.Attrs("queue", "deferred", "attempt", 3),
	}})
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	if len(fc.logs) != 1 {
		t.Fatalf("want 1 log request, got %d", len(fc.logs))
	}
	rec := fc.logs[0].ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	if rec.SeverityText != "WARN" {
		t.Fatalf("severity = %q", rec.SeverityText)
	}
	if rec.Body.GetStringValue() != "smtp[4F2A1B]: status=deferred" {
		t.Fatalf("body = %q", rec.Body.GetStringValue())
	}
	// The mail server must not carry a trace id: that gap is deliberate.
	if len(rec.TraceId) != 0 {
		t.Fatal("mail01 log unexpectedly correlates to a trace")
	}

	err = c.Spans(context.Background(), []emit.Span{{
		Service: model.ServiceShopWeb, Name: "GET /", TraceID: traceID, SpanID: spanID,
		Kind: emit.KindServer, Start: now, End: now.Add(120 * time.Millisecond),
		Status: emit.StatusError, StatusMsg: "HTTP 500",
		Attrs: emit.Attrs("http.route", "/"),
	}})
	if err != nil {
		t.Fatalf("spans: %v", err)
	}
	sp := fc.traces[0].ResourceSpans[0].ScopeSpans[0].Spans[0]
	if string(sp.TraceId) != string(traceID) || string(sp.SpanId) != string(spanID) {
		t.Fatal("ids not preserved")
	}
	if sp.Kind != tracepb.Span_SPAN_KIND_SERVER {
		t.Fatalf("kind = %v", sp.Kind)
	}
	if sp.Status.GetCode() != tracepb.Status_STATUS_CODE_ERROR {
		t.Fatalf("status = %v", sp.Status)
	}
	if len(sp.ParentSpanId) != 0 {
		t.Fatal("root span has a parent")
	}
}

func TestChunking(t *testing.T) {
	fc, addr := startCollector(t)
	c := newClient(t, addr)

	batch := make([]emit.Metric, maxMetricsPerRequest+10)
	now := time.Now().UTC()
	for i := range batch {
		batch[i] = emit.Metric{
			Service: model.ServiceShopWeb, Name: "x", Instrument: model.Gauge,
			Time: now, Value: float64(i), Attrs: map[string]string{"i": "same"},
		}
	}
	if err := c.Metrics(context.Background(), batch); err != nil {
		t.Fatalf("export: %v", err)
	}
	if len(fc.metrics) != 2 {
		t.Fatalf("want 2 chunked requests, got %d", len(fc.metrics))
	}
}

func TestUnreachableEndpoint(t *testing.T) {
	_, err := New(context.Background(), Config{Endpoint: "127.0.0.1:1", DialTimeout: 300 * time.Millisecond})
	if err == nil {
		t.Fatal("expected a dial error")
	}
}

var _ logspb.SeverityNumber = logspb.SeverityNumber_SEVERITY_NUMBER_INFO
