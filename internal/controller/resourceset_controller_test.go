// Copyright 2024 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/fluxcd/pkg/apis/meta"
	"github.com/fluxcd/pkg/runtime/conditions"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/inputs"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/testutils"
)

func TestResourceSetReconciler_LifeCycle(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	objDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  commonMetadata:
    annotations:
      owner: "%[1]s"
  inputs:
    - tenant: team1
    - tenant: team2
  resources:
    - apiVersion: v1
      kind: ServiceAccount
      metadata:
        name: << inputs.tenant >>-readonly
        namespace: "%[1]s"
    - apiVersion: v1
      kind: ServiceAccount
      metadata:
        name: << inputs.tenant >>-readwrite
        namespace: "%[1]s"
`, ns.Name)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDef), obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the instance.
	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	r, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.Requeue).To(BeTrue())

	// Check if the finalizer was added.
	resultInit := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), resultInit)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, resultInit)
	g.Expect(resultInit.Finalizers).To(ContainElement(fluxcdv1.Finalizer))

	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.Requeue).To(BeFalse())

	// Check if the instance was installed.
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, result)
	g.Expect(conditions.GetReason(result, meta.ReadyCondition)).To(BeIdenticalTo(meta.ReconciliationSucceededReason))

	// Check if the inventory was updated.
	g.Expect(result.Status.Inventory.Entries).To(HaveLen(4))
	g.Expect(result.Status.Inventory.Entries).To(ContainElements(
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_team2-readonly__ServiceAccount", ns.Name),
			Version: "v1",
		},
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_team2-readwrite__ServiceAccount", ns.Name),
			Version: "v1",
		},
	))

	// Check if the status last applied revision was set.
	g.Expect(result.Status.LastAppliedRevision).ToNot(BeEmpty())
	lastAppliedRevision := result.Status.LastAppliedRevision

	// Check if the history was updated.
	g.Expect(result.Status.History).To(HaveLen(1))
	g.Expect(result.Status.History[0].Digest).To(Equal(result.Status.LastAppliedRevision))
	g.Expect(result.Status.History[0].FirstReconciled).To(Equal(result.Status.History[0].LastReconciled))
	g.Expect(result.Status.History[0].LastReconciledDuration.Milliseconds()).To(BeNumerically(">", 0))
	g.Expect(result.Status.History[0].LastReconciledStatus).To(Equal(meta.ReconciliationSucceededReason))
	g.Expect(result.Status.History[0].Metadata).To(HaveKeyWithValue("inputs", "2"))
	g.Expect(result.Status.History[0].Metadata).To(HaveKeyWithValue("resources", "4"))

	// Check if the resources were created and labeled.
	resultSA := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team2-readwrite",
			Namespace: ns.Name,
		},
	}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(resultSA), resultSA)
	g.Expect(err).ToNot(HaveOccurred())

	expectedLabel := fmt.Sprintf("resourceset.%s", fluxcdv1.GroupVersion.Group)
	g.Expect(resultSA.Labels).To(HaveKeyWithValue(expectedLabel+"/name", "tenants"))
	g.Expect(resultSA.Labels).To(HaveKeyWithValue(expectedLabel+"/namespace", ns.Name))
	g.Expect(resultSA.Annotations).To(HaveKeyWithValue("owner", ns.Name))

	// Check if events were recorded for each step.
	events := getEvents(result.Name, result.Namespace)
	g.Expect(events).To(HaveLen(2))
	g.Expect(events[0].Reason).To(Equal("ApplySucceeded"))
	g.Expect(events[0].Message).To(ContainSubstring("team1-readonly created"))
	g.Expect(events[1].Reason).To(Equal(meta.ReconciliationSucceededReason))
	g.Expect(events[1].Message).To(HavePrefix("Reconciliation finished"))

	// Update the resource group.
	resultP := result.DeepCopy()
	resultP.SetAnnotations(map[string]string{
		fluxcdv1.ReconcileAnnotation:      fluxcdv1.EnabledValue,
		fluxcdv1.ReconcileEveryAnnotation: "1m",
	})
	resultP.Spec.Resources = resultP.Spec.Resources[:len(resultP.Spec.Resources)-1]

	err = testClient.Patch(ctx, resultP, client.MergeFrom(result))
	g.Expect(err).ToNot(HaveOccurred())

	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	// Check if the instance was scheduled for reconciliation.
	g.Expect(r.RequeueAfter).To(Equal(time.Minute))

	// Check the final status.
	resultFinal := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), resultFinal)
	g.Expect(err).ToNot(HaveOccurred())

	// Check if the inventory was updated.
	testutils.LogObject(t, resultFinal)
	g.Expect(resultFinal.Status.Inventory.Entries).To(HaveLen(2))
	g.Expect(resultFinal.Status.Inventory.Entries).ToNot(ContainElements(
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_team2-readwrite__ServiceAccount", ns.Name),
			Version: "v1",
		},
	))
	g.Expect(resultFinal.Status.Inventory.Entries).To(ContainElements(
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_team1-readonly__ServiceAccount", ns.Name),
			Version: "v1",
		},
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_team2-readonly__ServiceAccount", ns.Name),
			Version: "v1",
		},
	))

	// Check if the status last applied revision was updated.
	g.Expect(resultFinal.Status.LastAppliedRevision).ToNot(BeEmpty())
	g.Expect(resultFinal.Status.LastAppliedRevision).ToNot(BeEquivalentTo(lastAppliedRevision))

	// Check if the history was updated.
	g.Expect(resultFinal.Status.History).To(HaveLen(2))
	g.Expect(resultFinal.Status.History[0].Digest).To(Equal(resultFinal.Status.LastAppliedRevision))
	g.Expect(resultFinal.Status.History[1].Digest).To(Equal(result.Status.LastAppliedRevision))
	g.Expect(resultFinal.Status.History[0].Metadata).To(HaveKeyWithValue("resources", "2"))
	g.Expect(resultFinal.Status.History[1].Metadata).To(HaveKeyWithValue("resources", "4"))

	// Check if the resources were deleted.
	err = testClient.Get(ctx, client.ObjectKeyFromObject(resultSA), resultSA)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

	// Delete the resource group.
	err = testClient.Delete(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.IsZero()).To(BeTrue())

	// Check if the resource group was finalized.
	result = &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestResourceSetReconciler_DependsOn(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	objDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  dependsOn:
    - apiVersion: apiextensions.k8s.io/v1
      kind: CustomResourceDefinition
      name: fluxinstances.fluxcd.controlplane.io
      ready: true
      readyExpr: |
        status.conditions.filter(e, e.type == 'Established').all(e, e.status == 'True') &&
        status.storedVersions.exists(e, e =='v1')
    - apiVersion: v1
      kind: ServiceAccount
      name: test
      namespace: "%[1]s"
  resources:
    - apiVersion: v1
      kind: ServiceAccount
      metadata:
        name: readonly
        namespace: "%[1]s"
`, ns.Name)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDef), obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the instance.
	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	r, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.Requeue).To(BeTrue())

	// Reconcile with not found dependency.
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.RequeueAfter).To(Equal(5 * time.Second))

	// Check if the instance was installed.
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, result)
	g.Expect(conditions.GetReason(result, meta.ReadyCondition)).To(BeIdenticalTo(meta.DependencyNotReadyReason))
	g.Expect(conditions.GetMessage(result, meta.ReadyCondition)).To(ContainSubstring("\"test\" not found"))

	// Create the dependency.
	dep := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: ns.Name,
		},
	}

	err = testClient.Create(ctx, dep)
	g.Expect(err).ToNot(HaveOccurred())

	// Reconcile with ready dependencies.
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	// Check if the instance was installed.
	resultFinal := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), resultFinal)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, resultFinal)
	g.Expect(conditions.GetReason(resultFinal, meta.ReadyCondition)).To(BeIdenticalTo(meta.ReconciliationSucceededReason))

	// Delete the resource group.
	err = testClient.Delete(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.IsZero()).To(BeTrue())
}

func TestResourceSetReconciler_DependsOnLastAppliedConfig(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	// Create the dependency with the kubectl last-applied-configuration
	// annotation set next to a regular one.
	dep := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: ns.Name,
			Annotations: map[string]string{
				corev1.LastAppliedConfigAnnotation: `{"apiVersion":"v1","kind":"ServiceAccount","metadata":{"name":"test"}}`,
				"fluxcd.controlplane.io/test":      "value",
			},
		},
	}

	err = testClient.Create(ctx, dep)
	g.Expect(err).ToNot(HaveOccurred())

	objDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  dependsOn:
    - apiVersion: v1
      kind: ServiceAccount
      name: test
      namespace: "%[1]s"
      ready: true
      readyExpr: |
        !('kubectl.kubernetes.io/last-applied-configuration' in metadata.annotations) &&
        'fluxcd.controlplane.io/test' in metadata.annotations
  resources:
    - apiVersion: v1
      kind: ServiceAccount
      metadata:
        name: readonly
        namespace: "%[1]s"
`, ns.Name)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDef), obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the instance.
	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	r, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.Requeue).To(BeTrue())

	// Reconcile with the annotation stripped from the dependency object.
	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	// Check that the expression evaluated to true and the instance was installed.
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, result)
	g.Expect(conditions.GetReason(result, meta.ReadyCondition)).To(BeIdenticalTo(meta.ReconciliationSucceededReason))
}

func TestResourceSetReconciler_DependsOnSecretData(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	otherNs, err := testEnv.CreateNamespace(ctx, "other")
	g.Expect(err).ToNot(HaveOccurred())

	// Create the same Secret in the ResourceSet namespace and in another one.
	for _, secretNs := range []string{ns.Name, otherNs.Name} {
		dep := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "gate",
				Namespace: secretNs,
			},
			StringData: map[string]string{"gate": "opened"},
		}

		err = testClient.Create(ctx, dep)
		g.Expect(err).ToNot(HaveOccurred())
	}

	// The expression reads the Secret data, which is only exposed for
	// a Secret in the same namespace as the ResourceSet.
	objDefTmpl := `
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: "%[1]s"
  namespace: "%[2]s"
spec:
  dependsOn:
    - apiVersion: v1
      kind: "%[4]s"
      name: gate
      namespace: "%[3]s"
      ready: true
      readyExpr: |
        string(base64.decode(data.gate)) == 'opened'
  resources:
    - apiVersion: v1
      kind: ServiceAccount
      metadata:
        name: "%[1]s"
        namespace: "%[2]s"
`

	tests := []struct {
		name           string
		resourceSet    string
		depNamespace   string
		depKind        string
		expectedReason string
	}{
		{
			name:           "same namespace",
			resourceSet:    "tenants-local",
			depNamespace:   ns.Name,
			depKind:        "Secret",
			expectedReason: meta.ReconciliationSucceededReason,
		},
		{
			name:           "other namespace",
			resourceSet:    "tenants-remote",
			depNamespace:   otherNs.Name,
			depKind:        "Secret",
			expectedReason: meta.DependencyNotReadyReason,
		},
		{
			name:           "same namespace with lowercase kind",
			resourceSet:    "tenants-local-lowercase",
			depNamespace:   ns.Name,
			depKind:        "secret",
			expectedReason: meta.ReconciliationSucceededReason,
		},
		{
			name:           "other namespace with lowercase kind",
			resourceSet:    "tenants-remote-lowercase",
			depNamespace:   otherNs.Name,
			depKind:        "secret",
			expectedReason: meta.DependencyNotReadyReason,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			objDef := fmt.Sprintf(objDefTmpl, tt.resourceSet, ns.Name, tt.depNamespace, tt.depKind)
			obj := &fluxcdv1.ResourceSet{}
			err := yaml.Unmarshal([]byte(objDef), obj)
			g.Expect(err).ToNot(HaveOccurred())

			// Initialize the instance.
			err = testEnv.Create(ctx, obj)
			g.Expect(err).ToNot(HaveOccurred())

			r, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(obj),
			})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(r.Requeue).To(BeTrue())

			// Reconcile with the dependency in place.
			_, err = reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(obj),
			})
			g.Expect(err).ToNot(HaveOccurred())

			result := &fluxcdv1.ResourceSet{}
			err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
			g.Expect(err).ToNot(HaveOccurred())

			testutils.LogObjectStatus(t, result)
			g.Expect(conditions.GetReason(result, meta.ReadyCondition)).To(BeIdenticalTo(tt.expectedReason))

			// The expression fails to evaluate when the data is not exposed.
			if tt.expectedReason == meta.DependencyNotReadyReason {
				g.Expect(conditions.GetMessage(result, meta.ReadyCondition)).To(ContainSubstring("data"))
			}
		})
	}
}

func TestResourceSetReconciler_DependsOnInvalidExpression(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	objDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  dependsOn:
    - apiVersion: apiextensions.k8s.io/v1
      kind: CustomResourceDefinition
      name: fluxinstances.fluxcd.controlplane.io
      ready: true
      readyExpr: status.
    - apiVersion: v1
      kind: ServiceAccount
      name: test
      namespace: "%[1]s"
  resources:
    - apiVersion: v1
      kind: ServiceAccount
      metadata:
        name: readonly
        namespace: "%[1]s"
`, ns.Name)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDef), obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the instance.
	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	r, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.Requeue).To(BeTrue())

	// Reconcile with invalid expression.
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).To(HaveOccurred())
	g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())

	// Check if the instance was installed.
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, result)
	g.Expect(conditions.IsStalled(result)).To(BeTrue())
	g.Expect(conditions.GetReason(result, meta.ReadyCondition)).To(BeIdenticalTo(meta.InvalidCELExpressionReason))
	g.Expect(conditions.GetMessage(result, meta.ReadyCondition)).To(ContainSubstring("failed to parse expression"))
}

func TestResourceSetInputsFromValidation(t *testing.T) {
	g := NewWithT(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	// Both set.
	err = testEnv.Create(ctx, &fluxcdv1.ResourceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: ns.Name,
		},
		Spec: fluxcdv1.ResourceSetSpec{
			InputsFrom: []fluxcdv1.InputProviderReference{{
				Name:     "test",
				Selector: &metav1.LabelSelector{},
			}},
		},
	})
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("cannot set both name and selector for input provider references"))

	// Neither set.
	err = testEnv.Create(ctx, &fluxcdv1.ResourceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: ns.Name,
		},
		Spec: fluxcdv1.ResourceSetSpec{
			InputsFrom: []fluxcdv1.InputProviderReference{{}},
		},
	})
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("at least one of name or selector must be set for input provider references"))
}

func TestResourceSetInputStrategyValidation(t *testing.T) {
	g := NewWithT(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	// includeEmptyProviders=true with name=Permute is accepted.
	err = testEnv.Create(ctx, &fluxcdv1.ResourceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "permute-include-empty",
			Namespace: ns.Name,
		},
		Spec: fluxcdv1.ResourceSetSpec{
			InputStrategy: &fluxcdv1.InputStrategySpec{
				Name:                  fluxcdv1.InputStrategyPermute,
				IncludeEmptyProviders: true,
			},
			ResourcesTemplate: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  namespace: default\n",
		},
	})
	g.Expect(err).NotTo(HaveOccurred())

	// includeEmptyProviders=true with name=Flatten is rejected by CEL.
	err = testEnv.Create(ctx, &fluxcdv1.ResourceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "flatten-include-empty",
			Namespace: ns.Name,
		},
		Spec: fluxcdv1.ResourceSetSpec{
			InputStrategy: &fluxcdv1.InputStrategySpec{
				Name:                  fluxcdv1.InputStrategyFlatten,
				IncludeEmptyProviders: true,
			},
			ResourcesTemplate: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  namespace: default\n",
		},
	})
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("includeEmptyProviders only applies when name is Permute"))
}

func TestResourceSetDependsOnValidation(t *testing.T) {
	g := NewWithT(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	// readyExpr without ready is rejected by CEL.
	err = testEnv.Create(ctx, &fluxcdv1.ResourceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ready-expr-without-ready",
			Namespace: ns.Name,
		},
		Spec: fluxcdv1.ResourceSetSpec{
			DependsOn: []fluxcdv1.Dependency{{
				APIVersion: "v1",
				Kind:       "ConfigMap",
				Name:       "gate",
				ReadyExpr:  "data.gate == 'opened'",
			}},
			ResourcesTemplate: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  namespace: default\n",
		},
	})
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("ready must be set when readyExpr is set"))

	// readyExpr with ready=true is accepted.
	err = testEnv.Create(ctx, &fluxcdv1.ResourceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ready-expr-with-ready-true",
			Namespace: ns.Name,
		},
		Spec: fluxcdv1.ResourceSetSpec{
			DependsOn: []fluxcdv1.Dependency{{
				APIVersion: "v1",
				Kind:       "ConfigMap",
				Name:       "gate",
				Ready:      true,
				ReadyExpr:  "data.gate == 'opened'",
			}},
			ResourcesTemplate: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  namespace: default\n",
		},
	})
	g.Expect(err).NotTo(HaveOccurred())

	// readyExpr with ready=false is accepted, which disables both checks.
	// An unstructured object is used since the typed Ready field is omitted when false.
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(fluxcdv1.GroupVersion.String())
	obj.SetKind(fluxcdv1.ResourceSetKind)
	obj.SetName("ready-expr-with-ready-false")
	obj.SetNamespace(ns.Name)
	g.Expect(unstructured.SetNestedSlice(obj.Object, []any{
		map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"name":       "gate",
			"ready":      false,
			"readyExpr":  "data.gate == 'opened'",
		},
	}, "spec", "dependsOn")).To(Succeed())
	g.Expect(unstructured.SetNestedField(obj.Object,
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  namespace: default\n",
		"spec", "resourcesTemplate")).To(Succeed())
	err = testEnv.Create(ctx, obj)
	g.Expect(err).NotTo(HaveOccurred())
}

func TestResourceSetReconciler_LabelSelector(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	rsipReconciler := getResourceSetInputProviderReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	rsipZeroDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSetInputProvider
metadata:
  name: app-0
  namespace: "%[1]s"
spec:
  type: Static
  defaultValues:
    foo: app-0-foo
    baz: app-0-baz
`, ns.Name)

	rsipOneDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSetInputProvider
metadata:
  name: app-1
  namespace: "%[1]s"
  labels:
    app: app-1
    my: tenant
spec:
  type: Static
  defaultValues:
    foo: bar
    baz: qux
`, ns.Name)

	rsipTwoDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSetInputProvider
metadata:
  name: app-2
  namespace: "%[1]s"
  labels:
    app: app-2
    my: tenant
spec:
  type: Static
  defaultValues:
    foo: qux
    baz: bar
`, ns.Name)

	// Create, initialize and reconcile the ResourceSetInputProviders.
	rsipID := make([]string, 3)
	for i, def := range []string{rsipZeroDef, rsipOneDef, rsipTwoDef} {
		obj := &fluxcdv1.ResourceSetInputProvider{}
		err = yaml.Unmarshal([]byte(def), obj)
		g.Expect(err).NotTo(HaveOccurred())
		err = testEnv.Create(ctx, obj)
		g.Expect(err).NotTo(HaveOccurred())
		r, err := rsipReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(r.Requeue).To(BeTrue())
		r, err = rsipReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(r.Requeue).To(BeFalse())
		result := &fluxcdv1.ResourceSetInputProvider{}
		err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(conditions.IsReady(result)).To(BeTrue())
		rsipID[i] = inputs.ID(string(result.GetUID()))
	}
	rsipZeroID := rsipID[0]
	rsipOneID := rsipID[1]
	rsipTwoID := rsipID[2]

	rsetDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  inputs:
    - id: inputs-dont-have-a-default-id
      foo: rset-foo
      baz: rset-baz
  inputsFrom:
    - name: app-0
    - selector:
        matchLabels:
          my: tenant
    - selector:
        matchExpressions:
          - key: app
            operator: In
            values:
              - app-1
              - app-2
  resources:
    - apiVersion: v1
      kind: ConfigMap
      metadata:
        name: cm-<< inputs.id >>
        namespace: "%[1]s"
      data:
        providerAPIVersion: << inputs.provider.apiVersion >>
        providerKind: << inputs.provider.kind >>
        providerName: << inputs.provider.name >>
        providerNamespace: << inputs.provider.namespace >>
        foo: << inputs.foo >>
        baz: << inputs.baz >>
`, ns.Name)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(rsetDef), obj)
	g.Expect(err).NotTo(HaveOccurred())

	// Initialize and reconcile the ResourceSet.
	err = testEnv.Create(ctx, obj)
	g.Expect(err).NotTo(HaveOccurred())
	r, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeTrue())
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeFalse())
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conditions.IsReady(result)).To(BeTrue())

	// Assert inventory entries.
	g.Expect(result.Status.Inventory.Entries).To(HaveLen(4))
	g.Expect(result.Status.Inventory.Entries).To(ContainElements(
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_cm-inputs-dont-have-a-default-id__ConfigMap", ns.Name),
			Version: "v1",
		},
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_cm-%s__ConfigMap", ns.Name, rsipZeroID),
			Version: "v1",
		},
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_cm-%s__ConfigMap", ns.Name, rsipOneID),
			Version: "v1",
		},
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_cm-%s__ConfigMap", ns.Name, rsipTwoID),
			Version: "v1",
		},
	))

	// Get ConfigMaps and assert data.
	cm := &corev1.ConfigMap{}
	err = testClient.Get(ctx, client.ObjectKey{
		Name:      "cm-inputs-dont-have-a-default-id",
		Namespace: ns.Name,
	}, cm)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["providerAPIVersion"]).To(Equal("fluxcd.controlplane.io/v1"))
	g.Expect(cm.Data["providerKind"]).To(Equal("ResourceSet"))
	g.Expect(cm.Data["providerName"]).To(Equal("tenants"))
	g.Expect(cm.Data["providerNamespace"]).To(Equal(ns.Name))
	g.Expect(cm.Data["foo"]).To(Equal("rset-foo"))
	g.Expect(cm.Data["baz"]).To(Equal("rset-baz"))
	cm = &corev1.ConfigMap{}
	err = testClient.Get(ctx, client.ObjectKey{
		Name:      fmt.Sprintf("cm-%s", rsipZeroID),
		Namespace: ns.Name,
	}, cm)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["providerAPIVersion"]).To(Equal("fluxcd.controlplane.io/v1"))
	g.Expect(cm.Data["providerKind"]).To(Equal("ResourceSetInputProvider"))
	g.Expect(cm.Data["providerName"]).To(Equal("app-0"))
	g.Expect(cm.Data["providerNamespace"]).To(Equal(ns.Name))
	g.Expect(cm.Data["foo"]).To(Equal("app-0-foo"))
	g.Expect(cm.Data["baz"]).To(Equal("app-0-baz"))
	cm = &corev1.ConfigMap{}
	err = testClient.Get(ctx, client.ObjectKey{
		Name:      fmt.Sprintf("cm-%s", rsipOneID),
		Namespace: ns.Name,
	}, cm)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["providerAPIVersion"]).To(Equal("fluxcd.controlplane.io/v1"))
	g.Expect(cm.Data["providerKind"]).To(Equal("ResourceSetInputProvider"))
	g.Expect(cm.Data["providerName"]).To(Equal("app-1"))
	g.Expect(cm.Data["providerNamespace"]).To(Equal(ns.Name))
	g.Expect(cm.Data["foo"]).To(Equal("bar"))
	g.Expect(cm.Data["baz"]).To(Equal("qux"))
	cm = &corev1.ConfigMap{}
	err = testClient.Get(ctx, client.ObjectKey{
		Name:      fmt.Sprintf("cm-%s", rsipTwoID),
		Namespace: ns.Name,
	}, cm)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["providerAPIVersion"]).To(Equal("fluxcd.controlplane.io/v1"))
	g.Expect(cm.Data["providerKind"]).To(Equal("ResourceSetInputProvider"))
	g.Expect(cm.Data["providerName"]).To(Equal("app-2"))
	g.Expect(cm.Data["providerNamespace"]).To(Equal(ns.Name))
	g.Expect(cm.Data["foo"]).To(Equal("qux"))
	g.Expect(cm.Data["baz"]).To(Equal("bar"))
}

func TestResourceSetReconciler_LabelSelector_LifeCycle(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	rsipReconciler := getResourceSetInputProviderReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	rsipFmt := `
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSetInputProvider
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    my: tenant
spec:
  type: Static
  defaultValues:
    foo: qux
    baz: bar
`

	// RSIP helpers.
	createRSIP := func(name string) string {
		obj := &fluxcdv1.ResourceSetInputProvider{}
		err = yaml.Unmarshal([]byte(fmt.Sprintf(rsipFmt, name, ns.Name)), obj)
		g.Expect(err).NotTo(HaveOccurred())
		err = testEnv.Create(ctx, obj)
		g.Expect(err).NotTo(HaveOccurred())
		r, err := rsipReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(r.Requeue).To(BeTrue())
		r, err = rsipReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(r.Requeue).To(BeFalse())
		result := &fluxcdv1.ResourceSetInputProvider{}
		err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(conditions.IsReady(result)).To(BeTrue())
		return inputs.ID(string(result.GetUID()))
	}
	deleteRSIP := func(name string) {
		err := testClient.Delete(ctx, &fluxcdv1.ResourceSetInputProvider{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns.Name,
			},
		})
		g.Expect(err).NotTo(HaveOccurred())
		r, err := rsipReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: client.ObjectKey{
				Name:      name,
				Namespace: ns.Name,
			},
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(r.Requeue).To(BeFalse())
		g.Eventually(func() bool {
			err = testClient.Get(ctx, client.ObjectKey{
				Name:      name,
				Namespace: ns.Name,
			}, &fluxcdv1.ResourceSetInputProvider{})
			return apierrors.IsNotFound(err)
		}).Should(BeTrue())
	}

	rsetDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  inputsFrom:
    - selector:
        matchLabels:
          my: tenant
  resources:
    - apiVersion: v1
      kind: ConfigMap
      metadata:
        name: cm-<< inputs.id >>
        namespace: "%[1]s"
`, ns.Name)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(rsetDef), obj)
	g.Expect(err).NotTo(HaveOccurred())

	// Initialize and reconcile the ResourceSet.
	err = testEnv.Create(ctx, obj)
	g.Expect(err).NotTo(HaveOccurred())
	r, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeTrue())
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeFalse())
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conditions.IsReady(result)).To(BeTrue())

	// Assert empty inventory.
	g.Expect(result.Status.Inventory.Entries).To(BeEmpty())

	// Create two RSIPs, reconcile RSET and check inventory.
	rsipOne := createRSIP("app-1")
	rsipTwo := createRSIP("app-2")
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeFalse())
	result = &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conditions.IsReady(result)).To(BeTrue())
	g.Expect(result.Status.Inventory.Entries).To(HaveLen(2))
	g.Expect(result.Status.Inventory.Entries).To(ContainElements(
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_cm-%s__ConfigMap", ns.Name, rsipOne),
			Version: "v1",
		},
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_cm-%s__ConfigMap", ns.Name, rsipTwo),
			Version: "v1",
		},
	))
	cm := &corev1.ConfigMap{}
	err = testClient.Get(ctx, client.ObjectKey{
		Name:      fmt.Sprintf("cm-%s", rsipOne),
		Namespace: ns.Name,
	}, cm)
	g.Expect(err).NotTo(HaveOccurred())
	cm = &corev1.ConfigMap{}
	err = testClient.Get(ctx, client.ObjectKey{
		Name:      fmt.Sprintf("cm-%s", rsipTwo),
		Namespace: ns.Name,
	}, cm)
	g.Expect(err).NotTo(HaveOccurred())

	// Delete RSIP one, reconcile RSET and check inventory.
	deleteRSIP("app-1")
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeFalse())
	result = &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conditions.IsReady(result)).To(BeTrue())
	g.Expect(result.Status.Inventory.Entries).To(HaveLen(1))
	g.Expect(result.Status.Inventory.Entries).To(ContainElements(
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_cm-%s__ConfigMap", ns.Name, rsipTwo),
			Version: "v1",
		},
	))

	// Delete RSIP two, reconcile RSET and check inventory.
	deleteRSIP("app-2")
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeFalse())
	result = &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conditions.IsReady(result)).To(BeTrue())
	g.Expect(result.Status.Inventory.Entries).To(BeEmpty())
	cm = &corev1.ConfigMap{}
	err = testClient.Get(ctx, client.ObjectKey{
		Name:      fmt.Sprintf("cm-%s", rsipTwo),
		Namespace: ns.Name,
	}, cm)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	cm = &corev1.ConfigMap{}
	err = testClient.Get(ctx, client.ObjectKey{
		Name:      fmt.Sprintf("cm-%s", rsipOne),
		Namespace: ns.Name,
	}, cm)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestResourceSetReconciler_InputPermutations(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	rsipReconciler := getResourceSetInputProviderReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	rsipZeroDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSetInputProvider
metadata:
  name: app-0
  namespace: "%[1]s"
spec:
  type: Static
  defaultValues:
    foo: app-0-foo
    baz: app-0-baz
`, ns.Name)

	// Create, initialize and reconcile the ResourceSetInputProviders.
	rsip := &fluxcdv1.ResourceSetInputProvider{}
	err = yaml.Unmarshal([]byte(rsipZeroDef), rsip)
	g.Expect(err).NotTo(HaveOccurred())
	err = testEnv.Create(ctx, rsip)
	g.Expect(err).NotTo(HaveOccurred())
	r, err := rsipReconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(rsip),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeTrue())
	r, err = rsipReconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(rsip),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeFalse())
	rsipResult := &fluxcdv1.ResourceSetInputProvider{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(rsip), rsipResult)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conditions.IsReady(rsipResult)).To(BeTrue())
	rsipID := inputs.ID(string(rsipResult.GetUID()))

	rsetDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  inputStrategy:
    name: Permute
  inputs:
    - id: inputs-dont-have-a-default-id-0
      bar: rset-bar-0
      qux: rset-qux-0
    - id: inputs-dont-have-a-default-id-1
      bar: rset-bar-1
      qux: rset-qux-1
  inputsFrom:
    - name: app-0
  resources:
    - apiVersion: v1
      kind: ConfigMap
      metadata:
        name: cm-<< inputs.id >>
        namespace: "%[1]s"
      data:
        rsetID: << inputs.tenants.id | quote >>
        rsetProviderAPIVersion: << inputs.tenants.provider.apiVersion >>
        rsetProviderKind: << inputs.tenants.provider.kind >>
        rsetProviderName: << inputs.tenants.provider.name >>
        rsetProviderNamespace: << inputs.tenants.provider.namespace >>
        rsetBar: << inputs.tenants.bar >>
        rsetQux: << inputs.tenants.qux >>
        rsipID: << inputs.app_0.id | quote >>
        rsipProviderAPIVersion: << inputs.app_0.provider.apiVersion >>
        rsipProviderKind: << inputs.app_0.provider.kind >>
        rsipProviderName: << inputs.app_0.provider.name >>
        rsipProviderNamespace: << inputs.app_0.provider.namespace >>
        rsipFoo: << inputs.app_0.foo >>
        rsipBaz: << inputs.app_0.baz >>
`, ns.Name)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(rsetDef), obj)
	g.Expect(err).NotTo(HaveOccurred())

	// Initialize and reconcile the ResourceSet.
	err = testEnv.Create(ctx, obj)
	g.Expect(err).NotTo(HaveOccurred())
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeTrue())
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Requeue).To(BeFalse())
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conditions.IsReady(result)).To(BeTrue())

	// Assert inventory entries.
	g.Expect(result.Status.Inventory.Entries).To(HaveLen(2))
	g.Expect(result.Status.Inventory.Entries).To(ContainElements(
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_cm-964888023__ConfigMap", ns.Name),
			Version: "v1",
		},
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_cm-965477848__ConfigMap", ns.Name),
			Version: "v1",
		},
	))

	// Get ConfigMaps and assert data.
	cm := &corev1.ConfigMap{}
	err = testClient.Get(ctx, client.ObjectKey{
		Name:      "cm-964888023",
		Namespace: ns.Name,
	}, cm)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["rsetID"]).To(Equal("inputs-dont-have-a-default-id-0"))
	g.Expect(cm.Data["rsetProviderAPIVersion"]).To(Equal("fluxcd.controlplane.io/v1"))
	g.Expect(cm.Data["rsetProviderKind"]).To(Equal("ResourceSet"))
	g.Expect(cm.Data["rsetProviderName"]).To(Equal("tenants"))
	g.Expect(cm.Data["rsetProviderNamespace"]).To(Equal(ns.Name))
	g.Expect(cm.Data["rsetBar"]).To(Equal("rset-bar-0"))
	g.Expect(cm.Data["rsetQux"]).To(Equal("rset-qux-0"))
	g.Expect(cm.Data["rsipID"]).To(Equal(rsipID))
	g.Expect(cm.Data["rsipProviderAPIVersion"]).To(Equal("fluxcd.controlplane.io/v1"))
	g.Expect(cm.Data["rsipProviderKind"]).To(Equal("ResourceSetInputProvider"))
	g.Expect(cm.Data["rsipProviderName"]).To(Equal("app-0"))
	g.Expect(cm.Data["rsipProviderNamespace"]).To(Equal(ns.Name))
	g.Expect(cm.Data["rsipFoo"]).To(Equal("app-0-foo"))
	g.Expect(cm.Data["rsipBaz"]).To(Equal("app-0-baz"))
	cm = &corev1.ConfigMap{}
	err = testClient.Get(ctx, client.ObjectKey{
		Name:      "cm-965477848",
		Namespace: ns.Name,
	}, cm)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["rsetID"]).To(Equal("inputs-dont-have-a-default-id-1"))
	g.Expect(cm.Data["rsetProviderAPIVersion"]).To(Equal("fluxcd.controlplane.io/v1"))
	g.Expect(cm.Data["rsetProviderKind"]).To(Equal("ResourceSet"))
	g.Expect(cm.Data["rsetProviderName"]).To(Equal("tenants"))
	g.Expect(cm.Data["rsetProviderNamespace"]).To(Equal(ns.Name))
	g.Expect(cm.Data["rsetBar"]).To(Equal("rset-bar-1"))
	g.Expect(cm.Data["rsetQux"]).To(Equal("rset-qux-1"))
	g.Expect(cm.Data["rsipID"]).To(Equal(rsipID))
	g.Expect(cm.Data["rsipProviderAPIVersion"]).To(Equal("fluxcd.controlplane.io/v1"))
	g.Expect(cm.Data["rsipProviderKind"]).To(Equal("ResourceSetInputProvider"))
	g.Expect(cm.Data["rsipProviderName"]).To(Equal("app-0"))
	g.Expect(cm.Data["rsipProviderNamespace"]).To(Equal(ns.Name))
	g.Expect(cm.Data["rsipFoo"]).To(Equal("app-0-foo"))
	g.Expect(cm.Data["rsipBaz"]).To(Equal("app-0-baz"))
}

func TestResourceSetReconciler_Impersonation(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	objDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: test
  namespace: "%[1]s"
spec:
  serviceAccountName: flux-operator
  resources:
    - apiVersion: v1
      kind: ConfigMap
      metadata:
        name: test
        namespace: "%[1]s"
`, ns.Name)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDef), obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the instance.
	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	r, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.Requeue).To(BeTrue())

	// Reconcile with missing service account.
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).To(HaveOccurred())

	// Check if the instance was installed.
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, result)
	g.Expect(conditions.GetReason(result, meta.ReadyCondition)).To(BeIdenticalTo(meta.ReconciliationFailedReason))

	// Create the service account and role binding.
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "flux-operator",
			Namespace: ns.Name,
		},
	}

	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "flux-operator",
			Namespace: ns.Name,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      "flux-operator",
				Namespace: ns.Name,
			},
		},
		RoleRef: rbacv1.RoleRef{
			Kind: "ClusterRole",
			Name: "cluster-admin",
		},
	}

	err = testClient.Create(ctx, sa)
	g.Expect(err).ToNot(HaveOccurred())
	err = testClient.Create(ctx, rb)
	g.Expect(err).ToNot(HaveOccurred())

	// Reconcile with existing service account.
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	// Check if the instance was installed.
	resultFinal := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), resultFinal)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, resultFinal)
	g.Expect(conditions.GetReason(resultFinal, meta.ReadyCondition)).To(BeIdenticalTo(meta.ReconciliationSucceededReason))

	// Delete the resource group.
	err = testClient.Delete(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.IsZero()).To(BeTrue())
}

func TestResourceSetReconciler_HistoryErrorTracking(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	// Start with a working ResourceSet
	objDefWorking := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: error-tracking-test
  namespace: "%[1]s"
spec:
  inputs:
    - tenant: team1
  resourcesTemplate: |
    apiVersion: v1
    kind: ServiceAccount
    metadata:
     name: << inputs.tenant >>-readonly
     namespace: << inputs.provider.namespace >>
`, ns.Name)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDefWorking), obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the instance.
	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	r, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(r.Requeue).To(BeTrue())

	// Reconcile the working ResourceSet.
	r, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	// Check if the ResourceSet was deployed successfully.
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, result)

	// Check if the ready condition is set to true.
	g.Expect(conditions.GetReason(result, meta.ReadyCondition)).To(BeIdenticalTo(meta.ReconciliationSucceededReason))

	// Check if the history has one successful entry.
	g.Expect(result.Status.History).To(HaveLen(1))
	g.Expect(result.Status.History[0].LastReconciledStatus).To(Equal(meta.ReconciliationSucceededReason))
	g.Expect(result.Status.History[0].Metadata).To(HaveKeyWithValue("resources", "1"))
	g.Expect(result.Status.History[0].Metadata).To(HaveKeyWithValue("inputs", "1"))

	// Update to cause a build error (invalid Go template function)
	resultP := result.DeepCopy()
	resultP.Spec.ResourcesTemplate = `
apiVersion: v1
kind: ServiceAccount
metadata:
  name: << invalidFunc inputs.tenant >>-readonly
  namespace: << inputs.provider.namespace >>`

	err = testClient.Patch(ctx, resultP, client.MergeFrom(result))
	g.Expect(err).ToNot(HaveOccurred())

	// Reconcile with build error
	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).To(HaveOccurred())
	g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())

	// Check the build error result.
	resultBuildError := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), resultBuildError)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, resultBuildError)

	// Check if the ready condition is set to false with build failed reason.
	g.Expect(conditions.IsStalled(resultBuildError)).To(BeTrue())
	g.Expect(conditions.GetReason(resultBuildError, meta.ReadyCondition)).To(BeIdenticalTo(meta.BuildFailedReason))

	// Check if the history has two entries - build error should be first (most recent)
	g.Expect(resultBuildError.Status.History).To(HaveLen(2))
	g.Expect(resultBuildError.Status.History[0].LastReconciledStatus).To(Equal(meta.BuildFailedReason))
	g.Expect(resultBuildError.Status.History[1].LastReconciledStatus).To(Equal(meta.ReconciliationSucceededReason))

	// Update to cause an apply error (non-existing kind)
	resultP2 := resultBuildError.DeepCopy()
	resultP2.Spec.ResourcesTemplate = `
apiVersion: example.com/v1
kind: NonExistentKind
metadata:
  name: << inputs.tenant >>-test
  namespace: << inputs.provider.namespace >>
spec:
  data: test`

	err = testClient.Patch(ctx, resultP2, client.MergeFrom(resultBuildError))
	g.Expect(err).ToNot(HaveOccurred())

	// Reconcile with apply error
	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).To(HaveOccurred())

	// Check the apply error result.
	resultApplyError := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), resultApplyError)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, resultApplyError)

	// Check if the ready condition is set to false with reconciliation failed reason.
	g.Expect(conditions.IsReady(resultApplyError)).To(BeFalse())
	g.Expect(conditions.GetReason(resultApplyError, meta.ReadyCondition)).To(BeIdenticalTo(meta.ReconciliationFailedReason))

	// Check if the history has three entries - apply error should be first (most recent)
	g.Expect(resultApplyError.Status.History).To(HaveLen(3))
	g.Expect(resultApplyError.Status.History[0].LastReconciledStatus).To(Equal(meta.ReconciliationFailedReason))
	g.Expect(resultApplyError.Status.History[1].LastReconciledStatus).To(Equal(meta.BuildFailedReason))
	g.Expect(resultApplyError.Status.History[2].LastReconciledStatus).To(Equal(meta.ReconciliationSucceededReason))

	// Update back to working spec to verify successful reconciliation gets added to history
	resultP3 := resultApplyError.DeepCopy()
	resultP3.Spec.ResourcesTemplate = `
apiVersion: v1
kind: ServiceAccount
metadata:
  name: << inputs.tenant >>-readonly
  namespace: << inputs.provider.namespace >>`

	err = testClient.Patch(ctx, resultP3, client.MergeFrom(resultApplyError))
	g.Expect(err).ToNot(HaveOccurred())

	// Reconcile with working spec
	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	// Check the final working result.
	resultFinal := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), resultFinal)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, resultFinal)

	// Check if the ready condition is set to true with reconciliation succeeded reason.
	g.Expect(conditions.IsReady(resultFinal)).To(BeTrue())
	g.Expect(conditions.GetReason(resultFinal, meta.ReadyCondition)).To(BeIdenticalTo(meta.ReconciliationSucceededReason))

	// Check if the history has three entries - working spec should move existing entry to front
	g.Expect(resultFinal.Status.History).To(HaveLen(3))
	g.Expect(resultFinal.Status.History[0].Digest).To(Equal(resultFinal.Status.LastAppliedRevision))
	g.Expect(resultFinal.Status.History[0].LastReconciledStatus).To(Equal(meta.ReconciliationSucceededReason))
	g.Expect(resultFinal.Status.History[0].TotalReconciliations).To(BeEquivalentTo(2))
	g.Expect(resultFinal.Status.History[1].LastReconciledStatus).To(Equal(meta.ReconciliationFailedReason))
	g.Expect(resultFinal.Status.History[1].TotalReconciliations).To(BeEquivalentTo(1))
	g.Expect(resultFinal.Status.History[2].LastReconciledStatus).To(Equal(meta.BuildFailedReason))
	g.Expect(resultFinal.Status.History[2].TotalReconciliations).To(BeEquivalentTo(1))

	// Clean up
	err = testClient.Delete(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())
}

func TestResourceSetReconciler_ReconcileDisabledOnLiveObject(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	objDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: test
  namespace: "%[1]s"
spec:
  resources:
    - apiVersion: v1
      kind: ConfigMap
      metadata:
        name: frozen
        namespace: "%[1]s"
      data:
        key: "from-template"
    - apiVersion: v1
      kind: ConfigMap
      metadata:
        name: tracked
        namespace: "%[1]s"
      data:
        key: "from-template"
`, ns.Name)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDef), obj)
	g.Expect(err).ToNot(HaveOccurred())

	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the resource set and apply the resources.
	for range 2 {
		_, err = reconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		g.Expect(err).ToNot(HaveOccurred())
	}

	frozenKey := client.ObjectKey{Namespace: ns.Name, Name: "frozen"}
	trackedKey := client.ObjectKey{Namespace: ns.Name, Name: "tracked"}

	frozen := &corev1.ConfigMap{}
	err = testClient.Get(ctx, frozenKey, frozen)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(frozen.Data).To(HaveKeyWithValue("key", "from-template"))

	tracked := &corev1.ConfigMap{}
	err = testClient.Get(ctx, trackedKey, tracked)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(tracked.Data).To(HaveKeyWithValue("key", "from-template"))

	// Change both resources outside of the ResourceSet and mark
	// only one of them with the reconcile disabled annotation.
	frozenP := frozen.DeepCopy()
	frozenP.SetAnnotations(map[string]string{
		fluxcdv1.ReconcileAnnotation: fluxcdv1.DisabledValue,
	})
	frozenP.Data["key"] = "manual-edit"
	err = testClient.Patch(ctx, frozenP, client.MergeFrom(frozen), client.FieldOwner("kubectl-edit"))
	g.Expect(err).ToNot(HaveOccurred())

	trackedP := tracked.DeepCopy()
	trackedP.Data["key"] = "manual-edit"
	err = testClient.Patch(ctx, trackedP, client.MergeFrom(tracked), client.FieldOwner("kubectl-edit"))
	g.Expect(err).ToNot(HaveOccurred())

	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	// Check that the annotated resource was skipped from apply,
	// with both the manual change and the annotation left in place.
	err = testClient.Get(ctx, frozenKey, frozen)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(frozen.Data).To(HaveKeyWithValue("key", "manual-edit"))
	g.Expect(frozen.Annotations).To(HaveKeyWithValue(fluxcdv1.ReconcileAnnotation, fluxcdv1.DisabledValue))

	// Check that the resources without the annotation are still
	// reconciled and their drift is corrected.
	err = testClient.Get(ctx, trackedKey, tracked)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(tracked.Data).To(HaveKeyWithValue("key", "from-template"))

	// Check that the skipped resource is kept in the inventory,
	// so that it is not subject to garbage collection.
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).ToNot(HaveOccurred())

	testutils.LogObjectStatus(t, result)
	g.Expect(result.Status.Inventory.Entries).To(ContainElement(
		fluxcdv1.ResourceRef{
			ID:      fmt.Sprintf("%s_frozen__ConfigMap", ns.Name),
			Version: "v1",
		},
	))

	// Remove the annotation from the live object and check that
	// the resource is reconciled again.
	frozenP = frozen.DeepCopy()
	frozenP.SetAnnotations(map[string]string{})
	err = testClient.Patch(ctx, frozenP, client.MergeFrom(frozen), client.FieldOwner("kubectl-edit"))
	g.Expect(err).ToNot(HaveOccurred())

	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	err = testClient.Get(ctx, frozenKey, frozen)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(frozen.Data).To(HaveKeyWithValue("key", "from-template"))
}

func TestResourceSetReconciler_ArtifactGeneratorExternalFinalizer(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	tenantNS := "tenant-finalizer"
	objDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  commonMetadata:
    labels:
      team: platform
    annotations:
      owner: platform
  resources:
    - apiVersion: v1
      kind: Namespace
      metadata:
        name: %[2]s
        annotations:
          source.extensions.fluxcd.io/externalFinalizer: self
`, ns.Name, tenantNS)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDef), obj)
	g.Expect(err).ToNot(HaveOccurred())

	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the instance.
	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	// Reconcile the resources.
	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(conditions.GetReason(result, meta.ReadyCondition)).To(BeIdenticalTo(meta.ReconciliationSucceededReason))

	resultNS := &corev1.Namespace{}
	err = testClient.Get(ctx, client.ObjectKey{Name: tenantNS}, resultNS)
	g.Expect(err).ToNot(HaveOccurred())

	expectedRef := fmt.Sprintf("%s/%s/%s/%s/%s",
		fluxcdv1.GroupVersion.String(), fluxcdv1.ResourceSetKind,
		ns.Name, result.Name, result.UID)
	g.Expect(resultNS.Annotations).To(HaveKeyWithValue(fluxcdv1.ArtifactGeneratorExternalFinalizerAnnotation, expectedRef))
	g.Expect(resultNS.Annotations).ToNot(HaveKey("owner"))

	// The namespace metadata is owned by the ArtifactGenerator, neither the
	// common metadata nor the ResourceSet owner labels are applied.
	g.Expect(resultNS.Labels).ToNot(HaveKey("team"))
	g.Expect(resultNS.Labels).ToNot(HaveKey("resourceset." + fluxcdv1.GroupVersion.Group + "/name"))
	g.Expect(resultNS.Labels).ToNot(HaveKey("resourceset." + fluxcdv1.GroupVersion.Group + "/namespace"))

	// Delete the ResourceSet and verify the namespace is retained and the
	// finalization is handed back to the ArtifactGenerator.
	err = testClient.Delete(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	err = testClient.Get(ctx, client.ObjectKey{Name: tenantNS}, resultNS)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(resultNS.DeletionTimestamp).To(BeNil())
	g.Expect(resultNS.Annotations).ToNot(HaveKey(fluxcdv1.ArtifactGeneratorExternalFinalizerAnnotation))
}

func TestResourceSetReconciler_ArtifactGeneratorExternalFinalizerMismatch(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	tenantNS := "tenant-finalizer-mismatch"
	objDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  resources:
    - apiVersion: v1
      kind: Namespace
      metadata:
        name: %[2]s
        annotations:
          source.extensions.fluxcd.io/externalFinalizer: self
`, ns.Name, tenantNS)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDef), obj)
	g.Expect(err).ToNot(HaveOccurred())

	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	for range 2 {
		_, err = reconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		g.Expect(err).ToNot(HaveOccurred())
	}

	resultNS := &corev1.Namespace{}
	err = testClient.Get(ctx, client.ObjectKey{Name: tenantNS}, resultNS)
	g.Expect(err).ToNot(HaveOccurred())

	// Simulate the namespace being handed over to another object.
	mismatchedRef := "fluxcd.controlplane.io/v1/ResourceSet/other/tenants/00000000-0000-0000-0000-000000000000"
	resultNS.Annotations[fluxcdv1.ArtifactGeneratorExternalFinalizerAnnotation] = mismatchedRef
	err = testClient.Update(ctx, resultNS)
	g.Expect(err).ToNot(HaveOccurred())

	// Deleting the ResourceSet must not remove an annotation owned by another object.
	err = testClient.Delete(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	err = testClient.Get(ctx, client.ObjectKey{Name: tenantNS}, resultNS)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(resultNS.Annotations).To(HaveKeyWithValue(
		fluxcdv1.ArtifactGeneratorExternalFinalizerAnnotation, mismatchedRef))
}

func TestResourceSetReconciler_ArtifactGeneratorExternalFinalizerMismatchPrune(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	tenantNS := "tenant-finalizer-mismatch-prune"
	objDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  resources:
    - apiVersion: v1
      kind: Namespace
      metadata:
        name: %[2]s
        annotations:
          source.extensions.fluxcd.io/externalFinalizer: self
`, ns.Name, tenantNS)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDef), obj)
	g.Expect(err).ToNot(HaveOccurred())

	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	for range 2 {
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
		g.Expect(err).ToNot(HaveOccurred())
	}

	resultNS := &corev1.Namespace{}
	err = testClient.Get(ctx, client.ObjectKey{Name: tenantNS}, resultNS)
	g.Expect(err).ToNot(HaveOccurred())

	// Simulate a namespace handed over to another object, including the
	// owner labels applied by older ResourceSet versions.
	ownerGroup := "resourceset." + fluxcdv1.GroupVersion.Group
	mismatchedRef := "fluxcd.controlplane.io/v1/ResourceSet/other/tenants/00000000-0000-0000-0000-000000000000"
	resultNS.Annotations[fluxcdv1.ArtifactGeneratorExternalFinalizerAnnotation] = mismatchedRef
	resultNS.Labels = map[string]string{
		ownerGroup + "/name":      obj.Name,
		ownerGroup + "/namespace": obj.Namespace,
	}
	err = testClient.Update(ctx, resultNS)
	g.Expect(err).ToNot(HaveOccurred())

	// Remove the namespace from the rendered manifests. The annotation
	// references another object, so the stale namespace must not be deleted.
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).ToNot(HaveOccurred())
	result.Spec.Resources = nil
	result.Spec.ResourcesTemplate = fmt.Sprintf(`
apiVersion: v1
kind: ConfigMap
metadata:
  name: keep
  namespace: %s
`, ns.Name)
	err = testClient.Update(ctx, result)
	g.Expect(err).ToNot(HaveOccurred())

	_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
	g.Expect(err).ToNot(HaveOccurred())

	err = testClient.Get(ctx, client.ObjectKey{Name: tenantNS}, resultNS)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(resultNS.DeletionTimestamp).To(BeNil())
	g.Expect(resultNS.Annotations).To(HaveKeyWithValue(
		fluxcdv1.ArtifactGeneratorExternalFinalizerAnnotation, mismatchedRef))
}

func TestResourceSetReconciler_ArtifactGeneratorExternalFinalizerPrune(t *testing.T) {
	g := NewWithT(t)
	reconciler := getResourceSetReconciler(t)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ns, err := testEnv.CreateNamespace(ctx, "test")
	g.Expect(err).ToNot(HaveOccurred())

	tenantNS := "tenant-finalizer-prune"
	objDef := fmt.Sprintf(`
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: tenants
  namespace: "%[1]s"
spec:
  resources:
    - apiVersion: v1
      kind: Namespace
      metadata:
        name: %[2]s
        annotations:
          source.extensions.fluxcd.io/externalFinalizer: self
`, ns.Name, tenantNS)

	obj := &fluxcdv1.ResourceSet{}
	err = yaml.Unmarshal([]byte(objDef), obj)
	g.Expect(err).ToNot(HaveOccurred())

	err = testEnv.Create(ctx, obj)
	g.Expect(err).ToNot(HaveOccurred())

	// Initialize the instance and reconcile its resources.
	for range 2 {
		_, err = reconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		g.Expect(err).ToNot(HaveOccurred())
	}

	resultNS := &corev1.Namespace{}
	err = testClient.Get(ctx, client.ObjectKey{Name: tenantNS}, resultNS)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(resultNS.GetAnnotations()).To(HaveKey(fluxcdv1.ArtifactGeneratorExternalFinalizerAnnotation))

	// Remove the namespace from the rendered manifests and verify it is
	// garbage collected during reconciliation.
	result := &fluxcdv1.ResourceSet{}
	err = testClient.Get(ctx, client.ObjectKeyFromObject(obj), result)
	g.Expect(err).ToNot(HaveOccurred())
	result.Spec.Resources = nil
	result.Spec.ResourcesTemplate = fmt.Sprintf(`
apiVersion: v1
kind: ConfigMap
metadata:
  name: keep
  namespace: %s
`, ns.Name)
	err = testClient.Update(ctx, result)
	g.Expect(err).ToNot(HaveOccurred())

	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKeyFromObject(obj),
	})
	g.Expect(err).ToNot(HaveOccurred())

	err = testClient.Get(ctx, client.ObjectKey{Name: tenantNS}, resultNS)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(resultNS.DeletionTimestamp).ToNot(BeNil())
}

func getResourceSetReconciler(t *testing.T) *ResourceSetReconciler {
	tmpDir := t.TempDir()
	err := os.WriteFile(fmt.Sprintf("%s/kubeconfig", tmpDir), testKubeConfig, 0644)
	if err != nil {
		panic(fmt.Sprintf("failed to create the testenv-admin user kubeconfig: %v", err))
	}

	// Set the kubeconfig environment variable for the impersonator.
	t.Setenv("KUBECONFIG", fmt.Sprintf("%s/kubeconfig", tmpDir))

	// Disable notifications for the tests as no pod is running.
	// This is required to avoid the 30s retry loop performed by the HTTP client.
	t.Setenv("NOTIFICATIONS_DISABLED", "yes")

	return &ResourceSetReconciler{
		Client:            testClient,
		APIReader:         testClient,
		Scheme:            NewTestScheme(),
		StatusManager:     controllerName,
		EventRecorder:     testEnv.GetEventRecorderFor(controllerName),
		RequeueDependency: 5 * time.Second,
	}
}
