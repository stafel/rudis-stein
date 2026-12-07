package otlp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracerb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// captureExporter writes the OTLP requests to newline-delimited JSON instead of
// sending them. It exists so the telemetry can be evaluated without a collector,
// Prometheus, Loki or Tempo: the same protobuf messages a backend would receive
// are recorded, and the evaluator queries the recording.
//
// The capture is deliberately the *converted* form, not the engine's internal
// records: histograms are already cumulative and resource attributes are already
// attached, so a realism check sees what a backend would see. A capture is
// therefore also replayable into a real collector later.
type captureExporter struct {
	dir string
	mu  sync.Mutex

	metricsFile *os.File
	logsFile    *os.File
	spansFile   *os.File
	metricsW    *bufio.Writer
	logsW       *bufio.Writer
	spansW      *bufio.Writer
	metricsEnc  *json.Encoder
	logsEnc     *json.Encoder
	spansEnc    *json.Encoder

	counts captureCounts
	closed bool
}

type captureCounts struct {
	MetricPoints int64 `json:"metric_points"`
	LogRecords   int64 `json:"log_records"`
	Spans        int64 `json:"spans"`
}

// captureMetric is one metric data point as a backend would store it: one row
// per point, with the label set flattened and the histogram buckets expanded.
type captureMetric struct {
	Kind        string            `json:"kind"`
	Service     string            `json:"service"`
	Scope       string            `json:"scope"`
	Name        string            `json:"name"`
	Unit        string            `json:"unit,omitempty"`
	Type        string            `json:"type"`
	Temporality string            `json:"temporality,omitempty"`
	Attributes  map[string]any    `json:"attributes,omitempty"`
	Resource    map[string]any    `json:"resource,omitempty"`
	Start       string            `json:"start,omitempty"`
	Time        string            `json:"time"`
	Value       *float64          `json:"value,omitempty"`
	Histogram   *captureHistogram `json:"histogram,omitempty"`
}

type captureHistogram struct {
	Bounds []float64 `json:"bounds"`
	Counts []uint64  `json:"counts"`
	Count  uint64    `json:"count"`
	Sum    float64   `json:"sum"`
}

type captureLog struct {
	Kind       string         `json:"kind"`
	Service    string         `json:"service"`
	Scope      string         `json:"scope"`
	Resource   map[string]any `json:"resource,omitempty"`
	Time       string         `json:"time"`
	Severity   string         `json:"severity,omitempty"`
	Body       string         `json:"body"`
	Attributes map[string]any `json:"attributes,omitempty"`
	TraceID    string         `json:"trace_id,omitempty"`
	SpanID     string         `json:"span_id,omitempty"`
}

type captureSpan struct {
	Kind          string         `json:"kind"`
	Service       string         `json:"service"`
	Scope         string         `json:"scope"`
	Resource      map[string]any `json:"resource,omitempty"`
	Name          string         `json:"name"`
	TraceID       string         `json:"trace_id"`
	SpanID        string         `json:"span_id"`
	ParentSpanID  string         `json:"parent_span_id,omitempty"`
	SpanKind      string         `json:"span_kind"`
	Start         string         `json:"start"`
	End           string         `json:"end"`
	Status        string         `json:"status,omitempty"`
	StatusMessage string         `json:"status_message,omitempty"`
	Attributes    map[string]any `json:"attributes,omitempty"`
}

// newCaptureExporter opens the three capture files. The directory is created if
// needed; an existing capture is truncated, because two runs in one directory
// would otherwise produce one unreadable timeline.
func newCaptureExporter(dir string) (*captureExporter, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("otlp: create capture directory %s: %w", dir, err)
	}
	c := &captureExporter{dir: dir}
	open := func(name string) (*os.File, *bufio.Writer, error) {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			return nil, nil, fmt.Errorf("otlp: create %s: %w", name, err)
		}
		return f, bufio.NewWriterSize(f, 1<<16), nil
	}
	var err error
	if c.metricsFile, c.metricsW, err = open("metrics.jsonl"); err != nil {
		return nil, err
	}
	if c.logsFile, c.logsW, err = open("logs.jsonl"); err != nil {
		return nil, err
	}
	if c.spansFile, c.spansW, err = open("spans.jsonl"); err != nil {
		return nil, err
	}
	c.metricsEnc = json.NewEncoder(c.metricsW)
	c.logsEnc = json.NewEncoder(c.logsW)
	c.spansEnc = json.NewEncoder(c.spansW)
	return c, nil
}

func (c *captureExporter) describe() string { return "capture " + c.dir }

// metrics records one converted request.
func (c *captureExporter) metrics(_ context.Context, req *colmetricpb.ExportMetricsServiceRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rm := range req.ResourceMetrics {
		res := resourceMap(rm.GetResource())
		svc := stringAttr(res, "service.name")
		for _, sm := range rm.GetScopeMetrics() {
			scopeName := sm.GetScope().GetName()
			for _, m := range sm.GetMetrics() {
				for _, row := range c.metricRows(svc, scopeName, res, m) {
					if err := c.metricsEnc.Encode(row); err != nil {
						return err
					}
					c.counts.MetricPoints++
				}
			}
		}
	}
	return nil
}

func (c *captureExporter) logs(_ context.Context, req *collogspb.ExportLogsServiceRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rl := range req.ResourceLogs {
		res := resourceMap(rl.GetResource())
		svc := stringAttr(res, "service.name")
		for _, sl := range rl.GetScopeLogs() {
			scopeName := sl.GetScope().GetName()
			for _, rec := range sl.GetLogRecords() {
				row := captureLog{
					Kind:       "log",
					Service:    svc,
					Scope:      scopeName,
					Resource:   res,
					Time:       nanoTime(rec.GetTimeUnixNano()),
					Severity:   rec.GetSeverityText(),
					Body:       anyString(rec.GetBody()),
					Attributes: attrsMap(rec.GetAttributes()),
					TraceID:    hexBytes(rec.GetTraceId()),
					SpanID:     hexBytes(rec.GetSpanId()),
				}
				if err := c.logsEnc.Encode(row); err != nil {
					return err
				}
				c.counts.LogRecords++
			}
		}
	}
	return nil
}

func (c *captureExporter) traces(_ context.Context, req *coltracerb.ExportTraceServiceRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rs := range req.ResourceSpans {
		res := resourceMap(rs.GetResource())
		svc := stringAttr(res, "service.name")
		for _, ss := range rs.GetScopeSpans() {
			scopeName := ss.GetScope().GetName()
			for _, sp := range ss.GetSpans() {
				row := captureSpan{
					Kind:          "span",
					Service:       svc,
					Scope:         scopeName,
					Resource:      res,
					Name:          sp.GetName(),
					TraceID:       hexBytes(sp.GetTraceId()),
					SpanID:        hexBytes(sp.GetSpanId()),
					ParentSpanID:  hexBytes(sp.GetParentSpanId()),
					SpanKind:      spanKind(sp.GetKind()),
					Start:         nanoTime(sp.GetStartTimeUnixNano()),
					End:           nanoTime(sp.GetEndTimeUnixNano()),
					Status:        spanStatusName(sp.GetStatus()),
					StatusMessage: sp.GetStatus().GetMessage(),
					Attributes:    attrsMap(sp.GetAttributes()),
				}
				if err := c.spansEnc.Encode(row); err != nil {
					return err
				}
				c.counts.Spans++
			}
		}
	}
	return nil
}

// close flushes every file and writes the record counts next to the data. The
// counts are what a quick sanity check reads before any query runs.
func (c *captureExporter) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	var firstErr error
	flush := func(w *bufio.Writer, f *os.File) {
		if w == nil || f == nil {
			return
		}
		if err := w.Flush(); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	flush(c.metricsW, c.metricsFile)
	flush(c.logsW, c.logsFile)
	flush(c.spansW, c.spansFile)

	summary := struct {
		Format string        `json:"format"`
		Counts captureCounts `json:"counts"`
	}{Format: "shop-sim-capture-v1", Counts: c.counts}
	body, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(c.dir, "capture.json"), append(body, '\n'), 0o644); err != nil {
		return err
	}
	return firstErr
}

// metricRows expands one OTLP metric into one row per data point. A histogram
// keeps its buckets intact instead of being flattened into synthetic series, so
// the evaluator can answer "what was p95" without rebuilding the layout.
func (c *captureExporter) metricRows(service, scopeName string, res map[string]any, m *metricspb.Metric) []captureMetric {
	base := captureMetric{
		Kind: "metric", Service: service, Scope: scopeName,
		Name: m.GetName(), Unit: m.GetUnit(), Resource: res,
	}
	rows := []captureMetric{}
	switch data := m.GetData().(type) {
	case *metricspb.Metric_Sum:
		base.Type = "sum"
		base.Temporality = temporality(data.Sum.GetAggregationTemporality())
		for _, p := range data.Sum.GetDataPoints() {
			row := base
			row.Attributes = attrsMap(p.GetAttributes())
			row.Start = nanoTime(p.GetStartTimeUnixNano())
			row.Time = nanoTime(p.GetTimeUnixNano())
			row.Value = numberValue(p.GetAsDouble(), p.GetAsInt())
			rows = append(rows, row)
		}
	case *metricspb.Metric_Gauge:
		base.Type = "gauge"
		for _, p := range data.Gauge.GetDataPoints() {
			row := base
			row.Attributes = attrsMap(p.GetAttributes())
			row.Time = nanoTime(p.GetTimeUnixNano())
			row.Value = numberValue(p.GetAsDouble(), p.GetAsInt())
			rows = append(rows, row)
		}
	case *metricspb.Metric_Histogram:
		base.Type = "histogram"
		base.Temporality = temporality(data.Histogram.GetAggregationTemporality())
		for _, p := range data.Histogram.GetDataPoints() {
			row := base
			row.Attributes = attrsMap(p.GetAttributes())
			row.Start = nanoTime(p.GetStartTimeUnixNano())
			row.Time = nanoTime(p.GetTimeUnixNano())
			row.Histogram = &captureHistogram{
				Bounds: append([]float64(nil), p.GetExplicitBounds()...),
				Counts: append([]uint64(nil), p.GetBucketCounts()...),
				Count:  p.GetCount(),
				Sum:    p.GetSum(),
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func numberValue(asDouble float64, asInt int64) *float64 {
	v := asDouble
	if v == 0 && asInt != 0 {
		v = float64(asInt)
	}
	return &v
}

func temporality(t metricspb.AggregationTemporality) string {
	if t == metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA {
		return "delta"
	}
	return "cumulative"
}

func spanKind(k tracepb.Span_SpanKind) string {
	switch k {
	case tracepb.Span_SPAN_KIND_SERVER:
		return "server"
	case tracepb.Span_SPAN_KIND_CLIENT:
		return "client"
	case tracepb.Span_SPAN_KIND_PRODUCER:
		return "producer"
	case tracepb.Span_SPAN_KIND_CONSUMER:
		return "consumer"
	default:
		return "internal"
	}
}

func spanStatusName(s *tracepb.Status) string {
	switch s.GetCode() {
	case tracepb.Status_STATUS_CODE_ERROR:
		return "error"
	case tracepb.Status_STATUS_CODE_OK:
		return "ok"
	default:
		return "unset"
	}
}

func nanoTime(ns uint64) string {
	if ns == 0 {
		return ""
	}
	return time.Unix(0, int64(ns)).UTC().Format(time.RFC3339Nano)
}

func hexBytes(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&0x0f])
	}
	return string(out)
}

func resourceMap(r *resourcepb.Resource) map[string]any {
	return attrsMap(r.GetAttributes())
}

func attrsMap(attrs []*commonpb.KeyValue) map[string]any {
	if len(attrs) == 0 {
		return nil
	}
	out := make(map[string]any, len(attrs))
	for _, kv := range attrs {
		out[kv.GetKey()] = anyValueGo(kv.GetValue())
	}
	return out
}

func anyValueGo(v *commonpb.AnyValue) any {
	switch val := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return val.StringValue
	case *commonpb.AnyValue_BoolValue:
		return val.BoolValue
	case *commonpb.AnyValue_IntValue:
		return val.IntValue
	case *commonpb.AnyValue_DoubleValue:
		return val.DoubleValue
	case *commonpb.AnyValue_ArrayValue:
		out := make([]any, 0, len(val.ArrayValue.GetValues()))
		for _, item := range val.ArrayValue.GetValues() {
			out = append(out, anyValueGo(item))
		}
		return out
	default:
		return nil
	}
}

func anyString(v *commonpb.AnyValue) string {
	if s, ok := anyValueGo(v).(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return fmt.Sprint(anyValueGo(v))
}

func stringAttr(attrs map[string]any, key string) string {
	if v, ok := attrs[key].(string); ok {
		return v
	}
	return ""
}
