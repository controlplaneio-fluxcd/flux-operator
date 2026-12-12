// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/artifact"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/web/kubeclient"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/web/user"
)

// DownloadableKinds lists the Flux source kinds that have downloadable artifacts.
var DownloadableKinds = artifact.DownloadableKinds

// isDownloadableKind checks if the given kind supports artifact downloads.
func isDownloadableKind(kind string) bool {
	return slices.Contains(DownloadableKinds, kind)
}

// DownloadHandler handles GET /api/v1/artifact/download requests to download artifacts from Flux sources.
func (h *Handler) DownloadHandler(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Check if actions are enabled.
	if !h.conf.UserActionsEnabled() {
		http.Error(w, "User actions are disabled", http.StatusMethodNotAllowed)
		return
	}

	// Parse query parameters.
	kind := req.URL.Query().Get("kind")
	namespace := req.URL.Query().Get("namespace")
	name := req.URL.Query().Get("name")

	// Validate required fields.
	if kind == "" || namespace == "" || name == "" {
		http.Error(w, "Missing required query parameters: kind, namespace, name", http.StatusBadRequest)
		return
	}

	// Find the FluxKindInfo for validation.
	kindInfo, err := fluxcdv1.FindFluxKindInfo(kind)
	if err != nil {
		http.Error(w, fmt.Sprintf("Unknown resource kind: %s", kind), http.StatusBadRequest)
		return
	}

	// Check if the kind supports downloads.
	if !isDownloadableKind(kindInfo.Name) {
		http.Error(w, fmt.Sprintf("Resource kind %s does not support artifact downloads", kindInfo.Name), http.StatusBadRequest)
		return
	}

	// Get the preferred GVK for the kind.
	gvk, err := h.preferredFluxGVK(req.Context(), kindInfo.Name)
	if err != nil {
		log.FromContext(req.Context()).Error(err, "failed to get GVK for kind", "kind", kindInfo.Name)
		http.Error(w, fmt.Sprintf("Unable to get resource type for kind %s", kindInfo.Name), http.StatusInternalServerError)
		return
	}

	ctx := req.Context()

	// Check custom RBAC for download action.
	if allowed, err := h.kubeClient.CanActOnResource(ctx,
		fluxcdv1.UserActionDownload, gvk.Group, kindInfo.Plural, namespace, name); err != nil {
		log.FromContext(req.Context()).Error(err, "failed to check custom RBAC for download",
			"kind", kind, "name", name, "namespace", namespace)
		http.Error(w, "Unable to verify permissions", http.StatusInternalServerError)
		return
	} else if !allowed {
		perms := user.Permissions(req.Context())
		http.Error(w, fmt.Sprintf("Permission denied. User %s does not have access to download %s/%s/%s",
			perms.Username, kind, namespace, name), http.StatusForbidden)
		return
	}

	// Fetch the resource. Under fine-grained access this uses the Web UI
	// application's own privileges; the download custom verb was already
	// verified against the impersonated user above.
	kubeClient := h.kubeClient.GetClient(ctx, h.actionClientOptions()...)
	resource := &unstructured.Unstructured{}
	resource.SetGroupVersionKind(*gvk)
	resource.SetName(name)
	resource.SetNamespace(namespace)

	key := client.ObjectKey{Namespace: namespace, Name: name}
	if err := kubeClient.Get(ctx, key, resource); err != nil {
		if apierrors.IsForbidden(err) {
			// The download custom verb check above only proves the user holds the
			// "download" verb, not the native "get" verb, so this Get can still be
			// forbidden. writeActionForbiddenError attributes it correctly: under
			// fine-grained access it is an application RBAC problem (500), under
			// impersonation it is the user missing "get" (403).
			h.writeActionForbiddenError(ctx, w, err, fluxcdv1.UserActionDownload, namespace, name)
			return
		}
		log.FromContext(ctx).Error(err, "failed to fetch resource",
			"kind", kind, "name", name, "namespace", namespace)
		http.Error(w, fmt.Sprintf("Resource %s/%s not found", namespace, name), http.StatusNotFound)
		return
	}

	// Extract the artifact URL from status.artifact.url.
	artifactURL, found, err := unstructured.NestedString(resource.Object, "status", "artifact", "url")
	if err != nil || !found || artifactURL == "" {
		http.Error(w, fmt.Sprintf("Artifact not available for %s/%s", namespace, name), http.StatusNotFound)
		return
	}

	body, size, err := h.artifactFetcher.Fetch(ctx, h.kubeClient.GetClient(ctx, kubeclient.WithPrivileges()), artifactURL, artifact.MaxSize)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to download artifact", "kind", kind, "namespace", namespace, "name", name, "url", artifactURL)
		switch {
		case errors.Is(err, artifact.ErrConfigureMTLS):
			http.Error(w, "Failed to configure SPIFFE mTLS for artifact download", http.StatusBadGateway)
		case errors.Is(err, artifact.ErrTooLarge):
			http.Error(w, fmt.Sprintf("Artifact size %d bytes exceeds maximum allowed size of 50MB", size), http.StatusBadRequest)
		default:
			http.Error(w, "Failed to download artifact from source", http.StatusBadGateway)
		}
		return
	}
	defer body.Close()

	// Set response headers for cross-browser compatible downloads.
	filename := fmt.Sprintf("%s-%s-%s.tar.gz", kind, namespace, name)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))

	// Content-Length allows browser to show download progress.
	if size > 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
	}

	// Send audit event for the download action.
	h.sendAuditEvent(ctx, fluxcdv1.UserActionDownload, resource, nil)

	w.WriteHeader(http.StatusOK)

	// Use chunked writing with flush to keep connection alive through proxies.
	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 32*1024) // 32KB chunks
	for {
		n, err := body.Read(buf)
		if _, exceeded := errors.AsType[*http.MaxBytesError](err); exceeded {
			log.FromContext(ctx).Error(err, "artifact exceeded maximum size during streaming",
				"kind", kind, "name", name, "namespace", namespace, "maxSize", artifact.MaxSize)
			return
		}
		if n > 0 {
			if _, wErr := w.Write(buf[:n]); wErr != nil {
				return // Connection closed by client
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			if err != io.EOF {
				log.FromContext(ctx).Error(err, "failed to stream artifact to client",
					"kind", kind, "name", name, "namespace", namespace)
			}
			break
		}
	}
}
