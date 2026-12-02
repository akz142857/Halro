package safetransport

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
)

type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

type Policy struct {
	RequireHTTPS bool
	AllowPrivate bool
	AllowedHosts []string
}

type Options struct {
	Policy                Policy
	Resolver              Resolver
	Dialer                Dialer
	ConnectTimeout        time.Duration
	ResponseHeaderTimeout time.Duration
	MaxIdleConns          int
	MaxIdleConnsPerHost   int
	MaxConnsPerHost       int
}

func NewClient(options Options) (*http.Client, error) {
	if options.Resolver == nil {
		options.Resolver = net.DefaultResolver
	}
	if options.Dialer == nil {
		options.Dialer = &net.Dialer{Timeout: options.ConnectTimeout, KeepAlive: 30 * time.Second}
	}
	if options.ConnectTimeout <= 0 {
		return nil, errors.New("connect timeout must be positive")
	}
	if options.ResponseHeaderTimeout <= 0 {
		return nil, errors.New("response header timeout must be positive")
	}
	allowedHosts := make([]string, 0, len(options.Policy.AllowedHosts))
	for _, host := range options.Policy.AllowedHosts {
		normalized := normalizeHost(host)
		if normalized == "" {
			return nil, errors.New("allowed host cannot be empty")
		}
		allowedHosts = append(allowedHosts, normalized)
	}
	slices.Sort(allowedHosts)
	allowedHosts = slices.Compact(allowedHosts)
	options.Policy.AllowedHosts = allowedHosts

	transport := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: options.ResponseHeaderTimeout,
		MaxIdleConns:          valueOrDefault(options.MaxIdleConns, 100),
		MaxIdleConnsPerHost:   valueOrDefault(options.MaxIdleConnsPerHost, 10),
		MaxConnsPerHost:       options.MaxConnsPerHost,
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    true,
	}
	transport.DialContext = withSetupTimeout(options.ConnectTimeout, pinnedDialContext(options.Policy, options.Resolver, options.Dialer))
	transport.DialTLSContext = pinnedDialTLSContext(options.Policy, options.Resolver, options.Dialer, options.ConnectTimeout)

	return &http.Client{
		Transport: &pinnedTransport{Transport: transport, policy: options.Policy},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

var noDeadline time.Time

func withSetupTimeout(timeout time.Duration, dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		setup, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return dial(setup, network, address)
	}
}

func pinnedDialTLSContext(policy Policy, resolver Resolver, dialer Dialer, timeout time.Duration) func(context.Context, string, string) (net.Conn, error) {
	dialPinned := pinnedDialContext(policy, resolver, dialer)
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		setup, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		conn, err := dialPinned(setup, network, address)
		if err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("split TLS outbound address: %w: %w", ErrRefusedBeforeSend, err)
		}
		if deadline, ok := setup.Deadline(); ok {
			if err := conn.SetDeadline(deadline); err != nil {
				_ = conn.Close()
				return nil, err
			}
		}
		providerTLS := tls.Client(conn, &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: strings.Trim(host, "[]"),
			NextProtos: []string{"h2", "http/1.1"},
		})
		// HandshakeContext closes the socket on cancellation and reports the
		// context error. A second closer can obscure that cause with net.ErrClosed.
		if err := providerTLS.HandshakeContext(setup); err != nil {
			_ = conn.Close()
			return nil, err
		}
		if err := providerTLS.SetDeadline(noDeadline); err != nil {
			_ = providerTLS.Close()
			return nil, err
		}
		return providerTLS, nil
	}
}

// pinnedTransport is the RoundTripper every provider and webhook call goes
// through. It embeds the real transport and adds nothing to the request path;
// what it adds is the policy, kept readable after construction.
//
// The policy is otherwise captured inside the dial closure, so nothing could ask
// a built client which hosts it may dial. That made a host the allowlist must
// contain — the Bedrock control plane, derived from the approved runtime host —
// unassertable except by opening a real outbound connection, which is not
// something a test may do. Anything a caller has to get right about the
// allowlist should be answerable without leaving the process.
type pinnedTransport struct {
	*http.Transport
	policy Policy
}

// PolicyOf reports the effective policy of a client built by NewClient, with the
// allowlist as NewClient normalized it. The copy is deep: the returned policy is
// for reading, and handing back the live slice would let a caller widen what a
// running client may dial.
func PolicyOf(client *http.Client) (Policy, bool) {
	if client == nil {
		return Policy{}, false
	}
	pinned, ok := client.Transport.(*pinnedTransport)
	if !ok {
		return Policy{}, false
	}
	policy := pinned.policy
	policy.AllowedHosts = slices.Clone(pinned.policy.AllowedHosts)
	return policy, true
}

func ValidateURL(raw string, policy Policy) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse endpoint: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("endpoint scheme must be http or https")
	}
	if policy.RequireHTTPS && parsed.Scheme != "https" {
		return nil, errors.New("endpoint must use https")
	}
	if parsed.User != nil {
		return nil, errors.New("endpoint userinfo is not allowed")
	}
	host := normalizeHost(parsed.Hostname())
	if host == "" {
		return nil, errors.New("endpoint host is required")
	}
	if strings.Contains(host, "%") {
		return nil, errors.New("IPv6 zone identifiers are not allowed")
	}
	if len(policy.AllowedHosts) > 0 && !hostAllowed(host, policy.AllowedHosts) {
		return nil, fmt.Errorf("endpoint host %q is not in the allowlist", host)
	}
	if address, err := netip.ParseAddr(host); err == nil {
		if err := validateAddress(address, policy.AllowPrivate); err != nil {
			return nil, err
		}
	}
	parsed.Host = net.JoinHostPort(host, effectivePort(parsed))
	return parsed, nil
}

func AudienceWithPolicy(raw, semantic string, policy Policy) (string, error) {
	parsed, err := ValidateURL(raw, policy)
	if err != nil {
		return "", err
	}
	audience := parsed.Scheme + "://" + parsed.Host
	if semantic != "" {
		audience += ":" + semantic
	}
	return audience, nil
}

// ErrRefusedBeforeSend marks a refusal this package made itself, while there was
// still no connection — the request cannot have reached the provider, and that
// is a fact rather than an inference.
//
// Callers classifying a provider failure need the distinction. A dial that fails
// against a real host arrives as *net.OpError and is recognised as unsent; a
// refusal made here arrives as a plain error and, without this marker, is
// treated as "the provider may already have served it". That is backwards: the
// case with total certainty was the one recorded as ambiguous, which settles the
// attempt at its full reservation and suppresses failover to a healthy
// deployment. Reachable in ordinary operation — a Provider base URL pointing
// inside the network while private endpoints are off refuses every request here.
var ErrRefusedBeforeSend = errors.New("refused before any bytes were sent")

func pinnedDialContext(policy Policy, resolver Resolver, dialer Dialer) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("split outbound address: %w: %w", ErrRefusedBeforeSend, err)
		}
		host = normalizeHost(host)
		if len(policy.AllowedHosts) > 0 && !hostAllowed(host, policy.AllowedHosts) {
			return nil, fmt.Errorf("outbound host %q is not in the allowlist: %w", host, ErrRefusedBeforeSend)
		}
		var addresses []netip.Addr
		if literal, err := netip.ParseAddr(host); err == nil {
			addresses = []netip.Addr{literal}
		} else {
			// Not marked: a resolver failure is the network's answer rather than
			// this package's refusal, and it already carries *net.DNSError,
			// which callers recognise on its own.
			addresses, err = resolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, fmt.Errorf("resolve outbound host: %w", err)
			}
		}
		if len(addresses) == 0 {
			return nil, fmt.Errorf("outbound host resolved to no addresses: %w", ErrRefusedBeforeSend)
		}
		for _, candidate := range addresses {
			if err := validateAddress(candidate, policy.AllowPrivate); err != nil {
				return nil, fmt.Errorf("outbound host %q: %w: %w", host, ErrRefusedBeforeSend, err)
			}
		}
		// Dial only validated addresses from this lookup, falling back across
		// healthy A/AAAA records when an earlier address fails to connect.
		var lastErr error
		for _, candidate := range addresses {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.Unmap().String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
			if ctx.Err() != nil {
				break
			}
		}
		return nil, lastErr
	}
}

// deniedPrefixes are ranges no upstream provider is reachable at, and that the
// address classes Go exposes do not cover. Three of them are reserved or
// special-purpose; the last three are tunnels that carry an arbitrary IPv4
// address inside an IPv6 one, which would otherwise walk straight past every
// check above (2002:7f00:1:: is 127.0.0.1 wearing a different hat).
var deniedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "this network"; IsUnspecified only covers 0.0.0.0 itself
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved, and the broadcast address
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64 well-known
	netip.MustParsePrefix("64:ff9b:1::/48"), // NAT64 local-use
	netip.MustParsePrefix("2002::/16"),      // 6to4
	netip.MustParsePrefix("2001::/32"),      // Teredo
}

// carrierGradeNAT hosts Alibaba Cloud's metadata service, so it is refused for
// the same reason 169.254.169.254 is. It is also a common Kubernetes pod range,
// which is a legitimate place for an internal provider to live, so it follows
// AllowPrivate rather than being refused outright — except for the metadata
// address itself, which is never a provider.
var (
	carrierGradeNAT   = netip.MustParsePrefix("100.64.0.0/10")
	alibabaMetadata   = netip.MustParseAddr("100.100.100.200")
	googleGCEMetadata = netip.MustParseAddr("169.254.169.254") // also link-local; named for the reader
	awsIPv6Metadata   = netip.MustParseAddr("fd00:ec2::254")   // AWS EC2 IPv6 IMDS; ULA so IsPrivate() alone would allow it when allowPrivate is true
)

func validateAddress(address netip.Addr, allowPrivate bool) error {
	address = address.Unmap()
	if !address.IsValid() {
		return errors.New("invalid outbound address")
	}
	if address.IsUnspecified() || address.IsLoopback() || address.IsMulticast() || address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() {
		return fmt.Errorf("address %s is not allowed", address)
	}
	if address == alibabaMetadata || address == googleGCEMetadata || address == awsIPv6Metadata {
		return fmt.Errorf("cloud metadata address %s is not allowed", address)
	}
	for _, prefix := range deniedPrefixes {
		if prefix.Contains(address) {
			return fmt.Errorf("reserved address %s is not allowed", address)
		}
	}
	if carrierGradeNAT.Contains(address) && !allowPrivate {
		return fmt.Errorf("carrier-grade NAT address %s is not allowed", address)
	}
	if address.IsPrivate() && !allowPrivate {
		return fmt.Errorf("private address %s is not allowed", address)
	}
	if !address.IsGlobalUnicast() {
		return fmt.Errorf("non-global address %s is not allowed", address)
	}
	return nil
}

func effectivePort(parsed *url.URL) string {
	if parsed.Port() != "" {
		return parsed.Port()
	}
	if parsed.Scheme == "https" {
		return "443"
	}
	return "80"
}

func hostAllowed(host string, allowed []string) bool {
	host = normalizeHost(host)
	for _, candidate := range allowed {
		if host == normalizeHost(candidate) {
			return true
		}
	}
	return false
}

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
}

func valueOrDefault(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}
