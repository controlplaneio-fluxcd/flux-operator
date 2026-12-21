// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package artifact

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fluxcd/pkg/spiffe"
	"github.com/spiffe/go-spiffe/v2/mtls"

	internalspiffe "github.com/controlplaneio-fluxcd/flux-operator/internal/spiffe"
)

// artifactIPResolver resolves artifact hostnames to IP addresses.
type artifactIPResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// artifactDialContextFunc establishes an artifact network connection.
type artifactDialContextFunc func(ctx context.Context, network, address string) (net.Conn, error)

// NewHTTPClient creates a client for Flux artifact servers with a guarded dialer and no redirects.
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: newDialContext(net.DefaultResolver, (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext),
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
		CheckRedirect: rejectArtifactRedirect,
	}
}

// rejectArtifactRedirect prevents an artifact URL from redirecting to another destination.
func rejectArtifactRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// WithTLS returns a copy of the artifact HTTP client that
// uses the given TLS configuration.
func WithTLS(base *http.Client, tlsConfig *tls.Config) *http.Client {
	httpClient := *base
	if transport, ok := base.Transport.(*http.Transport); ok {
		transport = transport.Clone()
		transport.TLSClientConfig = tlsConfig
		httpClient.Transport = transport
	}
	return &httpClient
}

// mtlsClientCache holds one SPIFFE mTLS client keyed by the
// authorized artifact server IDs, so downloads share connections.
// The zero value is ready to use.
type mtlsClientCache struct {
	mu     sync.Mutex
	key    string
	client *http.Client

	// buildClient overrides the client builder in tests.
	buildClient func(peers []string) (*http.Client, error)
}

// get returns the cached client for the peers, or builds a new one and
// closes the idle connections of the old one. SVID and bundle rotations
// need no rebuild, as they are read on every handshake. spiffe://self peers
// are bound to the local trust domain at build time, so a trust domain
// change rebuilds the client.
func (c *mtlsClientCache) get(base *http.Client, source mtls.Source, peers []string) (*http.Client, error) {
	sorted := slices.Clone(peers)
	slices.Sort(sorted)
	key := strings.Join(sorted, ",")

	if slices.ContainsFunc(sorted, internalspiffe.IsSelfTrustDomainPeer) {
		svid, err := source.GetX509SVID()
		if err != nil {
			return nil, fmt.Errorf("failed to get SPIFFE X.509-SVID: %w", err)
		}
		key = svid.ID.TrustDomain().String() + "|" + key
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.client != nil && c.key == key {
		return c.client, nil
	}

	build := c.buildClient
	if build == nil {
		build = func(peers []string) (*http.Client, error) {
			tlsConfig, err := spiffe.BuildTLSConfig(source, peers...)
			if err != nil {
				return nil, err
			}
			return WithTLS(base, tlsConfig), nil
		}
	}
	httpClient, err := build(sorted)
	if err != nil {
		return nil, err
	}

	if c.client != nil {
		c.client.CloseIdleConnections()
	}
	c.key = key
	c.client = httpClient
	return httpClient, nil
}

// newDialContext returns a dialer that requires a DNS hostname, resolves and
// validates every destination address, then connects to the validated IP to prevent
// DNS rebinding between checks.
func newDialContext(resolver artifactIPResolver, dialContext artifactDialContextFunc) artifactDialContextFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid artifact destination %q: %w", address, err)
		}
		if _, err := netip.ParseAddr(host); err == nil {
			return nil, fmt.Errorf("artifact destination %q must use a DNS hostname", host)
		}

		addrs, err := resolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve artifact destination %q: %w", host, err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("artifact destination %q resolved to no addresses", host)
		}

		for _, addr := range addrs {
			if isBlockedAddress(addr.IP) {
				return nil, fmt.Errorf("artifact destination %q resolves to blocked address %s", host, addr.IP)
			}
		}

		var dialErr error
		for _, addr := range addrs {
			conn, err := dialContext(ctx, network, net.JoinHostPort(addr.String(), port))
			if err == nil {
				return conn, nil
			}
			dialErr = err
		}

		return nil, fmt.Errorf("failed to connect to artifact destination %q: %w", host, dialErr)
	}
}

// ipv6InstanceMetadataAddress is the well-known IPv6 address of the cloud
// instance metadata service, which is unique-local rather than link-local.
var ipv6InstanceMetadataAddress = net.ParseIP("fd00:ec2::254")

// isBlockedAddress reports whether an address is loopback, link-local,
// or the instance metadata service address.
func isBlockedAddress(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.Equal(ipv6InstanceMetadataAddress)
}
