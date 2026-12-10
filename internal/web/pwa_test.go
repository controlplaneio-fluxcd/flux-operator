// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/gomega"
)

func TestBuildPWAManifest(t *testing.T) {
	g := NewWithT(t)

	template := []byte(`{
		"name": "Flux Status",
		"short_name": "Flux Status",
		"display": "standalone"
	}`)

	manifest, err := buildPWAManifest(template, "Flux Ops")
	g.Expect(err).NotTo(HaveOccurred())

	var parsed map[string]any
	g.Expect(json.Unmarshal(manifest, &parsed)).To(Succeed())
	g.Expect(parsed["name"]).To(Equal("Flux Status"))
	g.Expect(parsed["short_name"]).To(Equal("Flux Ops"))
	g.Expect(parsed["display"]).To(Equal("standalone"))
}

func TestBuildPWAManifest_InvalidTemplate(t *testing.T) {
	g := NewWithT(t)

	_, err := buildPWAManifest([]byte("not json"), "Flux Ops")
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("failed to parse PWA manifest template"))

	_, err = buildPWAManifest([]byte("null"), "Flux Ops")
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("not a JSON object"))
}

func TestPWAManifestHandler(t *testing.T) {
	t.Run("serves the manifest when enabled", func(t *testing.T) {
		g := NewWithT(t)

		handler := &Handler{pwaManifest: []byte(`{"short_name":"Flux Ops"}`)}
		rec := httptest.NewRecorder()
		handler.PWAManifestHandler(rec, httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil))

		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Header().Get("Content-Type")).To(Equal("application/manifest+json"))
		g.Expect(rec.Body.String()).To(ContainSubstring("Flux Ops"))
	})

	t.Run("returns not found when disabled", func(t *testing.T) {
		g := NewWithT(t)

		handler := &Handler{}
		rec := httptest.NewRecorder()
		handler.PWAManifestHandler(rec, httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil))

		g.Expect(rec.Code).To(Equal(http.StatusNotFound))
	})
}

func TestPWACookieMiddleware(t *testing.T) {
	for _, tt := range []struct {
		name       string
		enabled    bool
		method     string
		accept     string
		wantCookie string
	}{
		{
			name:       "enabled on HTML documents",
			enabled:    true,
			method:     http.MethodGet,
			accept:     "text/html,application/xhtml+xml",
			wantCookie: pwaCookieEnabled,
		},
		{
			name:       "disabled on HTML documents",
			enabled:    false,
			method:     http.MethodGet,
			accept:     "text/html",
			wantCookie: pwaCookieDisabled,
		},
		{
			name:    "not set on API requests",
			enabled: true,
			method:  http.MethodGet,
			accept:  "application/json",
		},
		{
			name:    "not set on non-GET requests",
			enabled: true,
			method:  http.MethodPost,
			accept:  "text/html",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			handler := pwaCookieMiddleware(tt.enabled)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))

			req := httptest.NewRequest(tt.method, "/", nil)
			req.Header.Set("Accept", tt.accept)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			cookies := rec.Result().Cookies()
			if tt.wantCookie == "" {
				g.Expect(cookies).To(BeEmpty())
				return
			}
			g.Expect(cookies).To(HaveLen(1))
			g.Expect(cookies[0].Name).To(Equal(pwaCookieName))
			g.Expect(cookies[0].Value).To(Equal(tt.wantCookie))
			g.Expect(cookies[0].Path).To(Equal("/"))
			g.Expect(cookies[0].MaxAge).To(Equal(pwaCookieMaxAge))
		})
	}
}

func TestPWAServiceWorkerHandler(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("service worker"))
	})

	t.Run("serves the worker when enabled", func(t *testing.T) {
		g := NewWithT(t)

		rec := httptest.NewRecorder()
		pwaServiceWorkerHandler(true, next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sw.js", nil))

		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Body.String()).To(Equal("service worker"))
	})

	t.Run("returns not found when disabled", func(t *testing.T) {
		g := NewWithT(t)

		rec := httptest.NewRecorder()
		pwaServiceWorkerHandler(false, next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sw.js", nil))

		g.Expect(rec.Code).To(Equal(http.StatusNotFound))
	})
}
