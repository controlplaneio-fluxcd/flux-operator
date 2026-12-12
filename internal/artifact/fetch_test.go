// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package artifact

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
)

func TestFetchSizeAndStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			http.NotFound(w, r)
			return
		case "/chunked":
			w.(http.Flusher).Flush()
		}
		_, _ = io.WriteString(w, "12345")
	}))
	defer server.Close()
	g := NewWithT(t)
	fetcher := NewFetcher(server.Client(), nil, nil)
	body, size, err := fetcher.Fetch(t.Context(), server.URL, 4)
	g.Expect(err).To(MatchError(ContainSubstring(ErrTooLarge.Error())))
	g.Expect(body).To(BeNil())
	g.Expect(size).To(Equal(int64(5)))
	_, _, err = fetcher.Fetch(t.Context(), server.URL+"/missing", 5)
	g.Expect(err).To(MatchError(ContainSubstring("404")))
	for _, limit := range []int64{4, 5, 6} {
		body, size, err = fetcher.Fetch(t.Context(), server.URL+"/chunked", limit)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(size).To(Equal(int64(-1)))
		data, err := io.ReadAll(body)
		g.Expect(body.Close()).To(Succeed())
		if limit < 5 {
			g.Expect(err).To(HaveOccurred())
			g.Expect(data).To(HaveLen(4))
		} else {
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(data)).To(Equal("12345"))
		}
	}
}

func TestFetcherSelectsTransport(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "archive") })
	plain := httptest.NewServer(handler)
	defer plain.Close()
	secure := httptest.NewTLSServer(handler)
	defer secure.Close()
	for _, mode := range []string{"no instance", "disabled", "source nil ignores instance", "rewrite"} {
		t.Run(mode, func(t *testing.T) {
			g := NewWithT(t)
			scheme := runtime.NewScheme()
			g.Expect(fluxcdv1.AddToScheme(scheme)).To(Succeed())
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if mode != "no instance" {
				obj := &fluxcdv1.FluxInstance{ObjectMeta: metav1.ObjectMeta{Name: "flux", Namespace: "flux-system"}}
				obj.Status.SPIFFE = &fluxcdv1.SPIFFEStatus{MTLS: &fluxcdv1.MTLSStatus{Enabled: mode != "disabled", ComponentIDTemplate: "spiffe://cluster.local/sa/{component}"}}
				obj.Status.Components = []fluxcdv1.ComponentImage{{Name: fluxcdv1.FluxSourceController}}
				builder.WithObjects(obj)
			}
			f := NewFetcher(plain.Client(), nil, nil)
			kubeClient := builder.Build()
			url := plain.URL
			switch mode {
			case "no instance", "disabled":
				// A configured source without an mTLS instance falls back to plain HTTP.
				f.tlsSource = &testTLSSource{trustDomain: "cluster.local"}
				f.kubeClient = kubeClient
			case "rewrite":
				url = strings.Replace(secure.URL, "https://", "http://", 1)
				f.tlsSource = &testTLSSource{trustDomain: "cluster.local"}
				f.kubeClient = kubeClient
				f.cache.buildClient = func([]string) (*http.Client, error) { return secure.Client(), nil }
			}
			body, _, err := f.Fetch(t.Context(), url, 100)
			g.Expect(err).NotTo(HaveOccurred())
			defer body.Close()
			data, err := io.ReadAll(body)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(data)).To(Equal("archive"))
		})
	}
}
