// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spiffe/go-spiffe/v2/mtls"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/k8s"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/artifact"
)

// systemTool defines registration availability and MCP behavioral annotations for a system tool.
// All tools register these properties in init functions so RegisterTools can select tools and
// addTool can advertise their behavior. inCluster permits registration in a pod;
// clusterOnly excludes local registration. Read-only tools are always idempotent.
type systemTool struct {
	readOnly    bool
	inCluster   bool
	clusterOnly bool
	destructive bool
	idempotent  bool
}

var (
	systemTools = map[string]systemTool{}
)

// artifactConcurrency is the number of artifact tool calls that fetch and
// unpack archives at the same time; other calls wait for a free slot.
const artifactConcurrency = 2

// Manager manages Kubernetes configurations and operations,
// providing MCP tools for context handling and resource management.
type Manager struct {
	artifactFetcher   *artifact.Fetcher
	artifactTLSSource mtls.Source
	artifactClient    ctrlclient.Client
	artifactSlots     chan struct{}
	kubeconfig        *k8s.KubeConfig
	kubeClient        *k8s.ClientFactory
	timeout           time.Duration
	maskSecrets       bool
	readOnly          bool
	localFiles        bool
}

// ManagerOption configures a Manager.
type ManagerOption func(*Manager)

// WithArtifactTLSSource sets the SPIFFE Workload API source used to fetch
// artifacts with mTLS when the FluxInstance applies it.
func WithArtifactTLSSource(source mtls.Source) ManagerOption {
	return func(m *Manager) {
		m.artifactTLSSource = source
	}
}

// WithArtifactClient sets the client used to resolve the SPIFFE peers of the
// artifact servers from the FluxInstance.
func WithArtifactClient(client ctrlclient.Client) ManagerOption {
	return func(m *Manager) {
		m.artifactClient = client
	}
}

// NewManager initializes and returns a new Manager instance
// with the provided configuration and settings.
func NewManager(kubeClient *k8s.ClientFactory, timeout time.Duration,
	maskSecrets bool, readOnly bool, localFiles bool, opts ...ManagerOption) *Manager {

	m := &Manager{
		artifactSlots: make(chan struct{}, artifactConcurrency),
		kubeconfig:    k8s.NewKubeConfig(),
		kubeClient:    kubeClient,
		timeout:       timeout,
		maskSecrets:   maskSecrets,
		readOnly:      readOnly,
		localFiles:    localFiles,
	}
	for _, opt := range opts {
		opt(m)
	}
	m.artifactFetcher = artifact.NewFetcher(artifact.NewHTTPClient(timeout), m.artifactTLSSource, m.artifactClient)
	return m
}

// acquireArtifactSlot waits for capacity and returns the release function.
// Managers constructed without a slot channel do not limit concurrency.
func (m *Manager) acquireArtifactSlot(ctx context.Context) (func(), error) {
	if m.artifactSlots == nil {
		return func() {}, ctx.Err()
	}
	select {
	case m.artifactSlots <- struct{}{}:
		return func() { <-m.artifactSlots }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for a free artifact slot: %w", ctx.Err())
	}
}

// toolRecorder records the tools added to the MCP server.
type toolRecorder struct {
	tools []string
}

// addTool adds a tool to the MCP server and records it.
// InputSchema is inferred before registration so it can be normalized before
// the server stores its copy of the tool. When annotations are unset, addTool
// derives read-only, destructive, and idempotent hints from systemTools.
func addTool[In, Out any](s *mcp.Server, r *toolRecorder, t *mcp.Tool, h mcp.ToolHandlerFor[In, Out]) {
	if t.InputSchema == nil {
		inputType := reflect.TypeFor[In]()
		if inputType == reflect.TypeFor[any]() {
			t.InputSchema = &jsonschema.Schema{Type: "object"}
		} else {
			schema, err := jsonschema.ForType(inputType, &jsonschema.ForOptions{})
			if err != nil {
				panic(fmt.Sprintf("AddTool: tool %q: input schema: %v", t.Name, err))
			}
			t.InputSchema = schema
		}
	}
	if schema, ok := t.InputSchema.(*jsonschema.Schema); ok && schema.Properties == nil {
		schema.Properties = map[string]*jsonschema.Schema{}
	}
	if t.Annotations == nil {
		st := systemTools[t.Name]
		t.Annotations = &mcp.ToolAnnotations{
			ReadOnlyHint:   st.readOnly,
			IdempotentHint: st.readOnly || st.idempotent,
		}
		if !st.readOnly {
			t.Annotations.DestructiveHint = &st.destructive
		}
	}
	mcp.AddTool(s, t, h)
	r.tools = append(r.tools, t.Name)
}

// RegisterTools registers tools with mode-specific schemas and returns the registered tool names.
func (m *Manager) RegisterTools(server *mcp.Server, inCluster bool) []string {
	var recorder toolRecorder
	if m.shouldRegisterTool(ToolInstallFluxInstance, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolInstallFluxInstance,
				Description: "Installs Flux Operator and a Flux instance on the cluster from a manifest URL.",
			},
			m.HandleInstallFluxInstance,
		)
	}
	if m.shouldRegisterTool(ToolGetFluxInstance, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolGetFluxInstance,
				Description: "Retrieves the Flux installation report with controllers, CRDs and their reconciliation status.",
			},
			m.HandleGetFluxInstance,
		)
	}
	if m.shouldRegisterTool(ToolGetKubernetesAPIVersions, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolGetKubernetesAPIVersions,
				Description: "Returns the last stored API version for each CRD kind on the cluster.",
			},
			m.HandleGetAPIVersions,
		)
	}
	if m.shouldRegisterTool(ToolGetKubernetesLogs, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolGetKubernetesLogs,
				Description: "Retrieves logs from a Pod, Deployment, StatefulSet, DaemonSet, CronJob or Job.",
			},
			m.HandleGetKubernetesLogs,
		)
	}
	if m.shouldRegisterTool(ToolGetKubernetesEvents, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolGetKubernetesEvents,
				Description: "Retrieves Kubernetes events, optionally filtered by namespace, involved object, type, time window and regex.",
			},
			m.HandleGetKubernetesEvents,
		)
	}
	if m.shouldRegisterTool(ToolGetKubernetesMetrics, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolGetKubernetesMetrics,
				Description: "Retrieves CPU and memory usage of pods.",
			},
			m.HandleGetKubernetesMetrics,
		)
	}
	if m.shouldRegisterTool(ToolGetKubernetesResources, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolGetKubernetesResources,
				Description: "Retrieves Kubernetes resources from the cluster.",
			},
			m.HandleGetKubernetesResources,
		)
	}
	if m.shouldRegisterTool(ToolTraceKubernetesResource, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolTraceKubernetesResource,
				Description: "Traces a Kubernetes resource up the GitOps delivery pipeline to the Flux objects managing it and their source.",
			},
			m.HandleTraceKubernetesResource,
		)
	}
	if m.shouldRegisterTool(ToolListFluxArtifactFiles, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolListFluxArtifactFiles,
				Description: "Lists files and directories in the artifact of a Flux source, or of the source a Kustomization or HelmRelease consumes. Returns source metadata, artifact revision and root-relative entry paths ready to pass to read_flux_artifact_files.",
			},
			m.HandleListFluxArtifactFiles,
		)
	}
	if m.shouldRegisterTool(ToolReadFluxArtifactFiles, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolReadFluxArtifactFiles,
				Description: "Reads or searches files in the artifact of a Flux source, or of the source a Kustomization or HelmRelease consumes. Whole files return content; start_line/end_line returns excerpt and grep returns matches with synthetic line-number prefixes (<line>: or <line>- and a tab, with -- between grep groups) that are not part of the file. Output is capped at ~32 KiB per call: a truncated file with more left reports nextStartLine (repeat the call on that path alone with start_line set to it, at the same artifact revision), and files that do not fit are listed in omitted.",
			},
			m.HandleReadFluxArtifactFiles,
		)
	}
	if m.shouldRegisterTool(ToolQueryFluxArtifactCSV, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolQueryFluxArtifactCSV,
				Description: "Filters, groups, counts and sorts the rows of CSV files in the artifact of a Flux source, or of the source a Kustomization or HelmRelease consumes. Returns the rows as CSV with a header line, with rowsMatched (rows that meet where) and rowsTotal (rows or groups before limit and offset). Output is capped at ~32 KiB per call: a truncated answer reports nextOffset (repeat the call with offset set to it, at the same artifact revision).",
				InputSchema: queryFluxArtifactCSVSchema(),
			},
			m.HandleQueryFluxArtifactCSV,
		)
	}
	if m.shouldRegisterTool(ToolSearchFluxDocs, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolSearchFluxDocs,
				Description: "Searches the Flux Operator and Flux CRD documentation, returning the most relevant sections with their path and line range. Query with 2-5 keywords naming the kind and field (e.g. HelmRelease valuesFrom, CEL expression), not a question. Pages are published at https://fluxoperator.dev{path}/.",
			},
			m.HandleSearchFluxDocs,
		)
	}
	if m.shouldRegisterTool(ToolReadFluxDoc, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolReadFluxDoc,
				Description: "Reads a Flux Operator documentation page as markdown. Use the path from search_flux_docs results. Long pages should be read in slices: pass heading to jump to a section, or offset and limit to page; the response reports the next offset. Output is capped at 30KB per call.",
			},
			m.HandleReadFluxDoc,
		)
	}
	if m.shouldRegisterTool(ToolDiffKubernetesManifest, inCluster) {
		tool := &mcp.Tool{
			Name:        ToolDiffKubernetesManifest,
			Description: "Diffs a Kubernetes YAML manifest against the cluster using a server-side apply dry-run.",
		}
		if !m.localFiles {
			inputType := reflect.TypeFor[diffKubernetesManifestInput]()
			schema, err := jsonschema.ForType(inputType, &jsonschema.ForOptions{})
			if err != nil {
				panic(fmt.Sprintf("AddTool: tool %q: input schema: %v", tool.Name, err))
			}
			delete(schema.Properties, "yaml_path")
			schema.Required = append(schema.Required, "yaml_content")
			tool.InputSchema = schema
		}
		addTool(server, &recorder, tool, m.HandleDiffKubernetesManifest)
	}
	if m.shouldRegisterTool(ToolApplyKubernetesManifest, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolApplyKubernetesManifest,
				Description: "Applies a Kubernetes YAML manifest on the cluster.",
			},
			m.HandleApplyKubernetesManifest,
		)
	}
	if m.shouldRegisterTool(ToolPatchKubernetesResource, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolPatchKubernetesResource,
				Description: "Patches a Kubernetes resource on the cluster with a merge, JSON or strategic merge patch.",
			},
			m.HandlePatchKubernetesResource,
		)
	}
	if m.shouldRegisterTool(ToolDeleteKubernetesResource, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolDeleteKubernetesResource,
				Description: "Deletes a Kubernetes resource from the cluster.",
			},
			m.HandleDeleteKubernetesResource,
		)
	}
	if m.shouldRegisterTool(ToolReconcileFluxResource, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolReconcileFluxResource,
				Description: "Reconciles a Flux resource by triggering an on-demand reconciliation, optionally reconciling its source first.",
			},
			m.HandleReconcileResource,
		)
	}
	if m.shouldRegisterTool(ToolSuspendFluxReconciliation, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolSuspendFluxReconciliation,
				Description: "Suspends reconciliation for a Flux resource.",
			},
			m.HandleSuspendReconciliation,
		)
	}
	if m.shouldRegisterTool(ToolResumeFluxReconciliation, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolResumeFluxReconciliation,
				Description: "Resumes reconciliation for a Flux resource.",
			},
			m.HandleResumeReconciliation,
		)
	}
	if m.shouldRegisterTool(ToolGetKubeConfigContexts, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolGetKubeConfigContexts,
				Description: "Retrieves the cluster names and contexts found in the kubeconfig.",
			},
			m.HandleGetKubeconfigContexts,
		)
	}
	if m.shouldRegisterTool(ToolSetKubeConfigContext, inCluster) {
		addTool(server, &recorder,
			&mcp.Tool{
				Name:        ToolSetKubeConfigContext,
				Description: "Sets the current kubeconfig context.",
			},
			m.HandleSetKubeconfigContext,
		)
	}
	return recorder.tools
}

// shouldRegisterTool checks if the tool is registered in all the global maps
// and if it should be registered based on the Manager settings and environment.
func (m *Manager) shouldRegisterTool(tool string, inCluster bool) bool {
	// Ensure tool has systemTools entry.
	t, ok := systemTools[tool]
	if !ok {
		panic(fmt.Sprintf("tool %s not registered in systemTools", tool))
	}

	// Ensure tool has also scopesPerTool entry.
	if _, ok := scopesPerTool[tool]; !ok {
		panic(fmt.Sprintf("tool %s not registered in scopesPerTool", tool))
	}

	// Check if should register tool.
	if (inCluster && !t.inCluster) || (!inCluster && t.clusterOnly) {
		return false
	}
	if m.readOnly && !t.readOnly {
		return false
	}
	return true
}
