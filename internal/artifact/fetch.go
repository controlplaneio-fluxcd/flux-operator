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
	client     *http.Client
	tlsSource  fluxspiffe.TLSSource
	kubeClient client.Client
	cache      mtlsClientCache
}

// NewFetcher creates a fetcher sharing connections across downloads.
func NewFetcher(httpClient *http.Client, tlsSource fluxspiffe.TLSSource, kubeClient client.Client) *Fetcher {
	return &Fetcher{client: httpClient, tlsSource: tlsSource, kubeClient: kubeClient}
}

// Fetch downloads an artifact, using SPIFFE mTLS when a source is configured
// and applied by the FluxInstance. The caller must close the body. The
// declared size is -1 when unknown.
func (f *Fetcher) Fetch(ctx context.Context, url string, maxSize int64) (io.ReadCloser, int64, error) {
	httpClient := f.client
	if f.tlsSource != nil {
		peers, err := internalspiffe.ArtifactServerPeers(ctx, f.kubeClient, f.tlsSource, nil)
		if err != nil {
			return nil, 0, fmt.Errorf("%w: %w", ErrConfigureMTLS, err)
		}
		if len(peers) > 0 {
			httpClient, err = f.cache.get(f.client, f.tlsSource, peers)
			if err != nil {
				return nil, 0, fmt.Errorf("%w: %w", ErrConfigureMTLS, err)
			}
			if rest, ok := strings.CutPrefix(url, "http://"); ok {
				url = "https://" + rest
			}
		}
	}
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
