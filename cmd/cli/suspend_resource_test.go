// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package main

import (
	"context"
	"testing"

	"github.com/fluxcd/pkg/apis/meta"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
)

// TestArtifactGeneratorSuspension checks the CLI round trip and status while suspended.
func TestArtifactGeneratorSuspension(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	ns, err := testEnv.CreateNamespace(ctx, "test-suspend-gen")
	g.Expect(err).NotTo(HaveOccurred())
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.extensions.fluxcd.io/v1beta1",
		"kind":       "ArtifactGenerator",
		"metadata":   map[string]any{"name": "gen", "namespace": ns.Name},
		"spec": map[string]any{
			"sources": []any{map[string]any{"alias": "repo", "kind": "GitRepository", "name": "repo"}},
			"artifacts": []any{map[string]any{
				"name": "output", "copy": []any{map[string]any{"from": "@repo/**", "to": "@artifact/"}},
			}},
		},
	}}
	g.Expect(testClient.Create(ctx, obj)).To(Succeed())
	defer testClient.Delete(ctx, obj)

	key := client.ObjectKeyFromObject(obj)
	kubeconfigArgs.Namespace = &ns.Name
	output, err := executeCommand([]string{"suspend", "resource", "ArtifactGenerator/gen"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(output).To(ContainSubstring("Reconciliation suspended"))
	g.Expect(testClient.Get(ctx, key, obj)).To(Succeed())
	g.Expect(obj.GetAnnotations()).To(HaveKeyWithValue(fluxcdv1.ArtifactGeneratorReconcileAnnotation, fluxcdv1.DisabledValue))
	_, found, err := unstructured.NestedFieldNoCopy(obj.Object, "spec", "suspend")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeFalse())
	_, err = isResourceReconciledFunc(testClient, obj, "")(ctx)
	g.Expect(err).To(MatchError("Reconciliation is disabled for gen"))

	kubeconfigArgs.Namespace = &ns.Name
	output, err = executeCommand([]string{"get", "all", "--ready-status=Suspended"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(output).To(ContainSubstring(ns.Name + "/gen"))
	g.Expect(output).To(ContainSubstring("Suspended"))

	kubeconfigArgs.Namespace = &ns.Name
	output, err = executeCommand([]string{"resume", "resource", "ArtifactGenerator/gen", "--wait=false"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(output).To(ContainSubstring("Reconciliation resumed"))
	g.Expect(testClient.Get(ctx, key, obj)).To(Succeed())
	g.Expect(obj.GetAnnotations()).NotTo(HaveKey(fluxcdv1.ArtifactGeneratorReconcileAnnotation))
	g.Expect(obj.GetAnnotations()[meta.ReconcileRequestAnnotation]).NotTo(BeEmpty())
}

func TestSuspendResourceCmd(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		expectError bool
	}{
		{
			name: "suspend resource by kind/name",
			args: []string{"suspend", "resource", "ResourceSet/test-rs"},
		},
		{
			name:        "missing resource argument",
			args:        []string{"suspend", "resource"},
			expectError: true,
		},
		{
			name:        "invalid format without slash",
			args:        []string{"suspend", "resource", "test-rs"},
			expectError: true,
		},
		{
			name:        "invalid kind",
			args:        []string{"suspend", "resource", "NonExistent/test-rs"},
			expectError: true,
		},
		{
			name:        "non-existent resource",
			args:        []string{"suspend", "resource", "ResourceSet/nonexistent"},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			g := NewWithT(t)

			ns, err := testEnv.CreateNamespace(ctx, "test-suspend-res")
			g.Expect(err).ToNot(HaveOccurred())

			input, err := fluxcdv1.NewResourceSetInput(nil, map[string]any{
				"app": "test",
			})
			g.Expect(err).ToNot(HaveOccurred())

			rs := &fluxcdv1.ResourceSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-rs",
					Namespace: ns.Name,
				},
				Spec: fluxcdv1.ResourceSetSpec{
					Inputs: []fluxcdv1.ResourceSetInput{input},
					ResourcesTemplate: `
apiVersion: v1
kind: ConfigMap
metadata:
  name: << .inputs.app >>
data:
  app: "<< .inputs.app >>"`,
				},
			}
			err = testClient.Create(ctx, rs)
			g.Expect(err).ToNot(HaveOccurred())
			defer func() {
				_ = testClient.Delete(ctx, rs)
			}()

			kubeconfigArgs.Namespace = &ns.Name
			output, err := executeCommand(tt.args)

			if tt.expectError {
				g.Expect(err).To(HaveOccurred())
				return
			}

			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(output).To(ContainSubstring("suspended"))

			// Verify the annotation was set.
			updated := &fluxcdv1.ResourceSet{}
			err = testClient.Get(ctx, types.NamespacedName{Name: "test-rs", Namespace: ns.Name}, updated)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(updated.GetAnnotations()).To(HaveKeyWithValue(fluxcdv1.ReconcileAnnotation, fluxcdv1.DisabledValue))
		})
	}
}
