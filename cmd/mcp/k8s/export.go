// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package k8s

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
)

// Export retrieves resources based on provided criteria and returns them as a YAML multi-document string.
// It stops at the first kind whose list fails, discards output from earlier kinds,
// and wraps the list error with the kind that failed.
// Supports filtering by GroupVersionKind, name, namespace, labels, and limit.
// Allows masking secrets and includes additional metadata for Flux resource types:
// the inventory for HelmRelease, the events for all Flux resources and the
// controllers metrics for FluxReport.
// When fieldPaths is set, each resource is projected to the values selected by
// the given kubectl JSONPath expressions (see FieldPaths.Project) and the
// additional metadata is included only when referenced by the expressions.
// The managed fields are removed unless selected by an expression.
func (k *Client) Export(ctx context.Context,
	gvks []schema.GroupVersionKind,
	name, namespace, labelSelector string,
	limit int,
	maskSecrets bool,
	fieldPaths FieldPaths) (string, error) {
	var strBuilder strings.Builder
	for _, gvk := range gvks {
		list := unstructured.UnstructuredList{
			Object: map[string]any{
				"apiVersion": gvk.Group + "/" + gvk.Version,
				"kind":       gvk.Kind,
			},
		}

		listOpts := []ctrlclient.ListOption{
			ctrlclient.InNamespace(namespace),
		}

		if limit > 0 {
			listOpts = append(listOpts, ctrlclient.Limit(limit))
		}

		if name != "" {
			listOpts = append(listOpts, ctrlclient.MatchingFieldsSelector{
				Selector: fields.OneTermEqualSelector("metadata.name", name),
			})
		}

		if labelSelector != "" {
			sel, err := labels.Parse(labelSelector)
			if err != nil {
				return "", fmt.Errorf("invalid label selector format: %w", err)
			}

			listOpts = append(listOpts, ctrlclient.MatchingLabelsSelector{Selector: sel})
		}

		if err := k.Client.List(ctx, &list, listOpts...); err != nil {
			return "", fmt.Errorf("failed to list %s: %w", gvk.Kind, err)
		}
		for _, item := range list.Items {
			if !fieldPaths.Selects("metadata", "managedFields") {
				unstructured.RemoveNestedField(item.Object, "metadata", "managedFields")
			}

			// Remove the kubectl last-applied annotation as it contains a full copy of the object.
			unstructured.RemoveNestedField(item.Object, "metadata", "annotations", corev1.LastAppliedConfigAnnotation)
			if annotations, found, _ := unstructured.NestedStringMap(item.Object, "metadata", "annotations"); found && len(annotations) == 0 {
				unstructured.RemoveNestedField(item.Object, "metadata", "annotations")
			}

			// Mask values in Kubernetes Secret
			if item.GetKind() == "Secret" && maskSecrets {
				dataKV, found, err := unstructured.NestedMap(item.Object, "data")
				if err == nil && found {
					for k := range dataKV {
						_ = unstructured.SetNestedField(item.Object, "****", "data", k)
					}
				}
			}

			// Add inventory for HelmRelease resources
			if item.GetKind() == fluxcdv1.FluxHelmReleaseKind && fieldPaths.Covers("status", "inventory") {
				inventory, err := k.GetHelmInventory(ctx, item.GetAPIVersion(), ctrlclient.ObjectKey{
					Namespace: item.GetNamespace(),
					Name:      item.GetName(),
				})

				iv := make([]any, len(inventory))
				for i, inv := range inventory {
					// deep copy the inventory item
					iv[i] = map[string]any{
						"apiVersion": inv.APIVersion,
						"kind":       inv.Kind,
						"name":       inv.Name,
					}
					if inv.Namespace != "" {
						_ = unstructured.SetNestedField(iv[i].(map[string]any), inv.Namespace, "namespace")
					}
					if len(inv.ContainerImages) > 0 {
						images := make([]any, len(inv.ContainerImages))
						for j, image := range inv.ContainerImages {
							images[j] = map[string]any{
								"image": image,
							}
						}
						_ = unstructured.SetNestedSlice(iv[i].(map[string]any), images, "containers")
					}
				}

				if err == nil {
					_ = unstructured.SetNestedSlice(item.Object, iv, "status", "inventory")
				}
			}

			// Add Kubernetes events for Flux resources
			if fluxcdv1.IsFluxAPI(item.GetAPIVersion()) && fieldPaths.Covers("status", "events") {
				events, err := k.GetEvents(ctx, item.GetKind(), item.GetName(), item.GetNamespace(), "ReconciliationSucceeded")
				if err == nil && len(events) > 0 {
					ev := make([]any, len(events))
					for i, event := range events {
						ev[i] = map[string]any{
							"lastTimestamp": event.LastTimestamp.Time.Format(time.RFC3339),
							"type":          event.Type,
							"message":       event.Message,
						}
					}
					_ = unstructured.SetNestedSlice(item.Object, ev, "status", "events")
				}
			}

			itemBytes, err := yaml.Marshal(fieldPaths.Project(item.Object))
			if err != nil {
				return "", fmt.Errorf("error marshalling item: %w", err)
			}
			strBuilder.WriteString("---\n")
			strBuilder.Write(itemBytes)

			// Add CPU and Memory usage to Flux report unless the output is projected
			if item.GetKind() == fluxcdv1.FluxReportKind && len(fieldPaths) == 0 {
				if metrics, err := k.GetMetrics(ctx, "", item.GetNamespace(), "", 100); err == nil {
					metricsBytes, err := yaml.Marshal(metrics.Object)
					if err != nil {
						return "", fmt.Errorf("error marshalling metrics: %w", err)
					}
					strBuilder.WriteString("---\n")
					strBuilder.Write(metricsBytes)
				}
			}
		}
	}

	return strBuilder.String(), nil
}

// ExportAPIs retrieves the Kubernetes CRDs and returns the
// last stored API version for each kind as a YAML multi-doc.
func (k *Client) ExportAPIs(ctx context.Context) (string, error) {
	var list apiextensionsv1.CustomResourceDefinitionList
	if err := k.Client.List(ctx, &list, ctrlclient.InNamespace("")); err != nil {
		return "", fmt.Errorf("failed to list CRDs: %w", err)
	}

	if len(list.Items) == 0 {
		return "", errors.New("no CRDs found")
	}

	gvkList := make([]metav1.GroupVersionKind, len(list.Items))
	for i, crd := range list.Items {
		gvk := metav1.GroupVersionKind{
			Group: crd.Spec.Group,
			Kind:  crd.Spec.Names.Kind,
		}
		versions := crd.Status.StoredVersions
		if len(versions) > 0 {
			gvk.Version = versions[len(versions)-1]
		} else {
			return "", fmt.Errorf("no stored versions found for CRD %s", crd.Name)
		}
		gvkList[i] = gvk
	}

	var strBuilder strings.Builder
	for _, gvk := range gvkList {
		itemBytes, err := yaml.Marshal(gvk)
		if err != nil {
			return "", fmt.Errorf("error marshalling gvk: %w", err)
		}
		strBuilder.WriteString("---\n")
		strBuilder.Write(itemBytes)
	}

	return strBuilder.String(), nil
}
