// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package web

import (
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	. "github.com/onsi/gomega"
)

func TestWebManifestMIMEType(t *testing.T) {
	g := NewWithT(t)

	g.Expect(mime.TypeByExtension(".webmanifest")).To(Equal("application/manifest+json"))
}

func TestFileSystemServesPWAAndFallsBackToIndex(t *testing.T) {
	fsys := fstest.MapFS{
		"dist/index.html":           &fstest.MapFile{Data: []byte("<!doctype html><html>app</html>")},
		"dist/manifest.webmanifest": &fstest.MapFile{Data: []byte(`{"name":"Flux Status"}`)},
		"dist/sw.js":                &fstest.MapFile{Data: []byte("self.addEventListener('fetch', () => {})")},
		"dist/offline.html":         &fstest.MapFile{Data: []byte("<!doctype html><html>offline</html>")},
	}

	handler := http.FileServer(http.FS(NewFileSystem(fsys)))

	t.Run("manifest uses the web app manifest media type", func(t *testing.T) {
		g := NewWithT(t)

		rec := serveRequest(handler, "/manifest.webmanifest")
		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Header().Get("Content-Type")).To(Equal("application/manifest+json"))
		g.Expect(rec.Body.String()).To(ContainSubstring("Flux Status"))
	})

	t.Run("service worker is served as JavaScript", func(t *testing.T) {
		g := NewWithT(t)

		rec := serveRequest(handler, "/sw.js")
		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Header().Get("Content-Type")).To(Equal("text/javascript; charset=utf-8"))
		g.Expect(rec.Body.String()).To(ContainSubstring("addEventListener"))
	})

	t.Run("unknown SPA routes fall back to index.html", func(t *testing.T) {
		g := NewWithT(t)

		rec := serveRequest(handler, "/resource/kustomization/flux-system/apps")
		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Body.String()).To(ContainSubstring("app"))
	})

	t.Run("offline fallback page is served", func(t *testing.T) {
		g := NewWithT(t)

		rec := serveRequest(handler, "/offline.html")
		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Body.String()).To(ContainSubstring("offline"))
	})
}

func TestFileSystemOpen(t *testing.T) {
	g := NewWithT(t)

	fsys := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("index")},
		"dist/sw.js":      &fstest.MapFile{Data: []byte("worker")},
	}

	f, err := NewFileSystem(fsys).Open("/sw.js")
	g.Expect(err).NotTo(HaveOccurred())
	defer f.Close()

	content, err := io.ReadAll(f)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(string(content)).To(Equal("worker"))

	f, err = NewFileSystem(fsys).Open("/missing")
	g.Expect(err).NotTo(HaveOccurred())
	defer f.Close()

	content, err = io.ReadAll(f)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(string(content)).To(Equal("index"))
}

func serveRequest(handler http.Handler, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}
