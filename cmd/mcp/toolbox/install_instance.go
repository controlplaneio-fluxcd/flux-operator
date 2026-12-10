// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	ssautil "github.com/fluxcd/pkg/ssa/utils"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/install"
)

var (
	resolveMCPInstallArtifact  = install.ResolveArtifactURL
	downloadMCPInstallArtifact = install.DownloadFileFromArtifact
)

const (
	// ToolInstallFluxInstance is the name of the install_flux_instance tool.
	ToolInstallFluxInstance = "install_flux_instance"
)

func init() {
	systemTools[ToolInstallFluxInstance] = systemTool{
		readOnly:    false,
		inCluster:   true,
		destructive: false,
		idempotent:  true,
	}
}

// installFluxInstanceInput defines the input parameters for installing Flux instance.
type installFluxInstanceInput struct {
	InstanceURL string `json:"instance_url" jsonschema:"The URL pointing to the Flux Instance manifest file."`
	Timeout     string `json:"timeout,omitempty" jsonschema:"Installation timeout as a Go duration, e.g. 10m. Defaults to 5m; shorter durations are raised to 5m."`
}

// HandleInstallFluxInstance is the handler function for the install_flux_instance tool.
func (m *Manager) HandleInstallFluxInstance(ctx context.Context, request *mcp.CallToolRequest, input installFluxInstanceInput) (*mcp.CallToolResult, any, error) {
	if err := CheckScopes(ctx, ToolInstallFluxInstance, m.readOnly); err != nil {
		return NewToolResultError(err.Error())
	}
	now := time.Now()
	if input.InstanceURL == "" {
		return NewToolResultError("The instance URL cannot be empty")
	}

	timeoutStr := input.Timeout
	if timeoutStr == "" {
		timeoutStr = "5m"
	}
	timeout, err := time.ParseDuration(timeoutStr)
	if err != nil {
		return NewToolResultError("The timeout is not a valid duration")
	}
	if timeout < 5*time.Minute {
		timeout = 5 * time.Minute
	}
	waitTimeout := timeout - 30*time.Second

	// TODO: stream logs back to the MCP client while the installation is in progress.
	installLog := strings.Builder{}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Step 1: Download the Flux instance manifest and operator manifests

	instance, err := m.fetchInstanceManifest(ctx, input.InstanceURL)
	if err != nil {
		return NewToolResultErrorFromErr("failed to fetch instance manifest", err)
	}

	operatorObjects, err := m.fetchOperatorManifest(ctx, instance)
	if err != nil {
		return NewToolResultErrorFromErr("failed to fetch operator manifest", err)
	}
	fmt.Fprintf(&installLog, "Artifact download completed in %s\n", time.Since(now).Round(time.Second))

	// Step 2: Create installer

	kubeClient, err := m.kubeClient.GetClient(ctx)
	if err != nil {
		return NewToolResultErrorFromErr("failed to get Kubernetes client", err)
	}

	installer, err := install.NewInstaller(ctx, kubeClient.GetConfig(),
		install.WithArtifactURL(operatorArtifactURL(instance)))
	if err != nil {
		return NewToolResultErrorFromErr("failed to create installer", err)
	}

	// Step 3: Install or upgrade the Flux Operator

	isInstalled, err := installer.IsInstalled(ctx)
	if err != nil {
		return NewToolResultErrorFromErr("failed prerequisites", err)
	}
	if !isInstalled {
		installLog.WriteString("Installing Flux Operator...\n")
	} else {
		installLog.WriteString("Upgrading Flux Operator...\n")
	}
	multitenant := instance.Spec.Cluster != nil && instance.Spec.Cluster.Multitenant
	cs, err := installer.ApplyOperator(ctx, operatorObjects, multitenant)
	if err != nil {
		return NewToolResultErrorFromErr("failed to install the operator", err)
	}
	installLog.WriteString(cs.String())
	installLog.WriteString("\n")
	if err := installer.WaitFor(ctx, cs, waitTimeout); err != nil {
		return NewToolResultErrorFromErr("failed to wait for the operator", err)
	}
	installLog.WriteString("Flux Operator is ready.\n")

	// Step 4: Install or upgrade the Flux instance

	installLog.WriteString("Installing Flux Instance...\n")
	cs, err = installer.ApplyInstance(ctx, instance)
	if err != nil {
		return NewToolResultErrorFromErr("failed to install instance", err)
	}
	installLog.WriteString(cs.String())
	installLog.WriteString("\n")
	if err := installer.WaitFor(ctx, cs, waitTimeout-30*time.Second); err != nil {
		return NewToolResultErrorFromErr("failed to wait for the instance", err)
	}

	// Step 5: Configure automatic updates

	installLog.WriteString("Configuring automatic updates...\n")
	cs, err = installer.ApplyAutoUpdate(ctx, multitenant)
	if err != nil {
		return NewToolResultErrorFromErr("failed to configure automatic updates", err)
	}
	installLog.WriteString(cs.String())
	installLog.WriteString("\n")
	if err := installer.WaitFor(ctx, cs, waitTimeout-time.Minute); err != nil {
		return NewToolResultErrorFromErr("failed to wait for automatic updates", err)
	}
	installLog.WriteString(fmt.Sprintf("Installation completed in %s\n", time.Since(now).Round(time.Second)))

	return NewToolResultText(installLog.String())
}

// fetchInstanceManifest downloads and parses the FluxInstance manifest from the given URL.
func (m *Manager) fetchInstanceManifest(ctx context.Context, instanceURL string) (*fluxcdv1.FluxInstance, error) {
	instance := &fluxcdv1.FluxInstance{}
	data, err := install.DownloadManifestFromURL(ctx, instanceURL, authn.DefaultKeychain)
	if err != nil {
		return nil, err
	}

	if err := yaml.Unmarshal(data, instance); err != nil {
		return nil, fmt.Errorf("failed to parse Flux instance: %w", err)
	}

	// Set namespace to flux-system
	instance.Namespace = install.DefaultNamespace

	return instance, nil
}

// operatorArtifactURL returns the logical distribution artifact URL configured
// on the instance, preserving its tag for automatic update tracking.
func operatorArtifactURL(instance *fluxcdv1.FluxInstance) string {
	if instance.Spec.Distribution.Artifact != "" {
		return instance.Spec.Distribution.Artifact
	}
	return install.DefaultArtifactURL
}

// fetchOperatorManifest resolves the distribution artifact once and downloads
// the Flux Operator manifest from that immutable digest reference.
func (m *Manager) fetchOperatorManifest(ctx context.Context, instance *fluxcdv1.FluxInstance) ([]*unstructured.Unstructured, error) {
	artifactURL := operatorArtifactURL(instance)
	pinnedURL, err := resolveMCPInstallArtifact(ctx, artifactURL, authn.DefaultKeychain)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve distribution artifact: %w", err)
	}

	data, err := downloadMCPInstallArtifact(
		ctx,
		pinnedURL,
		"flux-operator/install.yaml",
		authn.DefaultKeychain,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to pull distribution artifact: %w", err)
	}

	objects, err := ssautil.ReadObjects(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("unable to parse flux-operator/install.yaml: %w", err)
	}

	if len(objects) == 0 {
		return nil, fmt.Errorf("no Kubernetes objects found in flux-operator/install.yaml")
	}

	return objects, nil
}
