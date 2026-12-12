// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/k8s"
	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/toolbox/docindex"
)

// ToolListFluxArtifactFiles is the name of the list_flux_artifact_files tool.
const ToolListFluxArtifactFiles = "list_flux_artifact_files"

func init() {
	systemTools[ToolListFluxArtifactFiles] = systemTool{readOnly: true, inCluster: true, clusterOnly: true}
}

// listFluxArtifactFilesInput defines the parameters for list_flux_artifact_files.
type listFluxArtifactFilesInput struct {
	Kind      string   `json:"kind"                jsonschema:"Kind of the Flux resource: GitRepository, OCIRepository, Bucket, HelmChart, ExternalArtifact, Kustomization or HelmRelease."`
	Name      string   `json:"name"                jsonschema:"Name of the resource."`
	Namespace string   `json:"namespace"           jsonschema:"Namespace of the resource."`
	Path      string   `json:"path,omitempty"      jsonschema:"Directory relative to the artifact root. Defaults to spec.path for a Kustomization (pass . for the root), otherwise the root."`
	Recursive bool     `json:"recursive,omitempty" jsonschema:"List all files recursively below path. When false (default), lists immediate directories and files under path."`
	Pattern   string   `json:"pattern,omitempty"   jsonschema:"Doublestar glob matched against paths relative to path, e.g. *.yaml or **/*.yaml. Patterns containing ** or / require recursive: true."`
	Limit     *float64 `json:"limit,omitempty"     jsonschema:"Max entries to return (1-500). Defaults to 100."`
}

// artifactListing describes the matching children of a directory.
type artifactListing struct {
	k8s.ArtifactContext `yaml:",inline"`
	Path                string          `yaml:"path"`
	Recursive           bool            `yaml:"recursive"`
	EntriesTotal        int             `yaml:"entriesTotal"`
	Truncated           bool            `yaml:"truncated"`
	Entries             []artifactEntry `yaml:"entries"`
}

// artifactEntry describes a directory or a file without its contents.
type artifactEntry struct {
	Path    string `yaml:"path"`
	Type    string `yaml:"type,omitempty"`
	Files   *int   `yaml:"files,omitempty"`
	Size    *int64 `yaml:"size,omitempty"`
	Symlink bool   `yaml:"symlink,omitempty"`
}

// HandleListFluxArtifactFiles lists matching entries from the tar headers, without reading file contents.
func (m *Manager) HandleListFluxArtifactFiles(ctx context.Context, _ *mcp.CallToolRequest, input listFluxArtifactFilesInput) (*mcp.CallToolResult, any, error) {
	if err := CheckScopes(ctx, ToolListFluxArtifactFiles, m.readOnly); err != nil {
		return NewToolResultError(err.Error())
	}
	limit, err := artifactInteger("limit", input.Limit, 100, 1, 500)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	if !input.Recursive && (strings.Contains(input.Pattern, "**") || strings.Contains(input.Pattern, "/")) {
		return NewToolResultError(fmt.Sprintf("pattern %s needs recursive: true", input.Pattern))
	}
	if !doublestar.ValidatePattern(input.Pattern) {
		return NewToolResultError(fmt.Sprintf("invalid pattern %s", input.Pattern))
	}
	kind, err := artifactKind(input.Kind, input.Namespace, input.Name)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	release, err := m.acquireArtifactSlot(ctx)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	defer release()
	a, err := m.loadArtifact(ctx, kind, input.Namespace, input.Name, nil)
	if err != nil {
		return NewToolResultError(err.Error())
	}
	dir := artifactPath(input.Path)
	defaultPath := input.Path == "" && a.Consumer != nil && a.Consumer.Path != ""
	if defaultPath {
		dir = artifactPath(a.Consumer.Path)
	}
	if _, ok := a.dirs[dir]; !ok {
		if defaultPath {
			return NewToolResultError(fmt.Sprintf("%s: spec.path %s is not in the artifact of %s; list path . to see its root", a.Consumer.Object, dir, a.Source.Object))
		}
		matches := docindex.ClosePathMatches(dir, slices.Sorted(maps.Keys(a.dirs)), 3)
		return NewToolResultError(fmt.Sprintf("%s: %s is not a directory in the artifact; suggestions: %s", a.Source.Object, dir, strings.Join(matches, ", ")))
	}
	result := artifactListing{ArtifactContext: a.ArtifactContext, Path: dir, Recursive: input.Recursive}
	prefix := ""
	if dir != "." {
		prefix = dir + "/"
	}
	add := func(entry artifactEntry) {
		relative := strings.TrimSuffix(strings.TrimPrefix(entry.Path, prefix), "/")
		if input.Pattern != "" && !doublestar.MatchUnvalidated(input.Pattern, relative) {
			return
		}
		result.EntriesTotal++
		if len(result.Entries) < limit {
			result.Entries = append(result.Entries, entry)
		}
	}
	if !input.Recursive {
		for _, name := range slices.Sorted(maps.Keys(a.dirs)) {
			if name != "." && path.Dir(name) == dir {
				count := a.dirs[name]
				add(artifactEntry{Path: name + "/", Type: "directory", Files: &count})
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(a.files)) {
		if !strings.HasPrefix(name, prefix) || (!input.Recursive && path.Dir(name) != dir) {
			continue
		}
		file := a.files[name]
		add(artifactEntry{Path: name, Size: &file.size, Symlink: file.symlink})
	}
	result.Truncated = result.EntriesTotal > limit
	return NewToolResultYAML(result)
}
