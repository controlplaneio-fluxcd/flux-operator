// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	cli "k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/rest"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/k8s"
)

func TestManager_HandleGetKubernetesResources(t *testing.T) {
	configFile := "testdata/kubeconfig.yaml"
	t.Setenv("KUBECONFIG", configFile)

	m := &Manager{
		kubeconfig: k8s.NewKubeConfig(),
		kubeClient: k8s.NewClientFactory(cli.NewConfigFlags(false)),
		timeout:    time.Second,
	}

	request := &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{
			Name: "get_kubernetes_resources",
		},
	}

	tests := []struct {
		testName  string
		arguments map[string]any
		matchErr  string
	}{
		{
			testName: "fails without apiVersion",
			arguments: map[string]any{
				"name": "test",
			},
			matchErr: "apiVersion is required",
		},
		{
			testName: "fails without kind",
			arguments: map[string]any{
				"apiVersion": "v1",
				"name":       "test",
			},
			matchErr: "kind is required",
		},
		{
			testName: "fails with empty field path",
			arguments: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"fields":     []string{"spec", " "},
			},
			matchErr: "Invalid fields: field path must not be empty",
		},
		{
			testName: "fails with invalid field path",
			arguments: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"fields":     []string{"{.spec"},
			},
			matchErr: "Invalid fields: invalid field path",
		},
		{
			testName: "fails with invalid kubeconfig",
			arguments: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
			},
			matchErr: "Failed to get Kubernetes client",
		},
	}

	for _, test := range tests {
		t.Run(test.testName, func(t *testing.T) {
			g := NewWithT(t)
			argsJSON, _ := json.Marshal(test.arguments)
			request.Params.Arguments = argsJSON

			var input getKubernetesResourcesInput
			err := json.Unmarshal(request.Params.Arguments, &input)
			g.Expect(err).ToNot(HaveOccurred())
			result, content, err := m.HandleGetKubernetesResources(context.Background(), request, input)
			g.Expect(err).ToNot(HaveOccurred())
			textContent, ok := result.Content[0].(*mcp.TextContent)
			g.Expect(ok).To(BeTrue())

			g.Expect(result.IsError).To(BeTrue())
			g.Expect(textContent.Text).To(ContainSubstring(test.matchErr))
			_ = content
		})
	}
}

// TestManager_HandleGetKubernetesResources_ListResults checks the tool's text and error flag for primary list outcomes.
func TestManager_HandleGetKubernetesResources_ListResults(t *testing.T) {
	gvk := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	noMatch := &meta.NoKindMatchError{GroupKind: gvk.GroupKind()}
	tests := []struct {
		name    string
		objects []ctrlclient.Object
		listErr error
		text    types.GomegaMatcher
	}{
		{name: "empty list", text: Equal("No resources found")},
		{
			name:    "objects found",
			objects: []ctrlclient.Object{&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "settings", Namespace: "default"}}},
			text:    And(HavePrefix("---\n"), ContainSubstring("kind: ConfigMap"), ContainSubstring("name: settings")),
		},
		{
			name: "kind not served", listErr: noMatch,
			text: And(HavePrefix("Failed to export resources"), HaveSuffix(noMatch.Error())),
		},
		{
			name: "list timeout", listErr: context.DeadlineExceeded,
			text: And(HavePrefix("Failed to export resources"), HaveSuffix(context.DeadlineExceeded.Error())),
		},
	}
	m := &Manager{kubeClient: k8s.NewClientFactory(cli.NewConfigFlags(false)), timeout: time.Second}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := newListTestContext(t, tt.objects, map[string]error{gvk.Kind: tt.listErr})
			result, _, err := m.HandleGetKubernetesResources(ctx, &mcp.CallToolRequest{}, getKubernetesResourcesInput{APIVersion: "v1", Kind: gvk.Kind})
			g.Expect(err).NotTo(HaveOccurred())
			text, ok := result.Content[0].(*mcp.TextContent)
			g.Expect(ok).To(BeTrue())
			g.Expect(result.IsError).To(Equal(tt.listErr != nil), text.Text)
			g.Expect(text.Text).To(tt.text)
		})
	}
}

// newListTestContext injects a fake client that can fail list requests for individual kinds.
func newListTestContext(t *testing.T, objects []ctrlclient.Object, listErrors map[string]error) context.Context {
	t.Helper()
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(fluxcdv1.AddToScheme(scheme)).To(Succeed())
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion, fluxcdv1.GroupVersion})
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
				if err := listErrors[list.GetObjectKind().GroupVersionKind().Kind]; err != nil {
					return err
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	return k8s.NewClient(fakeClient, &rest.Config{}, mapper).IntoContext(t.Context())
}
