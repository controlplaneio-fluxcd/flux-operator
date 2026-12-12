// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package artifact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	fluxspiffe "github.com/fluxcd/pkg/spiffe"
	"sigs.k8s.io/controller-runtime/pkg/client"

	internalspiffe "github.com/controlplaneio-fluxcd/flux-operator/internal/spiffe"
)

// MaxSize limits compressed artifact downloads to 50 MiB.
const MaxSize = 50 << 20

// ErrConfigureMTLS identifies failures preparing the artifact server TLS client.
var ErrConfigureMTLS = errors.New("failed to configure SPIFFE mTLS")

// ErrTooLarge indicates a declared content length above the download limit.
var ErrTooLarge = errors.New("artifact exceeds maximum download size")

// Fetcher selects the transport according to the applied FluxInstance settings.
type Fetcher struct {
	client *http.Client
	source fluxspiffe.TLSSource
	cache  mtlsClientCache
}

// NewFetcher creates a fetcher sharing connections across downloads.
func NewFetcher(httpClient *http.Client, source fluxspiffe.TLSSource) *Fetcher {
	return &Fetcher{client: httpClient, source: source}
}

// Fetch downloads an artifact, using SPIFFE mTLS when applied by the FluxInstance.
func (f *Fetcher) Fetch(ctx context.Context, c client.Client, url string, maxSize int64) (io.ReadCloser, int64, error) {
	peers, err := internalspiffe.ArtifactServerPeers(ctx, c, f.source, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", ErrConfigureMTLS, err)
	}
	httpClient := f.client
	if len(peers) > 0 {
		httpClient, err = f.cache.get(f.client, f.source, peers)
		if err != nil {
			return nil, 0, fmt.Errorf("%w: %w", ErrConfigureMTLS, err)
		}
		if rest, ok := strings.CutPrefix(url, "http://"); ok {
			url = "https://" + rest
		}
	}
	return Fetch(ctx, httpClient, url, maxSize)
}

// Fetch opens a bounded response body using the supplied client and URL as-is.
// The caller must close the body. The declared size is -1 when unknown.
func Fetch(ctx context.Context, httpClient *http.Client, url string, maxSize int64) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, 0, fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}
	if resp.ContentLength > maxSize {
		_ = resp.Body.Close()
		return nil, resp.ContentLength, fmt.Errorf("%w: %d bytes (limit %d)", ErrTooLarge, resp.ContentLength, maxSize)
	}
	return http.MaxBytesReader(nil, resp.Body, maxSize), resp.ContentLength, nil
}
