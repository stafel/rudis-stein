package otlp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"

	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// selfSigned issues a certificate for the test collector and returns the PEM of
// the certificate itself, which plays the role of the lab CA bundle.
func selfSigned(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// startTLSCollector is startCollector with TLS, i.e. what an ingress or a
// collector behind a TLS proxy looks like on port 443.
func startTLSCollector(t *testing.T) (*recorder, string, string) {
	t.Helper()
	cert, caPEM := selfSigned(t)
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatalf("write ca: %v", err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(&cert)))
	rec := &recorder{}
	colmetricpb.RegisterMetricsServiceServer(srv, metricsSrv{rec: rec})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return rec, lis.Addr().String(), caFile
}

func oneMetric() []emit.Metric {
	return []emit.Metric{{
		Service: model.ServiceShopWeb, Name: "http.server.request.count",
		Unit: "{request}", Instrument: model.Counter,
		Time: time.Now().UTC(), Start: time.Now().UTC().Add(-15 * time.Second),
		Value: 1, Attrs: map[string]string{"http.route": "/"},
	}}
}

// TestTLSEndpointExport is the regression test for "otelcol.maus.local:443
// reports unexpected http status code": the endpoint must be dialled with TLS
// and verified against the supplied CA bundle.
func TestTLSEndpointExport(t *testing.T) {
	rec, addr, caFile := startTLSCollector(t)

	c, err := New(context.Background(), Config{
		Endpoint: "https://" + addr, CAFile: caFile, Scenario: "newsletter-leak",
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	if got := c.Describe(); !strings.Contains(got, "(TLS)") {
		t.Fatalf("Describe() = %q, want it to report TLS", got)
	}
	if err := c.Metrics(context.Background(), oneMetric()); err != nil {
		t.Fatalf("export: %v", err)
	}
	if len(rec.metrics) != 1 {
		t.Fatalf("collector received %d requests, want 1", len(rec.metrics))
	}
}

func TestTLSSkipVerifyAcceptsSelfSigned(t *testing.T) {
	_, addr, _ := startTLSCollector(t)

	c, err := New(context.Background(), Config{
		Endpoint: "https://" + addr, InsecureSkipVerify: true, DialTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	if err := c.Metrics(context.Background(), oneMetric()); err != nil {
		t.Fatalf("export: %v", err)
	}
}

// TestUntrustedCertificateMentionsCA makes sure the operator is told which flag
// fixes a private CA instead of being left with a bare handshake failure.
func TestUntrustedCertificateMentionsCA(t *testing.T) {
	_, addr, _ := startTLSCollector(t)

	_, err := New(context.Background(), Config{
		Endpoint: "https://" + addr, DialTimeout: 700 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected a certificate error")
	}
	if !strings.Contains(err.Error(), "--otlp-ca") {
		t.Fatalf("error %q does not suggest --otlp-ca", err)
	}
}

// TestPlaintextToTLSCollectorExplainsTLS is the reported first failure: a bare
// host:port aimed at a TLS front end. Dialling must fail, and the error must
// name the fix.
func TestPlaintextToTLSCollectorExplainsTLS(t *testing.T) {
	_, addr, _ := startTLSCollector(t)

	_, err := New(context.Background(), Config{Endpoint: addr, DialTimeout: time.Second})
	if err == nil {
		t.Fatal("expected a dial error")
	}
	if !strings.Contains(err.Error(), "https://") {
		t.Fatalf("error %q does not suggest https://", err)
	}
}

// TestBadEndpointFailsFast covers the reported second failure: a URL in the
// wrong place used to burn the whole dial timeout on an unresolvable name.
func TestBadEndpointFailsFast(t *testing.T) {
	start := time.Now()
	_, err := New(context.Background(), Config{Endpoint: "https://no-such-collector.invalid", DialTimeout: 5 * time.Second})
	if err == nil {
		t.Fatal("expected a dial error")
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("dial took %s, want a fast failure", elapsed)
	}
	if !strings.Contains(err.Error(), "cannot reach") {
		t.Fatalf("error %q does not report the unreachable host", err)
	}
}

var _ logspb.SeverityNumber = logspb.SeverityNumber_SEVERITY_NUMBER_INFO
