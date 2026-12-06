package otlp

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// Ports a collector is normally reached on: 4317 is the OTLP/gRPC default, 4318
// the OTLP/HTTP one and 443 what an HTTPS front end or ingress uses.
const (
	DefaultGRPCPort = "4317"
	DefaultHTTPPort = "4318"
	DefaultTLSPort  = "443"
)

// TLSMode is the --otlp-tls override for the transport derived from the
// endpoint itself.
type TLSMode int

const (
	// TLSAuto derives the transport from the scheme, falling back to the port:
	// https://grpcs:// mean TLS and so does a bare endpoint on 443.
	TLSAuto TLSMode = iota
	// TLSOff forces plaintext.
	TLSOff
	// TLSOn forces TLS for a bare host:port that is not on 443.
	TLSOn
)

// Protocol is the OTLP transport a run uses.
type Protocol int

const (
	// ProtocolAuto dials gRPC and falls back to OTLP/HTTP when the endpoint
	// turns out to answer HTTP but not gRPC. Most collectors expose both, and
	// an ingress in front of one often exposes only OTLP/HTTP.
	ProtocolAuto Protocol = iota
	// ProtocolGRPC is gRPC only.
	ProtocolGRPC
	// ProtocolHTTP is OTLP/HTTP only.
	ProtocolHTTP
)

// ParseProtocol maps the --otlp-protocol flag onto a Protocol.
func ParseProtocol(value string) (Protocol, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "auto":
		return ProtocolAuto, nil
	case "grpc", "otlp/grpc":
		return ProtocolGRPC, nil
	case "http", "otlp/http":
		return ProtocolHTTP, nil
	}
	return 0, fmt.Errorf("otlp: --otlp-protocol must be auto, grpc or http, got %q", value)
}

// Endpoint is a normalised --otlp value: the address, the transport and the
// path prefix that OTLP/HTTP appends /v1/<signal> to.
type Endpoint struct {
	Host string
	Port string
	Path string
	TLS  bool

	// implicitPort records that the port came from the default rather than from
	// the user, so that a transport switch can pick its own default.
	implicitPort bool
}

// Target is the host:port that gRPC and HTTP clients dial (bracketed when the
// host is IPv6).
func (e Endpoint) Target() string { return net.JoinHostPort(e.Host, e.Port) }

// String renders the endpoint for humans, transport included, so that a run
// prints what it actually negotiated rather than an echo of the flag.
func (e Endpoint) String() string {
	s := e.Target() + e.Path
	if e.TLS {
		return s + " (TLS)"
	}
	return s + " (plaintext)"
}

// ParseEndpoint turns what a user types for --otlp into an address.
//
// Accepted: "host:port", "host" (port defaults to 4317), "http://host[:port]",
// "https://host[:port]" (port defaults to 443) and "grpc(s)://host[:port]". A
// scheme-less endpoint on port 443 is treated as TLS, because that is the
// registered HTTPS port and an endpoint there without TLS is far more likely to
// be a mistake than a deliberate plaintext listener.
//
// A path is kept as the prefix OTLP/HTTP posts to, so that a collector mounted
// behind an ingress path (https://gateway/otel) works. A full signal path
// ("/v1/traces") is trimmed rather than honoured, because the exporter appends
// one per signal.
func ParseEndpoint(raw string, mode TLSMode) (Endpoint, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return Endpoint{}, fmt.Errorf("otlp: endpoint is required (host:port, http://host:port or https://host:port)")
	}

	secure, schemeSeen, err := splitScheme(&value, raw)
	if err != nil {
		return Endpoint{}, err
	}

	path, err := splitPath(&value, raw)
	if err != nil {
		return Endpoint{}, err
	}

	host, port, err := splitHostPort(value, raw)
	if err != nil {
		return Endpoint{}, err
	}

	hadPort := port != ""
	switch {
	case port == "" && secure:
		port = DefaultTLSPort
	case port == "":
		port = DefaultGRPCPort
	default:
		if err := validatePort(port, raw); err != nil {
			return Endpoint{}, err
		}
	}

	switch mode {
	case TLSOn:
		secure = true
	case TLSOff:
		secure = false
	default:
		if !schemeSeen {
			secure = port == DefaultTLSPort
		}
	}

	return Endpoint{Host: host, Port: port, Path: path, TLS: secure, implicitPort: !hadPort}, nil
}

// ParseEndpointFor normalises the endpoint for one transport, preferring the
// transport's registered port when the value carries none: OTLP/HTTP listens on
// 4318, gRPC on 4317.
func ParseEndpointFor(raw string, mode TLSMode, protocol Protocol) (Endpoint, error) {
	ep, err := ParseEndpoint(raw, mode)
	if err != nil {
		return ep, err
	}
	if protocol == ProtocolHTTP && ep.implicitPort && !ep.TLS {
		ep.Port = DefaultHTTPPort
	}
	return ep, nil
}

// splitScheme strips a known scheme from value and reports whether it asks for
// TLS.
func splitScheme(value *string, raw string) (secure, seen bool, err error) {
	s := *value
	i := strings.Index(s, "://")
	if i < 0 {
		return false, false, nil
	}

	scheme := strings.ToLower(s[:i])
	switch scheme {
	case "https", "grpcs":
		secure = true
	case "http", "grpc":
		secure = false
	default:
		return false, false, fmt.Errorf(
			"otlp: unknown scheme %q in %q: use host:port, http://host:port or https://host:port", scheme, raw)
	}

	*value = s[i+3:]
	return secure, true, nil
}

// splitPath separates an OTLP/HTTP path prefix from the address and drops a
// signal suffix the exporter adds itself.
func splitPath(value *string, raw string) (string, error) {
	s := *value
	i := strings.IndexAny(s, "/?#")
	if i < 0 {
		return "", nil
	}
	path := s[i:]
	*value = s[:i]

	if j := strings.IndexAny(path, "?#"); j >= 0 {
		if strings.Trim(path[j:], "?#") != "" {
			return "", fmt.Errorf("otlp: %q carries a query or fragment, which the OTLP exporters do not use", raw)
		}
		path = path[:j]
	}

	path = strings.TrimSuffix(path, "/")
	for _, signal := range []string{"/v1/metrics", "/v1/logs", "/v1/traces"} {
		if strings.HasSuffix(path, signal) {
			path = strings.TrimSuffix(path, signal)
			break
		}
	}
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return path, nil
}

// splitHostPort splits host and port, tolerating the port-less and IPv6 forms
// that net.SplitHostPort rejects.
func splitHostPort(value, raw string) (string, string, error) {
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		host = strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")
		if strings.Contains(value, ":") && net.ParseIP(host) == nil {
			return "", "", fmt.Errorf(
				"otlp: cannot parse %q as host or host:port; use host:port, [ipv6]:port or a URL with a scheme", raw)
		}
		port = ""
	}
	if host == "" {
		return "", "", fmt.Errorf("otlp: %q has no host", raw)
	}
	return host, port, nil
}

func validatePort(port, raw string) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("otlp: %q has an invalid port %q", raw, port)
	}
	return nil
}
