// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
)

const (
	// ToolGetFluxInstance is the name of the get_flux_instance tool.
	ToolGetFluxInstance = "get_flux_instance"
)

func init() {
	systemTools[ToolGetFluxInstance] = systemTool{
		readOnly:  true,
		inCluster: true,
	}
}

// HandleGetFluxInstance returns the FluxInstance and FluxReport, skipping kinds the cluster does not serve.
// It appends a YAML comment for each forbidden kind when resources are found.
// With no resources, it returns the first forbidden error or a normal empty-result message.
// Other list failures return an error immediately.
func (m *Manager) HandleGetFluxInstance(ctx context.Context, request *mcp.CallToolRequest, input struct{}) (*mcp.CallToolResult, any, error) {
	if err := CheckScopes(ctx, ToolGetFluxInstance, m.readOnly); err != nil {
		return NewToolResultError(err.Error())
	}

	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()

	kubeClient, err := m.kubeClient.GetClient(ctx)
	if err != nil {
		return NewToolResultErrorFromErr("Failed to get Kubernetes client", err)
	}

	var result strings.Builder
	var forbiddenKinds []string
	var firstForbidden error
	for _, kind := range []string{fluxcdv1.FluxInstanceKind, fluxcdv1.FluxReportKind} {
		gvk := fluxcdv1.GroupVersion.WithKind(kind)
		output, err := kubeClient.Export(ctx, []schema.GroupVersionKind{gvk}, "", "", "", 1, true, nil)
		if meta.IsNoMatchError(err) {
			continue
		}
		if apierrors.IsForbidden(err) {
			if firstForbidden == nil {
				firstForbidden = err
			}
			forbiddenKinds = append(forbiddenKinds, kind)
			continue
		}
		if err != nil {
			return NewToolResultErrorFromErr("Failed to determine the Flux status", err)
		}
		result.WriteString(output)
	}

	if result.Len() == 0 {
		if firstForbidden != nil {
			return NewToolResultErrorFromErr("Failed to determine the Flux status", firstForbidden)
		}
		return NewToolResultText("No Flux instance found")
	}

	for _, kind := range forbiddenKinds {
		if !strings.HasSuffix(result.String(), "\n") {
			result.WriteByte('\n')
		}
		result.WriteString("# " + kind + ": list forbidden\n")
	}
	return NewToolResultText(result.String())
}
