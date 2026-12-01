// Command otlpsink is a tiny OTLP/gRPC receiver that prints what it gets.
//
// It exists so the simulator can be verified without a cluster:
//
//	go run ./tools/otlpsink -addr :4317
//	go run ./cmd/shop-sim load --otlp localhost:4317 --window 45m
//
// Every ten seconds it reports how many resources, metric points, log records
// and spans arrived, plus the oldest and newest timestamp seen — which is the
// quickest way to confirm that backdated data is inside the window you expect.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracerb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
)

type stats struct {
	mu sync.Mutex

	requests int
	points   int
	logs     int
	spans    int

	oldest time.Time
	newest time.Time

	services map[string]int
}

func (s *stats) observe(ts time.Time, service string) {
	if s.oldest.IsZero() || ts.Before(s.oldest) {
		s.oldest = ts
	}
	if ts.After(s.newest) {
		s.newest = ts
	}
	if service != "" {
		s.services[service]++
	}
}

type metricsServer struct {
	colmetricpb.UnimplementedMetricsServiceServer
	st *stats
}

func (m metricsServer) Export(_ context.Context, req *colmetricpb.ExportMetricsServiceRequest) (*colmetricpb.ExportMetricsServiceResponse, error) {
	m.st.mu.Lock()
	defer m.st.mu.Unlock()
	m.st.requests++
	seen := map[string]bool{}
	for _, rm := range req.ResourceMetrics {
		svc := resourceAttr(rm.Resource, "service.name")
		for _, sm := range rm.ScopeMetrics {
			for _, metric := range sm.Metrics {
				n := metricPoints(metric)
				m.st.points += n
				if !seen[svc] {
					m.st.services[svc]++
					seen[svc] = true
				}
			}
		}
		if len(rm.ScopeMetrics) > 0 && len(rm.ScopeMetrics[0].Metrics) > 0 {
			m.st.observe(timestampOf(rm.ScopeMetrics[0].Metrics[0]), svc)
		}
	}
	return &colmetricpb.ExportMetricsServiceResponse{}, nil
}

type logsServer struct {
	collogspb.UnimplementedLogsServiceServer
	st *stats
}

func (l logsServer) Export(_ context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	l.st.mu.Lock()
	defer l.st.mu.Unlock()
	l.st.requests++
	for _, rl := range req.ResourceLogs {
		svc := resourceAttr(rl.Resource, "service.name")
		for _, sl := range rl.ScopeLogs {
			l.st.logs += len(sl.LogRecords)
			for _, rec := range sl.LogRecords {
				l.st.observe(time.Unix(0, int64(rec.TimeUnixNano)), svc)
			}
		}
	}
	return &collogspb.ExportLogsServiceResponse{}, nil
}

type tracesServer struct {
	coltracerb.UnimplementedTraceServiceServer
	st *stats
}

func (t tracesServer) Export(_ context.Context, req *coltracerb.ExportTraceServiceRequest) (*coltracerb.ExportTraceServiceResponse, error) {
	t.st.mu.Lock()
	defer t.st.mu.Unlock()
	t.st.requests++
	for _, rs := range req.ResourceSpans {
		svc := resourceAttr(rs.Resource, "service.name")
		for _, ss := range rs.ScopeSpans {
			t.st.spans += len(ss.Spans)
			for _, sp := range ss.Spans {
				t.st.observe(time.Unix(0, int64(sp.StartTimeUnixNano)), svc)
			}
		}
	}
	return &coltracerb.ExportTraceServiceResponse{}, nil
}

func main() {
	addr := flag.String("addr", ":4317", "listen address for OTLP/gRPC")
	every := flag.Duration("every", 10*time.Second, "how often to print a summary")
	verbose := flag.Bool("v", false, "print every request")
	flag.Parse()

	st := &stats{services: map[string]int{}}
	srv := grpc.NewServer()
	colmetricpb.RegisterMetricsServiceServer(srv, metricsServer{st: st})
	collogspb.RegisterLogsServiceServer(srv, logsServer{st: st})
	coltracerb.RegisterTraceServiceServer(srv, tracesServer{st: st})

	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("otlpsink listening on %s", *addr)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		if err := srv.Serve(lis); err != nil {
			log.Printf("serve: %v", err)
		}
	}()

	ticker := time.NewTicker(*every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			printSummary(st, *verbose)
			srv.Stop()
			return
		case <-ticker.C:
			printSummary(st, *verbose)
		}
	}
}

func printSummary(st *stats, verbose bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.requests == 0 {
		return
	}
	msg := fmt.Sprintf("%d requests: %d metric points, %d logs, %d spans, window %s .. %s",
		st.requests, st.points, st.logs, st.spans,
		st.oldest.UTC().Format("15:04:05"), st.newest.UTC().Format("15:04:05"))
	if d := st.newest.Sub(st.oldest); d > 0 {
		msg += fmt.Sprintf(" (%s)", d.Round(time.Second))
	}
	if verbose {
		msg += fmt.Sprintf(" services=%v", st.services)
	}
	log.Print(msg)
}

// resourceAttr reads one resource attribute, typically service.name.
func resourceAttr(res *resourcepb.Resource, key string) string {
	for _, kv := range res.GetAttributes() {
		if kv.GetKey() == key {
			return kv.GetValue().GetStringValue()
		}
	}
	return ""
}

func metricPoints(m *metricspb.Metric) int {
	switch data := m.Data.(type) {
	case *metricspb.Metric_Sum:
		return len(data.Sum.DataPoints)
	case *metricspb.Metric_Gauge:
		return len(data.Gauge.DataPoints)
	case *metricspb.Metric_Histogram:
		return len(data.Histogram.DataPoints)
	default:
		return 0
	}
}

func timestampOf(m *metricspb.Metric) time.Time {
	switch data := m.Data.(type) {
	case *metricspb.Metric_Sum:
		if len(data.Sum.DataPoints) > 0 {
			return time.Unix(0, int64(data.Sum.DataPoints[0].TimeUnixNano))
		}
	case *metricspb.Metric_Gauge:
		if len(data.Gauge.DataPoints) > 0 {
			return time.Unix(0, int64(data.Gauge.DataPoints[0].TimeUnixNano))
		}
	case *metricspb.Metric_Histogram:
		if len(data.Histogram.DataPoints) > 0 {
			return time.Unix(0, int64(data.Histogram.DataPoints[0].TimeUnixNano))
		}
	}
	return time.Time{}
}
