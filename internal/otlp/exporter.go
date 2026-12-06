package otlp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracerb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
)

// exporter ships one already-built request per signal. Both transports take the
// same protobuf messages, which is what lets the gRPC-to-HTTP fallback replay a
// batch verbatim instead of dropping it.
type exporter interface {
	metrics(ctx context.Context, req *colmetricpb.ExportMetricsServiceRequest) error
	logs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) error
	traces(ctx context.Context, req *coltracerb.ExportTraceServiceRequest) error
	describe() string
	close() error
}

// tlsConfig builds the client TLS configuration shared by both transports.
func tlsConfig(ep Endpoint, cfg Config) (*tls.Config, error) {
	out := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: cfg.InsecureSkipVerify,
	}
	if cfg.CAFile == "" {
		return out, nil
	}
	pem, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("otlp: read CA bundle for %s: %w", ep, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("otlp: %s contains no PEM certificates", cfg.CAFile)
	}
	out.RootCAs = pool
	return out, nil
}

// grpcExporter sends OTLP/gRPC, the transport every collector enables by
// default.
type grpcExporter struct {
	conn    *grpc.ClientConn
	m       colmetricpb.MetricsServiceClient
	l       collogspb.LogsServiceClient
	t       coltracerb.TraceServiceClient
	timeout time.Duration
}

func dialGRPC(ctx context.Context, ep Endpoint, cfg Config) (*grpcExporter, error) {
	if ep.Path != "" {
		return nil, fmt.Errorf(
			"otlp: %s carries a path, which gRPC cannot use; drop it or set --otlp-protocol http", ep)
	}

	dialTimeout := cfg.DialTimeout
	if dialTimeout == 0 {
		dialTimeout = 5 * time.Second
	}
	var creds grpc.DialOption
	if ep.TLS {
		tlsCfg, err := tlsConfig(ep, cfg)
		if err != nil {
			return nil, err
		}
		creds = grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg))
	} else {
		creds = grpc.WithTransportCredentials(insecure.NewCredentials())
	}

	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	// Probe the socket first: with grpc.WithBlock a refused connection, a bad
	// DNS name and a TLS mismatch all collapse into "context deadline
	// exceeded", which tells the operator nothing.
	if err := probe(dialCtx, ep, dialTimeout); err != nil {
		return nil, err
	}
	conn, err := grpc.DialContext(dialCtx, ep.Target(),
		creds,
		grpc.WithBlock(),
		// Surface the per-connection cause (handshake, proxy status, refused
		// dial) instead of a bare deadline.
		grpc.WithReturnConnectionError(),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallSendMsgSize(32<<20),
			grpc.MaxCallRecvMsgSize(8<<20),
		),
	)
	if err != nil {
		return nil, transportError(fmt.Errorf("otlp: dial %s after %s: %w", ep, dialTimeout, err), ep)
	}

	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 20 * time.Second
	}
	return &grpcExporter{
		conn:    conn,
		m:       colmetricpb.NewMetricsServiceClient(conn),
		l:       collogspb.NewLogsServiceClient(conn),
		t:       coltracerb.NewTraceServiceClient(conn),
		timeout: timeout,
	}, nil
}

func (g *grpcExporter) describe() string { return "otlp/gRPC" }

func (g *grpcExporter) close() error { return g.conn.Close() }

func (g *grpcExporter) metrics(ctx context.Context, req *colmetricpb.ExportMetricsServiceRequest) error {
	callCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	resp, err := g.m.Export(callCtx, req)
	if err != nil {
		return err
	}
	if ps := resp.GetPartialSuccess(); ps.GetRejectedDataPoints() > 0 {
		return partialSuccess("metrics", ps.GetRejectedDataPoints(), ps.GetErrorMessage())
	}
	return nil
}

func (g *grpcExporter) logs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) error {
	callCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	resp, err := g.l.Export(callCtx, req)
	if err != nil {
		return err
	}
	if ps := resp.GetPartialSuccess(); ps.GetRejectedLogRecords() > 0 {
		return partialSuccess("logs", ps.GetRejectedLogRecords(), ps.GetErrorMessage())
	}
	return nil
}

func (g *grpcExporter) traces(ctx context.Context, req *coltracerb.ExportTraceServiceRequest) error {
	callCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	resp, err := g.t.Export(callCtx, req)
	if err != nil {
		return err
	}
	if ps := resp.GetPartialSuccess(); ps.GetRejectedSpans() > 0 {
		return partialSuccess("traces", ps.GetRejectedSpans(), ps.GetErrorMessage())
	}
	return nil
}

// httpExporter sends OTLP/HTTP, which is what a collector behind an ingress or
// a TLS front end usually exposes.
type httpExporter struct {
	base    *url.URL
	client  *http.Client
	timeout time.Duration
}

func newHTTPExporter(ep Endpoint, cfg Config) (*httpExporter, error) {
	dialTimeout := cfg.DialTimeout
	if dialTimeout == 0 {
		dialTimeout = 5 * time.Second
	}
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
	if ep.TLS {
		tlsCfg, err := tlsConfig(ep, cfg)
		if err != nil {
			return nil, err
		}
		tr.TLSClientConfig = tlsCfg
	}

	scheme := "http"
	if ep.TLS {
		scheme = "https"
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 20 * time.Second
	}
	return &httpExporter{
		base:    &url.URL{Scheme: scheme, Host: ep.Target(), Path: ep.Path},
		client:  &http.Client{Transport: tr},
		timeout: timeout,
	}, nil
}

func (h *httpExporter) describe() string { return "otlp/HTTP" }

func (h *httpExporter) close() error {
	if tr, ok := h.client.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	return nil
}

func (h *httpExporter) metrics(ctx context.Context, req *colmetricpb.ExportMetricsServiceRequest) error {
	resp := &colmetricpb.ExportMetricsServiceResponse{}
	if err := h.post(ctx, "metrics", req, resp); err != nil {
		return err
	}
	if ps := resp.GetPartialSuccess(); ps.GetRejectedDataPoints() > 0 {
		return partialSuccess("metrics", ps.GetRejectedDataPoints(), ps.GetErrorMessage())
	}
	return nil
}

func (h *httpExporter) logs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) error {
	resp := &collogspb.ExportLogsServiceResponse{}
	if err := h.post(ctx, "logs", req, resp); err != nil {
		return err
	}
	if ps := resp.GetPartialSuccess(); ps.GetRejectedLogRecords() > 0 {
		return partialSuccess("logs", ps.GetRejectedLogRecords(), ps.GetErrorMessage())
	}
	return nil
}

func (h *httpExporter) traces(ctx context.Context, req *coltracerb.ExportTraceServiceRequest) error {
	resp := &coltracerb.ExportTraceServiceResponse{}
	if err := h.post(ctx, "traces", req, resp); err != nil {
		return err
	}
	if ps := resp.GetPartialSuccess(); ps.GetRejectedSpans() > 0 {
		return partialSuccess("traces", ps.GetRejectedSpans(), ps.GetErrorMessage())
	}
	return nil
}

// post sends one OTLP/HTTP request to <prefix>/v1/<signal> and decodes the
// response so that a partial success is not silently mistaken for a clean run.
func (h *httpExporter) post(ctx context.Context, signal string, msg, resp proto.Message) error {
	body, err := proto.Marshal(msg)
	if err != nil {
		return fmt.Errorf("otlp http %s: marshal: %w", signal, err)
	}

	u := *h.base
	u.Path = strings.TrimSuffix(h.base.Path, "/") + "/v1/" + signal

	callCtx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("otlp http %s: %w", signal, err)
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("User-Agent", "shop-sim")

	out, err := h.client.Do(req) //nolint:bodyclose // closed below
	if err != nil {
		return fmt.Errorf("otlp http %s: %w", signal, err)
	}
	defer out.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(out.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("otlp http %s: read response: %w", signal, err)
	}
	if out.StatusCode != http.StatusOK {
		return fmt.Errorf("otlp http %s: %s: %s", signal, out.Status, bodySnippet(payload))
	}
	// A 200 is enough for the data to have been accepted; a malformed body only
	// costs us the partial-success detail, so it is not an export failure.
	_ = proto.Unmarshal(payload, resp)
	return nil
}

func partialSuccess(signal string, rejected int64, message string) error {
	if message == "" {
		message = "the collector refused part of the batch"
	}
	return fmt.Errorf("otlp %s: collector rejected %d records: %s", signal, rejected, message)
}

func bodySnippet(payload []byte) string {
	s := strings.TrimSpace(string(payload))
	if s == "" {
		return "(empty body)"
	}
	if len(s) > 160 {
		return s[:160] + "..."
	}
	return s
}

// probe opens and closes a TCP connection so that DNS and routing failures are
// reported as themselves, before a handshake hides them behind a deadline or an
// export error.
func probe(ctx context.Context, ep Endpoint, timeout time.Duration) error {
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(probeCtx, "tcp", ep.Target())
	if err != nil {
		return fmt.Errorf("otlp: cannot reach %s: %w", ep, err)
	}
	return conn.Close()
}
