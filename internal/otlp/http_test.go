package otlp

import (
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracerb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// otlpHTTPStub is an OTLP/HTTP receiver: it accepts the OTLP paths, records the
// decoded requests and answers with a protobuf response. Requests to anything
// else get a 404, which is what a gRPC client sees on such an endpoint.
//
// It is also made h2c-capable so that the gRPC attempt of an auto run reaches
// the handler instead of failing at the protocol layer.
type otlpHTTPStub struct {
	mu       sync.Mutex
	metrics  []*colmetricpb.ExportMetricsServiceRequest
	logs     []*collogspb.ExportLogsServiceRequest
	traces   []*coltracerb.ExportTraceServiceRequest
	prefix   string
	status   int
	partial  int64
	requests int
}

func (s *otlpHTTPStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests++
	status, partial := s.status, s.partial
	s.mu.Unlock()

	body, _ := io.ReadAll(r.Body)
	path := strings.TrimPrefix(r.URL.Path, s.prefix)

	if status != 0 && status != http.StatusOK {
		http.Error(w, "boom", status)
		return
	}

	w.Header().Set("Content-Type", "application/x-protobuf")
	switch path {
	case "/v1/metrics":
		req := &colmetricpb.ExportMetricsServiceRequest{}
		_ = proto.Unmarshal(body, req)
		s.mu.Lock()
		s.metrics = append(s.metrics, req)
		s.mu.Unlock()
		resp := &colmetricpb.ExportMetricsServiceResponse{}
		if partial > 0 {
			resp.PartialSuccess = &colmetricpb.ExportMetricsPartialSuccess{RejectedDataPoints: partial, ErrorMessage: "queue full"}
		}
		out, _ := proto.Marshal(resp)
		_, _ = w.Write(out)
	case "/v1/logs":
		req := &collogspb.ExportLogsServiceRequest{}
		_ = proto.Unmarshal(body, req)
		s.mu.Lock()
		s.logs = append(s.logs, req)
		s.mu.Unlock()
		out, _ := proto.Marshal(&collogspb.ExportLogsServiceResponse{})
		_, _ = w.Write(out)
	case "/v1/traces":
		req := &coltracerb.ExportTraceServiceRequest{}
		_ = proto.Unmarshal(body, req)
		s.mu.Lock()
		s.traces = append(s.traces, req)
		s.mu.Unlock()
		out, _ := proto.Marshal(&coltracerb.ExportTraceServiceResponse{})
		_, _ = w.Write(out)
	default:
		http.Error(w, "not an OTLP/gRPC endpoint", http.StatusNotFound)
	}
}

// startOTLPHTTP serves the stub over plaintext HTTP/1.1, HTTP/2 cleartext and
// (optionally) TLS, like a collector behind an ingress.
func startOTLPHTTP(t *testing.T, stub *otlpHTTPStub) (addr string, tlsAddr string, caFile string) {
	t.Helper()
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: stub, Protocols: protocols}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { _ = srv.Close() })

	tlsSrv := httptest.NewUnstartedServer(stub)
	tlsSrv.EnableHTTP2 = true
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw})
	caFile = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
		t.Fatalf("write ca: %v", err)
	}
	_ = x509.NewCertPool()
	return lis.Addr().String(), tlsSrv.Listener.Addr().String(), caFile
}

func oneLog() []emit.Log {
	return []emit.Log{{
		Service: model.ServiceMail01, Time: time.Now().UTC(), Severity: "WARN",
		Body: "smtp[4F2A1B]: status=deferred",
	}}
}

// TestAutoFallsBackToOTLPHTTP is the regression test for the reported symptom.
// The collector at otelcol.maus.local:443 serves OTLP/HTTP only: the gRPC
// attempt comes back as "unexpected HTTP status code", and the run must replay
// the batch over OTLP/HTTP instead of dropping it.
func TestAutoFallsBackToOTLPHTTP(t *testing.T) {
	stub := &otlpHTTPStub{}
	addr, _, _ := startOTLPHTTP(t, stub)

	var notices []string
	var mu sync.Mutex
	c, err := New(t.Context(), Config{
		Endpoint: addr,
		Notify: func(msg string) {
			mu.Lock()
			defer mu.Unlock()
			notices = append(notices, msg)
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(t.Context()) })

	if err := c.Metrics(t.Context(), oneMetric()); err != nil {
		t.Fatalf("metrics: %v", err)
	}
	if err := c.Logs(t.Context(), oneLog()); err != nil {
		t.Fatalf("logs: %v", err)
	}

	stub.mu.Lock()
	gotMetrics, gotLogs := len(stub.metrics), len(stub.logs)
	stub.mu.Unlock()
	if gotMetrics != 1 || gotLogs != 1 {
		t.Fatalf("collector received %d metric and %d log requests, want 1 each", gotMetrics, gotLogs)
	}
	if c.SentMetrics.Load() != 1 || c.Failed.Load() != 0 {
		t.Fatalf("sent %d metrics, failed %d", c.SentMetrics.Load(), c.Failed.Load())
	}
	if !strings.Contains(c.Describe(), "otlp/HTTP") {
		t.Fatalf("Describe() = %q, want it to report OTLP/HTTP", c.Describe())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(notices) != 1 || !strings.Contains(notices[0], "switching to OTLP/HTTP") {
		t.Fatalf("notices = %v, want one transport switch", notices)
	}
}

// TestHTTPProtocolNeverDialsGRPC keeps an explicit --otlp-protocol http run
// from paying for a gRPC handshake it cannot use.
func TestHTTPProtocolNeverDialsGRPC(t *testing.T) {
	stub := &otlpHTTPStub{}
	addr, _, _ := startOTLPHTTP(t, stub)

	c, err := New(t.Context(), Config{Endpoint: addr, Protocol: ProtocolHTTP})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(t.Context()) })
	if err := c.Spans(t.Context(), []emit.Span{{
		Service: model.ServiceShopWeb, Name: "GET /", TraceID: []byte("0123456789abcdef"),
		SpanID: []byte("01234567"), Start: time.Now().UTC(), End: time.Now().UTC(),
	}}); err != nil {
		t.Fatalf("spans: %v", err)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.traces) != 1 {
		t.Fatalf("collector received %d trace requests, want 1", len(stub.traces))
	}
	if got := stub.traces[0].ResourceSpans[0].ScopeSpans[0].Spans[0]; got.GetName() != "GET /" {
		t.Fatalf("span name = %q", got.GetName())
	}
}

// TestHTTPOverTLSWithCA covers the actual deployment described in the report: a
// TLS front end that only exposes OTLP/HTTP, with a private CA.
func TestHTTPOverTLSWithCA(t *testing.T) {
	stub := &otlpHTTPStub{}
	_, tlsAddr, caFile := startOTLPHTTP(t, stub)

	c, err := New(t.Context(), Config{Endpoint: "https://" + tlsAddr, CAFile: caFile})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(t.Context()) })
	if err := c.Metrics(t.Context(), oneMetric()); err != nil {
		t.Fatalf("metrics: %v", err)
	}
	if !strings.Contains(c.Describe(), "(TLS)") || !strings.Contains(c.Describe(), "otlp/HTTP") {
		t.Fatalf("Describe() = %q", c.Describe())
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.metrics) != 1 {
		t.Fatalf("collector received %d metric requests, want 1", len(stub.metrics))
	}
}

// TestHTTPPathPrefix covers a collector mounted behind an ingress path.
func TestHTTPPathPrefix(t *testing.T) {
	stub := &otlpHTTPStub{prefix: "/otel"}
	addr, _, _ := startOTLPHTTP(t, stub)

	c, err := New(t.Context(), Config{Endpoint: "http://" + addr + "/otel"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(t.Context()) })
	if err := c.Logs(t.Context(), oneLog()); err != nil {
		t.Fatalf("logs: %v", err)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.logs) != 1 {
		t.Fatalf("collector received %d log requests, want 1", len(stub.logs))
	}
}

// TestHTTPFailuresAreReported keeps a refusing collector from looking like a
// successful run: a bad status and a partial success both surface as errors.
func TestHTTPFailuresAreReported(t *testing.T) {
	t.Run("status", func(t *testing.T) {
		stub := &otlpHTTPStub{status: http.StatusServiceUnavailable}
		addr, _, _ := startOTLPHTTP(t, stub)
		c, err := New(t.Context(), Config{Endpoint: addr, Protocol: ProtocolHTTP})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close(t.Context()) })
		err = c.Metrics(t.Context(), oneMetric())
		if err == nil || !strings.Contains(err.Error(), "503") {
			t.Fatalf("error = %v, want the status code", err)
		}
	})

	t.Run("partial success", func(t *testing.T) {
		stub := &otlpHTTPStub{partial: 7}
		addr, _, _ := startOTLPHTTP(t, stub)
		c, err := New(t.Context(), Config{Endpoint: addr, Protocol: ProtocolHTTP})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close(t.Context()) })
		err = c.Metrics(t.Context(), oneMetric())
		if err == nil || !strings.Contains(err.Error(), "rejected 7") {
			t.Fatalf("error = %v, want the partial success", err)
		}
		if c.Failed.Load() != 1 {
			t.Fatalf("failed batches = %d, want 1", c.Failed.Load())
		}
	})
}

// TestExplicitGRPCTellsTheFix: with --otlp-protocol grpc the fallback is off,
// so the error has to name the flag.
func TestExplicitGRPCTellsTheFix(t *testing.T) {
	stub := &otlpHTTPStub{}
	addr, _, _ := startOTLPHTTP(t, stub)

	c, err := New(t.Context(), Config{Endpoint: addr, Protocol: ProtocolGRPC})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(t.Context()) })
	err = c.Metrics(t.Context(), oneMetric())
	if err == nil {
		t.Fatal("expected an export error")
	}
	if !strings.Contains(err.Error(), "unexpected HTTP status code") ||
		!strings.Contains(err.Error(), "--otlp-protocol http") {
		t.Fatalf("error = %v, want the transport message and the fix", err)
	}
}
