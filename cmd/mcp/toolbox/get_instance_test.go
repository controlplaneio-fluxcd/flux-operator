// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	cli "k8s.io/cli-runtime/pkg/genericclioptions"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/k8s"
)

func TestManager_HandleGetFluxInstance(t *testing.T) {
	configFile := "testdata/kubeconfig.yaml"
	t.Setenv("KUBECONFIG", configFile)

	m := &Manager{
		kubeconfig: k8s.NewKubeConfig(),
		kubeClient: k8s.NewClientFactory(cli.NewConfigFlags(false)),
		timeout:    time.Second,
	}

	request := &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{
			Name: "get_flux_instance",
		},
	}

	tests := []struct {
		testName string
		matchErr string
	}{
		{
			testName: "fails with invalid kubeconfig",
			matchErr: "Failed to get Kubernetes client",
		},
	}

	for _, test := range tests {
		t.Run(test.testName, func(t *testing.T) {
			g := NewWithT(t)

			result, content, err := m.HandleGetFluxInstance(context.Background(), request, struct{}{})
			g.Expect(err).ToNot(HaveOccurred())
			textContent, ok := result.Content[0].(*mcp.TextContent)
			g.Expect(ok).To(BeTrue())

			g.Expect(result.IsError).To(BeTrue())
			g.Expect(textContent.Text).To(ContainSubstring(test.matchErr))
			_ = content
		})
	}
}

// TestManager_HandleGetFluxInstance_ListResults checks empty, partial, and failed list results.
func TestManager_HandleGetFluxInstance_ListResults(t *testing.T) {
	instanceKind, reportKind := fluxcdv1.FluxInstanceKind, fluxcdv1.FluxReportKind
	instanceMissing := &meta.NoKindMatchError{GroupKind: fluxcdv1.GroupVersion.WithKind(instanceKind).GroupKind()}
	reportMissing := &meta.NoKindMatchError{GroupKind: fluxcdv1.GroupVersion.WithKind(reportKind).GroupKind()}
	instanceForbidden := apierrors.NewForbidden(fluxcdv1.GroupVersion.WithResource("fluxinstances").GroupResource(), "", errors.New("list denied"))
	reportForbidden := apierrors.NewForbidden(fluxcdv1.GroupVersion.WithResource("fluxreports").GroupResource(), "", errors.New("list denied"))
	objectMeta := metav1.ObjectMeta{Name: "flux", Namespace: "flux-system"}
	instance := &fluxcdv1.FluxInstance{ObjectMeta: objectMeta}
	report := &fluxcdv1.FluxReport{ObjectMeta: objectMeta}
	tests := []struct {
		name       string
		objects    []ctrlclient.Object
		listErrors map[string]error
		isError    bool
		text       types.GomegaMatcher
	}{
		{
			name:       "both kinds not served",
			listErrors: map[string]error{instanceKind: instanceMissing, reportKind: reportMissing},
			text:       Equal("No Flux instance found"),
		},
		{name: "both empty", text: Equal("No Flux instance found")},
		{
			name:       "instance found and report kind not served",
			objects:    []ctrlclient.Object{instance},
			listErrors: map[string]error{reportKind: reportMissing},
			text:       And(HavePrefix("---\n"), ContainSubstring("kind: FluxInstance")),
		},
		{
			name:       "report only",
			objects:    []ctrlclient.Object{report},
			listErrors: map[string]error{instanceKind: instanceMissing},
			text:       And(HavePrefix("---\n"), ContainSubstring("kind: FluxReport")),
		},
		{
			name:       "instance found and report list forbidden",
			objects:    []ctrlclient.Object{instance},
			listErrors: map[string]error{reportKind: reportForbidden},
			text:       And(HavePrefix("---\n"), ContainSubstring("kind: FluxInstance"), HaveSuffix("\n# FluxReport: list forbidden\n")),
		},
		{
			name:       "instance not served and report list forbidden",
			listErrors: map[string]error{instanceKind: instanceMissing, reportKind: reportForbidden},
			isError:    true,
			text:       And(HavePrefix("Failed to determine the Flux status"), HaveSuffix(reportForbidden.Error())),
		},
		{
			name:       "both lists forbidden",
			listErrors: map[string]error{instanceKind: instanceForbidden, reportKind: reportForbidden},
			isError:    true,
			text:       And(HavePrefix("Failed to determine the Flux status"), HaveSuffix(instanceForbidden.Error())),
		},
		{
			name:       "instance found and report list times out",
			objects:    []ctrlclient.Object{instance},
			listErrors: map[string]error{reportKind: context.DeadlineExceeded},
			isError:    true,
			text:       And(HavePrefix("Failed to determine the Flux status"), HaveSuffix(context.DeadlineExceeded.Error())),
		},
	}
	m := &Manager{kubeClient: k8s.NewClientFactory(cli.NewConfigFlags(false)), timeout: time.Second}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := newListTestContext(t, tt.objects, tt.listErrors)
			result, _, err := m.HandleGetFluxInstance(ctx, &mcp.CallToolRequest{}, struct{}{})
			g.Expect(err).NotTo(HaveOccurred())
			text, ok := result.Content[0].(*mcp.TextContent)
			g.Expect(ok).To(BeTrue())
			g.Expect(result.IsError).To(Equal(tt.isError), text.Text)
			g.Expect(text.Text).To(tt.text)
		})
	}
}
