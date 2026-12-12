// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package k8s

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/artifact"
)

// ArtifactContext identifies a fetched revision and the optional consumer that selected it.
type ArtifactContext struct {
	Consumer *ArtifactConsumer `yaml:"consumer,omitempty"`
	Source   ArtifactSource    `yaml:"source"`
	Artifact ArtifactStatus    `yaml:"artifact"`
}

// ArtifactConsumer records the revisions observed by a Flux applier.
type ArtifactConsumer struct {
	Object                      string           `yaml:"object"`
	Path                        string           `yaml:"path,omitempty"`
	LastAppliedRevision         string           `yaml:"lastAppliedRevision,omitempty"`
	LastAttemptedRevision       string           `yaml:"lastAttemptedRevision,omitempty"`
	LastAttemptedRevisionDigest string           `yaml:"lastAttemptedRevisionDigest,omitempty"`
	LastRelease                 *ArtifactRelease `yaml:"lastRelease,omitempty"`
}

// ArtifactRelease summarizes the newest entry in HelmRelease status.history.
type ArtifactRelease struct {
	ChartVersion string `yaml:"chartVersion"`
	Status       string `yaml:"status"`
}

// ArtifactSource identifies the source and the upstreams from which it was built.
type ArtifactSource struct {
	Object         string             `yaml:"object"`
	URL            string             `yaml:"url,omitempty"`
	OriginURL      string             `yaml:"originURL,omitempty"`
	OriginRevision string             `yaml:"originRevision,omitempty"`
	ProducedBy     *ArtifactSource    `yaml:"producedBy,omitempty"`
	BuiltFrom      []ArtifactUpstream `yaml:"builtFrom,omitempty"`
}

// ArtifactUpstream identifies an input to a chart or artifact producer.
type ArtifactUpstream struct {
	Object   string `yaml:"object"`
	URL      string `yaml:"url,omitempty"`
	Revision string `yaml:"revision,omitempty"`
}

// ArtifactStatus describes the downloaded archive. Its storage URL is used only for fetching.
type ArtifactStatus struct {
	URL            string            `yaml:"-"`
	Revision       string            `yaml:"revision"`
	Digest         string            `yaml:"digest,omitempty"`
	ArchiveSize    int               `yaml:"archiveSize"`
	LastUpdateTime string            `yaml:"lastUpdateTime"`
	Metadata       map[string]string `yaml:"metadata,omitempty"`
}

// ResolveArtifact resolves a source or consumer to its current artifact using the request's Kubernetes identity.
func (k *Client) ResolveArtifact(ctx context.Context, kind, namespace, name string) (*ArtifactContext, error) {
	ref := &DiffOwnerRef{Kind: kind, Namespace: namespace, Name: name}
	obj, err := k.getFluxObject(ctx, "", ref)
	if err != nil {
		return nil, fmt.Errorf("%s/%s/%s: %w", kind, namespace, name, err)
	}
	result := &ArtifactContext{}
	if kind == fluxcdv1.FluxKustomizationKind || kind == fluxcdv1.FluxHelmReleaseKind {
		consumer := &ArtifactConsumer{Object: objectID(obj), LastAttemptedRevision: fieldString(obj.Object, "status", "lastAttemptedRevision")}
		result.Consumer = consumer
		ref, err = consumer.sourceRef(obj)
		if err != nil {
			return nil, err
		}
		id := fmt.Sprintf("%s/%s/%s", ref.Kind, ref.Namespace, ref.Name)
		if !validArtifactReference(kind, ref.Kind) {
			return nil, fmt.Errorf("%s: unsupported source %s", consumer.Object, id)
		}
		obj, err = k.getFluxObject(ctx, "", ref)
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%s: source %s not found", consumer.Object, id)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: source %s: %w", consumer.Object, id, err)
		}
	}
	if err := k.ensureArtifactDownload(ctx, obj); err != nil {
		return nil, err
	}
	status, _, _ := unstructured.NestedMap(obj.Object, "status", "artifact")
	result.Artifact = ArtifactStatus{
		URL:            fieldString(status, "url"),
		Revision:       fieldString(status, "revision"),
		Digest:         fieldString(status, "digest"),
		LastUpdateTime: fieldString(status, "lastUpdateTime"),
	}
	if result.Artifact.URL == "" {
		conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
		for _, item := range conditions {
			condition, _ := item.(map[string]any)
			if condition["type"] == "Ready" {
				return nil, fmt.Errorf("%s has no artifact: Ready=%s, reason %s: %s", objectID(obj), fieldString(condition, "status"), fieldString(condition, "reason"), fieldString(condition, "message"))
			}
		}
		return nil, fmt.Errorf("%s has no artifact", objectID(obj))
	}
	if !strings.HasPrefix(result.Artifact.URL, "http://") {
		return nil, fmt.Errorf("%s: artifact URL %s is not http://", objectID(obj), result.Artifact.URL)
	}
	if strings.HasSuffix(result.Artifact.Revision, result.Artifact.Digest) {
		result.Artifact.Digest = ""
	}
	result.Artifact.Metadata, _, _ = unstructured.NestedStringMap(status, "metadata")
	result.Source = k.artifactSource(ctx, obj, result.Artifact.Metadata)
	return result, nil
}

// ensureArtifactDownload checks that the client identity may download the
// artifact of the source object.
func (k *Client) ensureArtifactDownload(ctx context.Context, obj *unstructured.Unstructured) error {
	kindInfo, err := fluxcdv1.FindFluxKindInfo(obj.GetKind())
	if err != nil {
		return fmt.Errorf("%s: %w", objectID(obj), err)
	}

	allowed, err := k.CanActOnResource(ctx, fluxcdv1.UserActionDownload,
		obj.GroupVersionKind().Group, kindInfo.Plural, obj.GetNamespace(), obj.GetName())
	if err != nil {
		return fmt.Errorf("%s: %w", objectID(obj), err)
	}
	if !allowed {
		return fmt.Errorf("%s: download is not allowed by RBAC", objectID(obj))
	}
	return nil
}

// validArtifactReference reports whether the applier can consume the named source kind.
func validArtifactReference(consumer, source string) bool {
	switch source {
	case fluxcdv1.FluxExternalArtifactKind, fluxcdv1.FluxOCIRepositoryKind:
		return true
	case fluxcdv1.FluxGitRepositoryKind, fluxcdv1.FluxBucketKind:
		return consumer == fluxcdv1.FluxKustomizationKind
	case fluxcdv1.FluxHelmChartKind:
		return consumer == fluxcdv1.FluxHelmReleaseKind
	default:
		return false
	}
}

// fieldString reads an optional string from an unstructured object.
func fieldString(obj map[string]any, path ...string) string {
	value, _, _ := unstructured.NestedString(obj, path...)
	return value
}

// sourceRef records consumer status and finds the artifact-producing object, including generated charts.
func (c *ArtifactConsumer) sourceRef(obj *unstructured.Unstructured) (*DiffOwnerRef, error) {
	if obj.GetKind() == fluxcdv1.FluxKustomizationKind {
		c.Path = fieldString(obj.Object, "spec", "path")
		c.LastAppliedRevision = fieldString(obj.Object, "status", "lastAppliedRevision")
		if c.LastAppliedRevision == c.LastAttemptedRevision {
			c.LastAttemptedRevision = ""
		}
		ref, _ := namedRefAt(obj, "spec", "sourceRef")
		if ref == nil {
			return nil, fmt.Errorf("%s: spec.sourceRef is empty", c.Object)
		}
		return ref, nil
	}
	c.LastAttemptedRevisionDigest = fieldString(obj.Object, "status", "lastAttemptedRevisionDigest")
	if history, _, _ := unstructured.NestedSlice(obj.Object, "status", "history"); len(history) > 0 {
		entry, _ := history[0].(map[string]any)
		c.LastRelease = &ArtifactRelease{ChartVersion: fieldString(entry, "chartVersion"), Status: fieldString(entry, "status")}
	}
	if ref, _ := namedRefAt(obj, "spec", "chartRef"); ref != nil {
		return ref, nil
	}
	chart := fieldString(obj.Object, "status", "helmChart")
	if chart == "" {
		return nil, fmt.Errorf("%s has no chart yet: status.helmChart is empty", c.Object)
	}
	// status.helmChart is <namespace>/<name> for a HelmChart and
	// <kind>/<namespace>/<name> for other chart sources, as helm-controller writes it.
	parts := strings.Split(chart, "/")
	kind := fluxcdv1.FluxHelmChartKind
	if len(parts) == 3 {
		kind, parts = parts[0], parts[1:]
	}
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" ||
		(kind != fluxcdv1.FluxHelmChartKind && kind != fluxcdv1.FluxOCIRepositoryKind) {
		return nil, fmt.Errorf("%s: invalid status.helmChart %q", c.Object, chart)
	}
	return &DiffOwnerRef{Kind: kind, Namespace: parts[0], Name: parts[1]}, nil
}

// artifactSource describes chart and producer inputs without following a chart past its archive.
func (k *Client) artifactSource(ctx context.Context, obj *unstructured.Unstructured, metadata map[string]string) ArtifactSource {
	source := ArtifactSource{Object: objectID(obj), URL: sourceURL(obj)}
	switch obj.GetKind() {
	case fluxcdv1.FluxOCIRepositoryKind:
		source.OriginURL, source.OriginRevision = artifact.Origin(metadata)
	case fluxcdv1.FluxHelmChartKind:
		if ref, version := namedRefAt(obj, "spec", "sourceRef"); ref != nil {
			upstream := ArtifactUpstream{Object: fmt.Sprintf("%s/%s/%s", ref.Kind, ref.Namespace, ref.Name)}
			if parent, err := k.getFluxObject(ctx, version, ref); err == nil {
				upstream.URL = sourceURL(parent)
				upstream.Revision = fieldString(parent.Object, "status", "artifact", "revision")
			}
			source.BuiltFrom = []ArtifactUpstream{upstream}
		}
	case fluxcdv1.FluxExternalArtifactKind:
		source.URL = ""
		trace := k.newTraceSource(ctx, "", obj, map[string]bool{})
		if producer := trace.ProducedBy; producer != nil {
			source.ProducedBy = &ArtifactSource{Object: producer.Object}
			for _, input := range producer.BuiltFrom {
				source.ProducedBy.BuiltFrom = append(source.ProducedBy.BuiltFrom, ArtifactUpstream{Object: input.Object, URL: input.URL, Revision: input.Revision})
			}
		}
	}
	return source
}
