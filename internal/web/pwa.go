// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package web

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"

	embeddedweb "github.com/controlplaneio-fluxcd/flux-operator/web"
)

const (
	// pwaManifestFile is the build-time manifest template. The short name is
	// rendered from the Web UI configuration when the manifest is served.
	pwaManifestFile = "dist/manifest.webmanifest"

	// pwaCookieName carries the PWA state from the server to the SPA, which
	// reads it before adding the manifest link and registering the worker.
	pwaCookieName = "flux-pwa"

	pwaCookieEnabled  = "enabled"
	pwaCookieDisabled = "disabled"

	// The cookie must outlive a browser session so an installed PWA can still
	// decide to keep its worker after the browser process restarts.
	pwaCookieMaxAge = 365 * 24 * 60 * 60
)

// loadPWAManifest reads the embedded manifest template and renders it with the
// configured short name.
func loadPWAManifest(shortName string) ([]byte, error) {
	template, err := fs.ReadFile(embeddedweb.GetFS(), pwaManifestFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read PWA manifest template: %w", err)
	}
	return buildPWAManifest(template, shortName)
}

// buildPWAManifest overlays the configured short name on the manifest template.
func buildPWAManifest(template []byte, shortName string) ([]byte, error) {
	var manifest map[string]any
	if err := json.Unmarshal(template, &manifest); err != nil {
		return nil, fmt.Errorf("failed to parse PWA manifest template: %w", err)
	}
	if manifest == nil {
		return nil, fmt.Errorf("PWA manifest template is not a JSON object")
	}
	manifest["short_name"] = shortName
	data, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("failed to render PWA manifest: %w", err)
	}
	return data, nil
}

// setPWACookie tells the SPA whether the PWA feature is enabled. The cookie is
// readable by JavaScript on purpose, as the manifest link and service worker
// registration are decided on the client.
func setPWACookie(w http.ResponseWriter, enabled bool) {
	value := pwaCookieDisabled
	if enabled {
		value = pwaCookieEnabled
	}
	http.SetCookie(w, &http.Cookie{
		Name:     pwaCookieName,
		Path:     "/",
		Value:    value,
		MaxAge:   pwaCookieMaxAge,
		SameSite: http.SameSiteLaxMode,
	})
}

// pwaCookieMiddleware sets the PWA state cookie on HTML documents. API calls
// and asset requests do not need it.
func pwaCookieMiddleware(enabled bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
				setPWACookie(w, enabled)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// pwaServiceWorkerHandler serves the generated service worker only when the
// feature is enabled, returning 404 otherwise so an installed worker cannot be
// updated after the PWA is turned off.
func pwaServiceWorkerHandler(enabled bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !enabled {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
