// Package emit defines the neutral telemetry records the simulator produces.
//
// The simulator never touches protobuf or the OTLP SDK: it produces these
// records with explicit timestamps, and a Sink decides what happens to them
// (ship them over OTLP, count them, drop them). That keeps determinism testable
// without a collector and keeps the engine free of transport concerns.
package emit

import (
	"context"
	"time"

	"github.com/rudisstein/shop-sim/internal/model"
)

// SpanKind mirrors the OTLP span kind enum.
type SpanKind int

const (
	KindInternal SpanKind = iota + 1
	KindServer
	KindClient
	KindProducer
	KindConsumer
)

// StatusCode mirrors the OTLP status enum.
type StatusCode int

const (
	StatusUnset StatusCode = iota
	StatusOK
	StatusError
)

// Attr is a single telemetry attribute. Val may be string, int64, float64 or
// bool; the sink converts it.
type Attr struct {
	Key string
	Val any
}

// Attrs builds an attribute list, skipping empty keys.
func Attrs(kv ...any) []Attr {
	if len(kv)%2 != 0 {
		panic("emit.Attrs: odd number of arguments")
	}
	out := make([]Attr, 0, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok || k == "" {
			continue
		}
		out = append(out, Attr{Key: k, Val: kv[i+1]})
	}
	return out
}

// Histogram is one explicit-bucket histogram data point.
type Histogram struct {
	// Bounds are the upper bucket boundaries, in the metric's unit.
	Bounds []float64
	// Counts has len(Bounds)+1 entries and is filled by Observe.
	Counts []uint64
	// Count and Sum are the totals over the observation window.
	Count uint64
	Sum   float64
}

// NewHistogram returns a histogram with the given boundaries.
func NewHistogram(bounds []float64) *Histogram {
	return &Histogram{Bounds: bounds, Counts: make([]uint64, len(bounds)+1)}
}

// Observe records one measurement.
func (h *Histogram) Observe(v float64) {
	if h == nil {
		return
	}
	i := 0
	for i < len(h.Bounds) && v > h.Bounds[i] {
		i++
	}
	h.Counts[i]++
	h.Count++
	h.Sum += v
}

// Merge adds another histogram of the same shape.
func (h *Histogram) Merge(other *Histogram) {
	if h == nil || other == nil {
		return
	}
	for i := range h.Counts {
		h.Counts[i] += other.Counts[i]
	}
	h.Count += other.Count
	h.Sum += other.Sum
}

// Metric is one data point. Sum and Gauge use Value; Histogram uses Histogram.
type Metric struct {
	Service    string
	Name       string
	Unit       string
	Instrument model.Instrument
	Time       time.Time
	// Start is the beginning of the measurement window. Cumulative sums keep a
	// fixed start time; deltas use the previous point.
	Start     time.Time
	Attrs     map[string]string
	Value     float64
	Histogram *Histogram
}

// Log is one log record. TraceID/SpanID are empty on the mail server, which is
// a deliberate correlation gap.
type Log struct {
	Service  string
	Time     time.Time
	Severity string
	Body     string
	Attrs    []Attr
	TraceID  []byte
	SpanID   []byte
}

// Span is one span.
type Span struct {
	Service      string
	Name         string
	TraceID      []byte
	SpanID       []byte
	ParentSpanID []byte
	Kind         SpanKind
	Start        time.Time
	End          time.Time
	Status       StatusCode
	StatusMsg    string
	Attrs        []Attr
}

// Sink receives the produced telemetry. Implementations must preserve the order
// they are given: backdating breaks if log lines or samples arrive shuffled.
type Sink interface {
	Metrics(ctx context.Context, batch []Metric) error
	Logs(ctx context.Context, batch []Log) error
	Spans(ctx context.Context, batch []Span) error
	Close(ctx context.Context) error
}

// NopSink discards everything, for --dry-run.
type NopSink struct{}

func (NopSink) Metrics(context.Context, []Metric) error { return nil }
func (NopSink) Logs(context.Context, []Log) error       { return nil }
func (NopSink) Spans(context.Context, []Span) error     { return nil }
func (NopSink) Close(context.Context) error             { return nil }
