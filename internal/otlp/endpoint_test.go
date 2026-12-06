package otlp

import (
	"strings"
	"testing"
)

// TestParseEndpoint pins the forms an operator may type for --otlp. The
// security mode matters as much as the address: getting it wrong is what made
// "otelcol:443" answer with an HTTP error and "https://otelcol" hang.
func TestParseEndpoint(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		mode    TLSMode
		target  string
		path    string
		tls     bool
		wantErr string
	}{
		{name: "bare host and port", raw: "localhost:4317", target: "localhost:4317"},
		{name: "fqdn on 4317", raw: "otelcol.maus.local:4317", target: "otelcol.maus.local:4317"},
		{name: "port 443 means tls", raw: "otelcol.maus.local:443", target: "otelcol.maus.local:443", tls: true},
		{name: "bare host defaults to 4317", raw: "otelcol.maus.local", target: "otelcol.maus.local:4317"},
		{name: "https without port", raw: "https://otelcol.maus.local", target: "otelcol.maus.local:443", tls: true},
		{name: "https with port", raw: "https://otelcol.maus.local:8443", target: "otelcol.maus.local:8443", tls: true},
		{name: "grpcs scheme", raw: "grpcs://collector:4317", target: "collector:4317", tls: true},
		{name: "http scheme", raw: "http://collector:4317", target: "collector:4317"},
		{name: "http on 443 stays plaintext", raw: "http://collector:443", target: "collector:443"},
		{name: "grpc scheme", raw: "grpc://collector", target: "collector:4317"},
		{name: "trailing slash", raw: "https://collector/", target: "collector:443", tls: true},
		{name: "whitespace", raw: "  collector:4317  ", target: "collector:4317"},
		{name: "ipv6 without port", raw: "::1", target: "[::1]:4317"},
		{name: "ipv6 with port", raw: "[::1]:443", target: "[::1]:443", tls: true},
		{name: "ipv6 url", raw: "https://[::1]", target: "[::1]:443", tls: true},
		{name: "forced tls on 4317", raw: "collector:4317", mode: TLSOn, target: "collector:4317", tls: true},
		{name: "forced plaintext on 443", raw: "collector:443", mode: TLSOff, target: "collector:443"},
		{name: "flag beats scheme", raw: "https://collector:4317", mode: TLSOff, target: "collector:4317"},

		{name: "path prefix is kept", raw: "https://gateway/otel", target: "gateway:443", path: "/otel", tls: true},
		{name: "signal path is trimmed", raw: "https://collector/v1/traces", target: "collector:443", tls: true},
		{name: "signal path with port", raw: "otelcol.maus.local:4318/v1/metrics", target: "otelcol.maus.local:4318"},
		{name: "multi segment prefix", raw: "http://gateway/a/b/", target: "gateway:4317", path: "/a/b"},

		{name: "empty", raw: "", wantErr: "endpoint is required"},
		{name: "unknown scheme", raw: "postgres://collector:5432", wantErr: "unknown scheme"},
		{name: "query string", raw: "https://collector/otel?token=x", wantErr: "query"},
		{name: "no host", raw: "https://", wantErr: "no host"},
		{name: "too many colons", raw: "collector:4317:extra", wantErr: "cannot parse"},
		{name: "port zero", raw: "collector:0", wantErr: "invalid port"},
		{name: "port too large", raw: "collector:99999", wantErr: "invalid port"},
		{name: "port not a number", raw: "collector:grpc", wantErr: "invalid port"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep, err := ParseEndpoint(tc.raw, tc.mode)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("want error containing %q, got endpoint %s", tc.wantErr, ep)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := ep.Target(); got != tc.target {
				t.Fatalf("target = %q, want %q", got, tc.target)
			}
			if ep.Path != tc.path {
				t.Fatalf("path = %q, want %q", ep.Path, tc.path)
			}
			if ep.TLS != tc.tls {
				t.Fatalf("tls = %v, want %v", ep.TLS, tc.tls)
			}
			want := "(plaintext)"
			if tc.tls {
				want = "(TLS)"
			}
			if !strings.HasSuffix(ep.String(), want) {
				t.Fatalf("String() = %q, want it to end with %q", ep, want)
			}
			if tc.path != "" && !strings.Contains(ep.String(), tc.path) {
				t.Fatalf("String() = %q does not show the path %q", ep, tc.path)
			}
		})
	}
}

func TestParseProtocol(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Protocol
	}{
		{"", ProtocolAuto},
		{"auto", ProtocolAuto},
		{"grpc", ProtocolGRPC},
		{"OTLP/gRPC", ProtocolGRPC},
		{"http", ProtocolHTTP},
		{"otlp/http", ProtocolHTTP},
	} {
		got, err := ParseProtocol(tc.in)
		if err != nil {
			t.Fatalf("%q: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("%q = %v, want %v", tc.in, got, tc.want)
		}
	}
	if _, err := ParseProtocol("udp"); err == nil {
		t.Fatal("an unknown protocol must be rejected")
	}
}

// TestParseEndpointForUsesTransportPort checks that a port-less endpoint picks
// the port of the transport actually in use, and that an explicit port always
// wins.
func TestParseEndpointForUsesTransportPort(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		proto Protocol
		want  string
	}{
		{"collector", ProtocolGRPC, "collector:4317"},
		{"collector", ProtocolHTTP, "collector:4318"},
		{"collector:9000", ProtocolHTTP, "collector:9000"},
		{"https://collector", ProtocolHTTP, "collector:443"},
		{"https://collector", ProtocolGRPC, "collector:443"},
	} {
		ep, err := ParseEndpointFor(tc.raw, TLSAuto, tc.proto)
		if err != nil {
			t.Fatalf("%q: %v", tc.raw, err)
		}
		if got := ep.Target(); got != tc.want {
			t.Fatalf("%q as %v -> %q, want %q", tc.raw, tc.proto, got, tc.want)
		}
	}
}
