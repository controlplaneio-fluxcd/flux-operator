// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/k8s"
)

const (
	// ToolTraceKubernetesResource is the name of the trace_kubernetes_resource tool.
	ToolTraceKubernetesResource = "trace_kubernetes_resource"
)

func init() {
	systemTools[ToolTraceKubernetesResource] = systemTool{
		readOnly:  true,
		inCluster: true,
	}
}

// traceKubernetesResourceInput defines the input parameters for tracing a Kubernetes resource.
type traceKubernetesResourceInput struct {
	APIVersion string `json:"apiVersion" jsonschema:"apiVersion of the resource, e.g. v1 or apps/v1. For custom resources, use get_kubernetes_api_versions when unknown."`
	Kind       string `json:"kind" jsonschema:"Kind of the resource."`
	Name       string `json:"name" jsonschema:"Name of the resource."`
	Namespace  string `json:"namespace,omitempty" jsonschema:"Namespace of the resource; omit for cluster-scoped resources."`
}

// HandleTraceKubernetesResource is the handler function for the trace_kubernetes_resource tool.
func (m *Manager) HandleTraceKubernetesResource(ctx context.Context, request *mcp.CallToolRequest, input traceKubernetesResourceInput) (*mcp.CallToolResult, any, error) {
	if err := CheckScopes(ctx, ToolTraceKubernetesResource, m.readOnly); err != nil {
		return NewToolResultError(err.Error())
	}

	if input.APIVersion == "" {
		return NewToolResultError("apiVersion is required")
	}
	if input.Kind == "" {
		return NewToolResultError("kind is required")
	}
	if input.Name == "" {
		return NewToolResultError("name is required")
	}

	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()

	kubeClient, err := m.kubeClient.GetClient(ctx)
	if err != nil {
		return NewToolResultErrorFromErr("Failed to get Kubernetes client", err)
	}

	result, err := kubeClient.Trace(ctx, k8s.TraceOptions{
		APIVersion: input.APIVersion,
		Kind:       input.Kind,
		Name:       input.Name,
		Namespace:  input.Namespace,
	})
	if err != nil {
		return NewToolResultError(err.Error())
	}

	return NewToolResultYAML(result)
}
