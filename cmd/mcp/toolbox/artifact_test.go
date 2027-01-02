// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/gomega"
	yamlv3 "go.yaml.in/yaml/v3"
	authzv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/k8s"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/artifact"
)

// artifactFixture serves a fresh HTTP response per call and resolves objects from an in-memory client.
type artifactFixture struct {
	manager       *Manager
	ctx           context.Context
	url           string
	requests      atomic.Int32
	allowDownload atomic.Bool
	// review holds the resource of the last access review.
	review atomic.Pointer[authzv1.ResourceAttributes]
}

// testArchiveFile is a tar entry of a test archive.
type testArchiveFile struct {
	name, content string
	kind          byte
}

// testArchive builds the compressed fixture, including implicit and empty directories.
func testArchive(t *testing.T) []byte {
	t.Helper()
	return buildTestArchive(t, []testArchiveFile{
		{"./apps/a.yaml", "one\r\nTwo\r\nthree\r\nfour\r\nfive\r\nsix\r\ntWo\r\n", tar.TypeReg},
		{"apps/nested/b.yaml", "enabled: true", tar.TypeReg},
		{"apps/empty/", "", tar.TypeDir},
		{"empty.txt", "", tar.TypeReg},
		{"image", "a\x00b", tar.TypeReg},
		{"control", "a\vb", tar.TypeReg},
		{"link", "", tar.TypeSymlink},
		{"../outside", "ignore", tar.TypeReg},
		{"/absolute", "ignore", tar.TypeReg},
		{"large", strings.Repeat("x", artifactContentLimit+1), tar.TypeReg},
	})
}

// buildTestArchive writes the entries to a tar.gz archive.
func buildTestArchive(t *testing.T, files []testArchiveFile) []byte {
	t.Helper()
	g := NewWithT(t)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Size: int64(len(f.content)), Typeflag: f.kind}
		if f.kind == tar.TypeSymlink {
			h.Linkname = "apps/a.yaml"
		}
		g.Expect(tw.WriteHeader(h)).To(Succeed())
		_, err := io.WriteString(tw, f.content)
		g.Expect(err).NotTo(HaveOccurred())
	}
	g.Expect(tw.Close()).To(Succeed())
	g.Expect(gz.Close()).To(Succeed())
	return buf.Bytes()
}

// newArtifactFixture installs all supported source and consumer shapes, including cross-namespace references.
func newArtifactFixture(t *testing.T) *artifactFixture {
	t.Helper()
	return newArtifactFixtureWith(t, testArchive(t))
}

// newArtifactFixtureWith serves the given archive with a fresh response per request.
func newArtifactFixtureWith(t *testing.T, data []byte) *artifactFixture {
	t.Helper()
	return newArtifactFixtureHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(data)
	})
}

// newArtifactFixtureHandler installs the fixture objects with a configurable artifact server.
func newArtifactFixtureHandler(t *testing.T, handler http.HandlerFunc) *artifactFixture {
	t.Helper()
	g := NewWithT(t)
	f := &artifactFixture{manager: NewManager(nil, time.Second*5, false, true, false)}
	f.allowDownload.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	f.manager.artifactFetcher, f.url = artifact.NewFetcher(server.Client(), nil, nil), server.URL
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: fluxcdv1.FluxSourceGroup, Version: "v1"},
		{Group: fluxcdv1.FluxSourceExtensionsGroup, Version: "v1"},
		{Group: fluxcdv1.FluxKustomizeGroup, Version: "v1"},
		{Group: fluxcdv1.FluxHelmGroup, Version: "v1"},
	})
	var objs []client.Object
	add := func(kind, name, ns string, spec, status map[string]any) {
		gk, err := fluxcdv1.FluxGroupFor(kind)
		g.Expect(err).NotTo(HaveOccurred())
		gvk := schema.GroupVersionKind{Group: gk.Group, Version: "v1", Kind: kind}
		mapper.Add(gvk, meta.RESTScopeNamespace)
		obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec, "status": status}}
		obj.SetGroupVersionKind(gvk)
		obj.SetNamespace(ns)
		obj.SetName(name)
		objs = append(objs, obj)
	}
	ref := func(kind string) map[string]any {
		return map[string]any{"kind": kind, "namespace": "flux", "name": "src"}
	}
	status := map[string]any{"artifact": map[string]any{
		"url":            server.URL,
		"revision":       "main@sha1:abc",
		"digest":         "sha1:abc",
		"lastUpdateTime": "2026-12-11T09:42:17Z",
		"metadata": map[string]any{
			"org.opencontainers.image.source":   "https://git/origin",
			"org.opencontainers.image.revision": "v1",
		},
	}}
	add("GitRepository", "src", "flux", map[string]any{"url": "https://git/source"}, status)
	add("Bucket", "src", "flux", map[string]any{"endpoint": "storage.local"}, status)
	add("OCIRepository", "src", "flux", map[string]any{"url": "oci://registry/chart"}, status)
	add("HelmChart", "src", "flux", map[string]any{"sourceRef": ref("GitRepository")}, status)
	add("ExternalArtifact", "src", "flux", map[string]any{"sourceRef": ref("ArtifactGenerator")}, status)
	add("ArtifactGenerator", "src", "flux", map[string]any{"sources": []any{ref("GitRepository")}}, nil)
	add("Kustomization", "app", "apps", map[string]any{"path": "./apps", "sourceRef": ref("ExternalArtifact")}, map[string]any{"lastAppliedRevision": "old", "lastAttemptedRevision": "old"})
	add("Kustomization", "missing-path", "apps", map[string]any{"path": "./missing", "sourceRef": ref("GitRepository")}, nil)
	add("Kustomization", "missing-source", "apps", map[string]any{"sourceRef": map[string]any{"kind": "OCIRepository", "name": "absent"}}, nil)
	for _, kind := range []string{"HelmChart", "OCIRepository", "ExternalArtifact"} {
		add("HelmRelease", "ref-"+strings.ToLower(kind), "apps", map[string]any{"chartRef": ref(kind)}, nil)
	}
	for _, kind := range []string{"HelmChart", "OCIRepository"} {
		chart := "flux/src"
		if kind == "OCIRepository" {
			chart = kind + "/" + chart
		}
		add("HelmRelease", strings.ToLower(kind), "apps", map[string]any{"chart": map[string]any{"kind": kind}}, map[string]any{
			"helmChart":                   chart,
			"lastAttemptedRevision":       "v2",
			"lastAttemptedRevisionDigest": "sha256:123",
			"history":                     []any{map[string]any{"chartVersion": "v1", "status": "deployed"}},
		})
	}
	// status.helmChart is read before the next reconcile follows a spec.chart.kind change.
	add("HelmRelease", "stale", "apps", map[string]any{"chart": map[string]any{"kind": "OCIRepository"}}, map[string]any{"helmChart": "flux/src"})
	add("HelmRelease", "pending", "apps", nil, nil)
	add("GitRepository", "secure", "flux", nil, map[string]any{"artifact": map[string]any{"url": "https://server/file"}})
	add("GitRepository", "pending", "flux", nil, map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "GitOperationFailed", "message": "authentication required"}}})
	k := &k8s.Client{Client: fake.NewClientBuilder().
		WithRESTMapper(mapper).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if ssar, ok := obj.(*authzv1.SelfSubjectAccessReview); ok {
					f.review.Store(ssar.Spec.ResourceAttributes.DeepCopy())
					ssar.Status.Allowed = f.allowDownload.Load()
					return nil
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()}
	f.ctx = k.IntoContext(t.Context())
	return f
}

// list calls the listing handler and returns its YAML or error text.
func (f *artifactFixture) list(t *testing.T, input listFluxArtifactFilesInput, wantError bool) string {
	t.Helper()
	g := NewWithT(t)
	result, _, err := f.manager.HandleListFluxArtifactFiles(f.ctx, nil, input)
	g.Expect(err).NotTo(HaveOccurred())
	text := result.Content[0].(*mcp.TextContent).Text
	g.Expect(result.IsError).To(Equal(wantError), text)
	return text
}

// read calls the reading handler against the fixture's GitRepository.
func (f *artifactFixture) read(t *testing.T, input readFluxArtifactFilesInput, wantError bool) string {
	t.Helper()
	g := NewWithT(t)
	input.Kind, input.Namespace, input.Name = "gitrepository", "flux", "src"
	result, _, err := f.manager.HandleReadFluxArtifactFiles(f.ctx, nil, input)
	g.Expect(err).NotTo(HaveOccurred())
	text := result.Content[0].(*mcp.TextContent).Text
	g.Expect(result.IsError).To(Equal(wantError), text)
	return text
}

func TestArtifactRegistration(t *testing.T) {
	g := NewWithT(t)
	for _, inCluster := range []bool{false, true} {
		m := NewManager(nil, time.Second, false, true, false)
		server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "test"}, nil)
		names := m.RegisterTools(server, inCluster)
		for _, tool := range []string{ToolListFluxArtifactFiles, ToolReadFluxArtifactFiles, ToolQueryFluxArtifactCSV} {
			g.Expect(slices.Contains(names, tool)).To(Equal(inCluster))
			g.Expect(strings.Contains(m.Instructions(inCluster), tool)).To(Equal(inCluster))
			g.Expect(CheckScopes(WithScopes(t.Context(), []string{ScopeReadOnly}), tool, true)).To(Succeed())
		}
	}
}

func TestArtifactSources(t *testing.T) {
	f := newArtifactFixture(t)
	for _, tc := range []struct {
		kind, ns, name string
		contains       []string
	}{
		{"gitrepository", "flux", "src", []string{"object: GitRepository/flux/src\n  url: https://git/source"}},
		{"Bucket", "flux", "src", []string{"object: Bucket/flux/src\n  url: storage.local"}},
		{"OCIRepository", "flux", "src", []string{"url: oci://registry/chart\n  originURL: https://git/origin\n  originRevision: v1"}},
		{"HelmChart", "flux", "src", []string{"object: HelmChart/flux/src\n  builtFrom:\n    - object: GitRepository/flux/src"}},
		{"ExternalArtifact", "flux", "src", []string{"object: ExternalArtifact/flux/src\n  producedBy:\n    object: ArtifactGenerator/flux/src\n    builtFrom:\n      - object: GitRepository/flux/src"}},
		{"Kustomization", "apps", "app", []string{"object: Kustomization/apps/app\n  path: ./apps\n  lastAppliedRevision: old\nsource:\n  object: ExternalArtifact/flux/src"}},
		{"HelmRelease", "apps", "ref-ocirepository", []string{"source:\n  object: OCIRepository/flux/src"}},
		{"HelmRelease", "apps", "ref-helmchart", []string{"source:\n  object: HelmChart/flux/src"}},
		{"HelmRelease", "apps", "ref-externalartifact", []string{"source:\n  object: ExternalArtifact/flux/src"}},
		{"HelmRelease", "apps", "helmchart", []string{"source:\n  object: HelmChart/flux/src"}},
		{"HelmRelease", "apps", "stale", []string{"source:\n  object: HelmChart/flux/src"}},
		{"HelmRelease", "apps", "ocirepository", []string{"source:\n  object: OCIRepository/flux/src", "lastAttemptedRevision: v2\n  lastAttemptedRevisionDigest: sha256:123\n  lastRelease:\n    chartVersion: v1\n    status: deployed"}},
	} {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			g := NewWithT(t)
			before := f.requests.Load()
			text := f.list(t, listFluxArtifactFilesInput{Kind: tc.kind, Namespace: tc.ns, Name: tc.name}, false)
			for _, s := range tc.contains {
				g.Expect(text).To(ContainSubstring(s))
			}
			g.Expect(text).NotTo(ContainSubstring(f.url))
			g.Expect(text).To(ContainSubstring("artifact:\n  revision: main@sha1:abc\n  archiveSize:"))
			g.Expect(f.requests.Load()).To(Equal(before + 1))
		})
	}
	for _, tc := range []struct{ kind, ns, name, err string }{
		{"GitRepository", "flux", "secure", "GitRepository/flux/secure: artifact URL https://server/file is not http://"},
		{"GitRepository", "flux", "pending", "GitRepository/flux/pending has no artifact: Ready=False, reason GitOperationFailed: authentication required"},
		{"Kustomization", "apps", "missing-source", "Kustomization/apps/missing-source: source OCIRepository/apps/absent not found"},
		{"Kustomization", "apps", "missing-path", "Kustomization/apps/missing-path: spec.path missing is not in the artifact of GitRepository/flux/src; list path . to see its root"},
		{"HelmRelease", "apps", "pending", "HelmRelease/apps/pending has no chart yet: status.helmChart is empty"},
		{"HelmRepository", "apps", "repo", "HelmRepository is not supported; use the HelmChart or the HelmRelease"},
	} {
		NewWithT(t).Expect(f.list(t, listFluxArtifactFilesInput{Kind: tc.kind, Namespace: tc.ns, Name: tc.name}, true)).To(Equal(tc.err))
	}
}

func TestArtifactDownloadPermission(t *testing.T) {
	f := newArtifactFixture(t)
	f.allowDownload.Store(false)

	g := NewWithT(t)
	g.Expect(f.list(t, listFluxArtifactFilesInput{Kind: "GitRepository", Namespace: "flux", Name: "src"}, true)).
		To(Equal("GitRepository/flux/src: download is not allowed by RBAC"))
	g.Expect(f.list(t, listFluxArtifactFilesInput{Kind: "Kustomization", Namespace: "apps", Name: "app"}, true)).
		To(Equal("ExternalArtifact/flux/src: download is not allowed by RBAC"))
	g.Expect(f.requests.Load()).To(BeZero())
}

func TestListArtifact(t *testing.T) {
	g := NewWithT(t)
	f := newArtifactFixture(t)
	input := listFluxArtifactFilesInput{Kind: "Kustomization", Name: "app", Namespace: "apps"}
	g.Expect(f.list(t, input, false)).To(HaveSuffix(`path: apps
recursive: false
entriesTotal: 3
truncated: false
entries:
  - path: apps/empty/
    type: directory
    files: 0
  - path: apps/nested/
    type: directory
    files: 1
  - path: apps/a.yaml
    size: 39
`))
	input.Path, input.Limit = ".", new(1.0)
	g.Expect(f.list(t, input, false)).To(HaveSuffix("entriesTotal: 6\ntruncated: true\nentries:\n  - path: apps/\n    type: directory\n    files: 2\n"))
	input.Path, input.Pattern, input.Recursive, input.Limit = "/apps", "**/*.yaml", true, nil
	g.Expect(f.list(t, input, false)).To(ContainSubstring("entriesTotal: 2\ntruncated: false\nentries:\n  - path: apps/a.yaml"))
	input.Recursive = false
	g.Expect(f.list(t, input, true)).To(Equal("pattern **/*.yaml needs recursive: true"))
	input.Pattern = "["
	g.Expect(f.list(t, input, true)).To(ContainSubstring("invalid pattern"))
	input.Pattern, input.Path = "", "/apps/a.yaml"
	g.Expect(f.list(t, input, true)).To(ContainSubstring("is not a directory in the artifact; suggestions:"))
	for _, limit := range []float64{0, 501, 1.5} {
		input.Limit = &limit
		g.Expect(f.list(t, input, true)).To(ContainSubstring("limit must be an integer"))
	}
}

func TestReadArtifact(t *testing.T) {
	g := NewWithT(t)
	f := newArtifactFixture(t)
	input := readFluxArtifactFilesInput{Paths: []string{"./apps/a.yaml"}}
	g.Expect(f.read(t, input, false)).To(HaveSuffix("    lines: 7\n    content: |\n      one\n      Two\n      three\n      four\n      five\n      six\n      tWo\n"))
	input.StartLine, input.EndLine = new(2.0), new(3.0)
	g.Expect(f.read(t, input, false)).To(HaveSuffix("    startLine: 2\n    endLine: 3\n    excerpt: |\n      2:\tTwo\n      3:\tthree\n"))
	glob := f.read(t, readFluxArtifactFilesInput{Paths: []string{"/apps/**/*.yaml", "apps/a.yaml"}}, false)
	g.Expect(strings.Count(glob, "path: apps/a.yaml")).To(Equal(1))
	g.Expect(glob).To(HaveSuffix("    content: |-\n      enabled: true\n"))
	input = readFluxArtifactFilesInput{Grep: "two", Context: new(1.0)}
	text := f.read(t, input, false)
	g.Expect(text).To(ContainSubstring("filesSearched: 4\nfilesMatched: 1\nmatchLines: 2\nfiles:"))
	g.Expect(text).To(HaveSuffix("    matches: |\n      1-\tone\n      2:\tTwo\n      3-\tthree\n      --\n      6-\tsix\n      7:\ttWo\n"))
	input = readFluxArtifactFilesInput{Paths: []string{"apps/a.yaml"}, MaxBytes: new(9.0)}
	g.Expect(f.read(t, input, false)).To(HaveSuffix("    truncated: true\n    lastLine: 2\n    nextStartLine: 3\n    content: |\n      one\n      Two\n"))
	input.Paths = []string{"large"}
	g.Expect(f.read(t, input, false)).To(HaveSuffix("    lastLine: 1\n    content: |-\n      xxxxxxxxx\n"))
	input = readFluxArtifactFilesInput{Paths: []string{"apps/a.yaml", "large", "control", "image", "link", "a.yaml"}}
	text = f.read(t, input, false)
	g.Expect(text).To(ContainSubstring("truncated: true\nomitted:\n  - large\nfiles:"))
	g.Expect(text).To(ContainSubstring("path: image\n    size: 3\n    binary: true"))
	g.Expect(text).To(ContainSubstring("path: control\n    size: 3\n    binary: true"))
	g.Expect(text).To(ContainSubstring("path: link\n    size: 0\n    symlink: true\nunmatched:"))
	g.Expect(text).To(ContainSubstring("path: a.yaml\n    suggestions:\n      - apps/a.yaml"))
	input = readFluxArtifactFilesInput{Paths: []string{"nested/*.yaml"}}
	g.Expect(f.read(t, input, false)).To(HaveSuffix("  - path: nested/*.yaml\n    suggestions:\n      - apps/nested/*.yaml\n"))
}

func TestArtifactObjectValidation(t *testing.T) {
	f := newArtifactFixture(t)
	for _, input := range []listFluxArtifactFilesInput{
		{Kind: "Bucket", Name: "src"}, {Kind: "Bucket", Namespace: "flux"}, {Name: "src", Namespace: "flux"},
	} {
		NewWithT(t).Expect(f.list(t, input, true)).To(ContainSubstring("required"))
	}
	input := listFluxArtifactFilesInput{Kind: "HelmRelease", Namespace: "apps", Name: "pending"}
	for _, kind := range []string{"Other", "ConfigMap", "FluxInstance"} {
		input.Kind = kind
		NewWithT(t).Expect(f.list(t, input, true)).To(ContainSubstring("unsupported kind"))
	}
	NewWithT(t).Expect(f.requests.Load()).To(BeZero())
}

func TestReadArtifactValidation(t *testing.T) {
	const rangeError = "start_line and end_line need a single file path, not a glob: to continue a cut search, set paths to the path of the cut file"
	const countGrepError = "count needs grep"
	const countContextError = "context is not allowed with count"
	wholeErrors := []string{rangeError, countGrepError, countContextError}
	f := newArtifactFixture(t)
	for _, tc := range []struct {
		input readFluxArtifactFilesInput
		err   string
	}{
		{readFluxArtifactFilesInput{}, "paths are required"},
		{readFluxArtifactFilesInput{Paths: []string{"apps"}}, "list it with list_flux_artifact_files"},
		{readFluxArtifactFilesInput{Paths: []string{"["}}, "invalid pattern"},
		{readFluxArtifactFilesInput{Grep: "["}, "invalid grep"},
		{readFluxArtifactFilesInput{Paths: []string{"image"}, Context: new(0.0)}, "context needs grep"},
		{readFluxArtifactFilesInput{Grep: "x", Context: new(21.0)}, "context must be an integer"},
		{readFluxArtifactFilesInput{Grep: "x", MaxBytes: new(32769.0)}, "max_bytes must be an integer"},
		{readFluxArtifactFilesInput{Grep: "x", MaxBytes: new(0.0)}, "max_bytes must be an integer"},
		{readFluxArtifactFilesInput{Grep: "x", StartLine: new(1.0)}, rangeError},
		{readFluxArtifactFilesInput{Paths: []string{"a", "b"}, EndLine: new(1.0)}, rangeError},
		{readFluxArtifactFilesInput{Paths: []string{"**/file"}, StartLine: new(1.0)}, rangeError},
		{readFluxArtifactFilesInput{Paths: []string{"**/*.yaml"}, Grep: "x", StartLine: new(1.0)}, rangeError},
		{readFluxArtifactFilesInput{Paths: []string{"apps/[a].yaml"}, Grep: "x", EndLine: new(1.0)}, rangeError},
		{readFluxArtifactFilesInput{Paths: []string{"image", "["}}, "invalid pattern ["},
		{readFluxArtifactFilesInput{Paths: []string{"large"}, Count: true}, countGrepError},
		{readFluxArtifactFilesInput{Grep: "x", Count: true, Context: new(0.0)}, countContextError},
		{readFluxArtifactFilesInput{Paths: []string{"large"}, Grep: "x", StartLine: new(2.0)}, "start_line is past the end"},
		{readFluxArtifactFilesInput{Paths: []string{"large"}, StartLine: new(0.0)}, "start_line must be an integer"},
		{readFluxArtifactFilesInput{Paths: []string{"large"}, EndLine: new(1.5)}, "end_line must be an integer"},
		{readFluxArtifactFilesInput{Paths: []string{"large"}, StartLine: new(3.0), EndLine: new(2.0)}, "start_line is after end_line"},
		{readFluxArtifactFilesInput{Paths: []string{"large"}, StartLine: new(2.0)}, "start_line is past the end"},
		{readFluxArtifactFilesInput{Paths: make([]string, artifactPathsLimit+1)}, "at most 100 paths are allowed"},
	} {
		text := f.read(t, tc.input, true)
		NewWithT(t).Expect(text).To(ContainSubstring(tc.err))
		if slices.Contains(wholeErrors, tc.err) {
			NewWithT(t).Expect(text).To(Equal(tc.err))
		}
	}
}

func TestReadArtifactSuggestionsLimit(t *testing.T) {
	g := NewWithT(t)
	f := newArtifactFixture(t)
	paths := make([]string, 0, artifactSuggestedPaths+3)
	paths = append(paths, "apps/a.yaml")
	for i := range artifactSuggestedPaths + 2 {
		paths = append(paths, fmt.Sprintf("missing-%d.yaml", i))
	}
	text := f.read(t, readFluxArtifactFilesInput{Paths: paths}, false)
	g.Expect(strings.Count(text, "\n  - path: missing-")).To(Equal(artifactSuggestedPaths + 2))
	g.Expect(strings.Count(text, "suggestions:")).To(Equal(artifactSuggestedPaths))
}

func TestReadTextBudgetCut(t *testing.T) {
	g := NewWithT(t)
	text := strings.Repeat("x", 95) + "\n"
	// The line fits max_bytes but its rendered cost does not fit the budget.
	var file artifactReadFile
	_, cut, err := file.readText(t.Context(), text, artifactReadOptions{start: 1, end: math.MaxInt, maxBytes: 100}, 100)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cut).To(BeTrue())
	// The line does not fit max_bytes, so max_bytes cuts it whatever the budget.
	file = artifactReadFile{}
	_, cut, err = file.readText(t.Context(), text, artifactReadOptions{start: 1, end: math.MaxInt, maxBytes: 50}, 60)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cut).To(BeFalse())
	g.Expect(file.Truncated).To(BeTrue())
}

func TestArtifactUncompressedLimit(t *testing.T) {
	g := NewWithT(t)
	a := &artifactArchive{files: map[string]archiveFile{}, dirs: map[string]int{}}
	g.Expect(a.unpack(bytes.NewReader(testArchive(t)), 512, keepAll)).To(MatchError(ContainSubstring("uncompressed artifact exceeds 512 bytes")))
	a = &artifactArchive{files: map[string]archiveFile{}, dirs: map[string]int{}}
	g.Expect(a.unpack(bytes.NewReader(testArchive(t)), 512, nil)).To(MatchError(ContainSubstring("uncompressed artifact exceeds 512 bytes")))

	// A single skipped member in the middle crosses the limit on its own.
	data := buildTestArchive(t, []testArchiveFile{
		{"a", "a", tar.TypeReg},
		{"big", strings.Repeat("x", 4096), tar.TypeReg},
		{"z", "z", tar.TypeReg},
	})
	a = &artifactArchive{files: map[string]archiveFile{}, dirs: map[string]int{}}
	g.Expect(a.unpack(bytes.NewReader(data), 1024, nil)).To(MatchError(ContainSubstring("uncompressed artifact exceeds 1024 bytes")))
}

// keepAll reads and classifies every regular file.
func keepAll(string) bool { return true }

func TestArtifactArchiveIntegrity(t *testing.T) {
	g := NewWithT(t)
	data := testArchive(t)
	a := &artifactArchive{files: map[string]archiveFile{}, dirs: map[string]int{}}
	g.Expect(a.unpack(bytes.NewReader(data[:len(data)-1]), 100<<20, keepAll)).To(MatchError(io.ErrUnexpectedEOF))
	a = &artifactArchive{files: map[string]archiveFile{}, dirs: map[string]int{}}
	g.Expect(a.unpack(bytes.NewReader(data[:len(data)-1]), 100<<20, nil)).To(MatchError(io.ErrUnexpectedEOF))
	a = &artifactArchive{files: map[string]archiveFile{}, dirs: map[string]int{}}
	g.Expect(a.unpack(bytes.NewReader(data[:len(data)/2]), 100<<20, nil)).To(HaveOccurred())
}

// TestArtifactRetention checks metadata-only listing and selective reads against the same archive.
func TestArtifactRetention(t *testing.T) {
	g := NewWithT(t)
	data := buildTestArchive(t, []testArchiveFile{
		{"app/one", "old\x00", tar.TypeReg},
		{"./app/one", "match one\r\n", tar.TypeReg},
		{"app/two", "match two", tar.TypeReg},
		{"image", "\x00", tar.TypeReg},
	})
	f := newArtifactFixtureWith(t, data)
	list, err := f.manager.loadArtifact(f.ctx, "GitRepository", "flux", "src", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(list.files).To(HaveLen(3))
	g.Expect(list.files).To(Equal(map[string]archiveFile{
		"app/one": {size: 11},
		"app/two": {size: 9},
		"image":   {size: 1},
	}))
	opts, err := (readFluxArtifactFilesInput{Paths: []string{"/app/one"}}).options()
	g.Expect(err).NotTo(HaveOccurred())
	read, err := f.manager.loadArtifact(f.ctx, "GitRepository", "flux", "src", opts.keepText)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(read.files).To(Equal(map[string]archiveFile{
		"app/one": {size: 11, text: "match one\n"},
		"app/two": {size: 9},
		"image":   {size: 1},
	}))
	text := f.read(t, readFluxArtifactFilesInput{Grep: "match"}, false)
	g.Expect(text).To(ContainSubstring("filesSearched: 2\nfilesMatched: 2"))
	g.Expect(text).To(ContainSubstring("1:\tmatch one"))
	g.Expect(text).To(ContainSubstring("1:\tmatch two"))
}

// TestArtifactToolsVerifyTrailer checks the gzip checksum after the requested first file.
func TestArtifactToolsVerifyTrailer(t *testing.T) {
	g := NewWithT(t)
	data := testArchive(t)
	data[len(data)-8] ^= 1
	f := newArtifactFixtureWith(t, data)
	list := listFluxArtifactFilesInput{Kind: "Bucket", Namespace: "flux", Name: "src"}
	g.Expect(f.list(t, list, true)).To(ContainSubstring(gzip.ErrChecksum.Error()))
	read := readFluxArtifactFilesInput{Paths: []string{"apps/a.yaml"}}
	g.Expect(f.read(t, read, true)).To(ContainSubstring(gzip.ErrChecksum.Error()))
}

// TestArtifactConcurrency checks that list and read share slots while HTTP requests are pending.
func TestArtifactConcurrency(t *testing.T) {
	g := NewWithT(t)
	data := testArchive(t)
	arrived := make(chan struct{}, 4)
	release := make(chan struct{}, 1)
	f := newArtifactFixtureHandler(t, func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		select {
		case <-release:
			_, _ = w.Write(data)
		case <-r.Context().Done():
		}
	})
	defer close(release)
	list := listFluxArtifactFilesInput{Kind: "Bucket", Namespace: "flux", Name: "src"}
	read := readFluxArtifactFilesInput{Kind: "Bucket", Namespace: "flux", Name: "src", Paths: []string{"image"}}
	start := func(ctx context.Context, listing bool) <-chan string {
		done := make(chan string, 1)
		go func() {
			var result *mcp.CallToolResult
			var err error
			if listing {
				result, _, err = f.manager.HandleListFluxArtifactFiles(ctx, nil, list)
			} else {
				result, _, err = f.manager.HandleReadFluxArtifactFiles(ctx, nil, read)
			}
			switch {
			case err != nil:
				done <- err.Error()
			case result.IsError:
				done <- result.Content[0].(*mcp.TextContent).Text
			default:
				done <- ""
			}
		}()
		return done
	}
	first := start(f.ctx, true)
	second := start(f.ctx, false)
	g.Eventually(arrived, 4*time.Second).Should(Receive())
	g.Eventually(arrived, 4*time.Second).Should(Receive())
	g.Expect(f.manager.artifactSlots).To(HaveLen(2))

	ctx, cancel := context.WithCancel(f.ctx)
	waiter := start(ctx, true)
	cancel()
	g.Eventually(waiter, 4*time.Second).Should(Receive(ContainSubstring(context.Canceled.Error())))
	g.Expect(f.requests.Load()).To(Equal(int32(2)))

	queued := start(f.ctx, false)
	release <- struct{}{}
	g.Eventually(arrived, 4*time.Second).Should(Receive())
	release <- struct{}{}
	release <- struct{}{}
	for _, done := range []<-chan string{first, second, queued} {
		g.Eventually(done, 4*time.Second).Should(Receive(Equal("")))
	}
	g.Expect(f.manager.artifactSlots).To(BeEmpty())
}

func TestArtifactText(t *testing.T) {
	for _, tc := range []struct {
		in     string
		text   string
		binary bool
	}{
		{"a: b\r\nc: d\r\n", "a: b\nc: d\n", false},
		{"\uFEFFa: b\n", "a: b\n", false},
		{"a\tb\n", "a\tb\n", false},
		{"a\rb\n", "", true},
		{"a\u2028b", "", true},
		{"a\x00b", "", true},
		{"\xff\xfe", "", true},
		{"a\uFFFEb", "", true},
		{"a\uFFFFb", "", true},
		{"a\uFFFDb", "a\uFFFDb", false},
	} {
		text, binary := artifactText([]byte(tc.in))
		NewWithT(t).Expect([]any{text, binary}).To(Equal([]any{tc.text, tc.binary}), tc.in)
	}
}

func TestRenderArtifactReadBlocks(t *testing.T) {
	g := NewWithT(t)
	texts := []string{
		"a: b \nc: d\n",
		"  indented\n",
		"\n  \nafter blank\n",
		"no newline",
		"two newlines\n\n",
		"1:\ta: b \n2:\t- c\n",
		"",
		"\tindented with a tab\nnext\n",
		"\n",
		"\n\n",
	}
	result := artifactReadResult{}
	result.Artifact.Metadata = map[string]string{"content": "artifact-block-0", "matches": "artifact-block-00-99"}
	for _, text := range texts {
		value := blockText(text)
		result.Files = append(result.Files, artifactReadFile{Path: "f", Content: &value})
	}
	data, err := renderArtifactRead(result)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(data).To(ContainSubstring("    content: |\n      a: b \n      c: d\n"))
	g.Expect(data).To(ContainSubstring("    content: |2\n        indented\n"))
	g.Expect(data).To(ContainSubstring("    content: artifact-block-0\n    matches: artifact-block-00-99\n"))

	var parsed struct {
		Files []struct {
			Content string `yaml:"content"`
		} `yaml:"files"`
	}
	g.Expect(yamlv3.Unmarshal([]byte(data), &parsed)).To(Succeed())
	g.Expect(parsed.Files).To(HaveLen(len(texts)))
	for i, text := range texts {
		g.Expect(parsed.Files[i].Content).To(Equal(text), "file %d", i)
	}
}

func TestReadArtifactResponseBudget(t *testing.T) {
	g := NewWithT(t)
	files := make([]testArchiveFile, 0, 3000)
	for i := range 3000 {
		files = append(files, testArchiveFile{fmt.Sprintf("apps/app-%04d/config.yaml", i), "a: b\nc: d\n", tar.TypeReg})
	}
	f := newArtifactFixtureWith(t, buildTestArchive(t, files))
	for _, input := range []readFluxArtifactFilesInput{
		{Paths: []string{"**/*.yaml"}},
		{Grep: "a"},
	} {
		text := f.read(t, input, false)
		g.Expect(len(text)).To(BeNumerically("<", 50000))
		g.Expect(text).To(ContainSubstring("truncated: true\nomitted:\n  - apps/app-"))
		g.Expect(text).To(MatchRegexp(`omittedTotal: \d{4}\n`))
		var parsed struct {
			Omitted []string         `yaml:"omitted"`
			Files   []map[string]any `yaml:"files"`
			Total   int              `yaml:"omittedTotal"`
		}
		g.Expect(yamlv3.Unmarshal([]byte(text), &parsed)).To(Succeed())
		g.Expect(parsed.Omitted).To(HaveLen(artifactOmittedLimit))
		g.Expect(len(parsed.Files) + parsed.Total).To(Equal(3000))
	}
}

// parsedArtifactRead decodes a read result. The file entries keep every key, so
// that tests can check for absent fields.
type parsedArtifactRead struct {
	FilesMatched int              `yaml:"filesMatched"`
	MatchLines   *int             `yaml:"matchLines"`
	Truncated    bool             `yaml:"truncated"`
	Omitted      []string         `yaml:"omitted"`
	OmittedTotal int              `yaml:"omittedTotal"`
	Files        []map[string]any `yaml:"files"`
}

// parse calls the reading handler and decodes its result.
func (f *artifactFixture) parse(t *testing.T, input readFluxArtifactFilesInput) parsedArtifactRead {
	t.Helper()
	var parsed parsedArtifactRead
	NewWithT(t).Expect(yamlv3.Unmarshal([]byte(f.read(t, input, false)), &parsed)).To(Succeed())
	return parsed
}

// follow repeats a call on the path of its only file with start_line set to
// nextStartLine until there is none, and returns the file entry of each call.
func (f *artifactFixture) follow(t *testing.T, input readFluxArtifactFilesInput) []map[string]any {
	t.Helper()
	g := NewWithT(t)
	var files []map[string]any
	for previous := 0; ; {
		parsed := f.parse(t, input)
		g.Expect(parsed.Files).To(HaveLen(1))
		file := parsed.Files[0]
		files = append(files, file)
		next, ok := file["nextStartLine"].(int)
		if !ok {
			return files
		}
		g.Expect(file).To(HaveKeyWithValue("truncated", true))
		g.Expect(next).To(Equal(file["lastLine"].(int) + 1))
		g.Expect(next).To(BeNumerically(">", previous))
		previous = next
		input.Paths, input.StartLine = []string{file["path"].(string)}, new(float64(next))
	}
}

// matchingLines returns the matching lines of a matches text, with their line numbers.
func matchingLines(text string) []string {
	var lines []string
	for line := range strings.Lines(text) {
		if number, _, ok := strings.Cut(line, "\t"); ok && strings.HasSuffix(number, ":") {
			lines = append(lines, line)
		}
	}
	return lines
}

// numberedLines returns a text of n lines, and the prefixed form of the lines
// whose number is a multiple of step, which are the ones that hold the word match.
func numberedLines(n, step int) (string, []string) {
	var text strings.Builder
	var matching []string
	for i := 1; i <= n; i++ {
		word := "other"
		if i%step == 0 {
			word = "match"
		}
		line := fmt.Sprintf("%s line %d of the file\n", word, i)
		text.WriteString(line)
		if i%step == 0 {
			matching = append(matching, fmt.Sprintf("%d:\t%s", i, line))
		}
	}
	return text.String(), matching
}

func TestReadArtifactContinueSearch(t *testing.T) {
	const lines = 3000
	// As a glob, the name matches the other file and not itself.
	const name = "app/[id]/page.yaml"
	for _, step := range []int{1, 3} {
		text, want := numberedLines(lines, step)
		f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{
			{name, text, tar.TypeReg},
			{"app/i/page.yaml", "other", tar.TypeReg},
		}))
		for _, lookaround := range []float64{0, 1, 2, 5} {
			for _, input := range []readFluxArtifactFilesInput{
				{Paths: []string{"app/**"}},
				{Paths: []string{name}, MaxBytes: new(5000.0)},
				{Paths: []string{name}, StartLine: new(10.0), EndLine: new(2950.0)},
			} {
				t.Run(fmt.Sprintf("step %d context %v paths %v ranged %t", step, lookaround, input.Paths, input.EndLine != nil), func(t *testing.T) {
					g := NewWithT(t)
					first, last := 1, lines
					if input.EndLine != nil {
						first, last = int(*input.StartLine), int(*input.EndLine)
					}
					wanted := want[(first-1)/step : last/step]
					input.Grep, input.Context = "MATCH", new(lookaround)
					files := f.follow(t, input)
					g.Expect(len(files)).To(BeNumerically(">", 1))
					var got []string
					for i, file := range files {
						g.Expect(file).To(HaveKeyWithValue("path", name))
						matches := matchingLines(file["matches"].(string))
						// The count is of the lines from the start of the call to the end of the range.
						g.Expect(file).To(HaveKeyWithValue("matchLines", len(wanted)-len(got)))
						if file["truncated"] == true {
							g.Expect(file).To(HaveKeyWithValue("matchLinesReturned", len(matches)))
						} else {
							g.Expect(file).NotTo(HaveKey("matchLinesReturned"))
							g.Expect(file).NotTo(HaveKey("lastLine"))
						}
						g.Expect(file).NotTo(HaveKey("excerpt"))
						g.Expect(file).NotTo(HaveKey("content"))
						if i > 0 || input.EndLine != nil {
							g.Expect(file).To(HaveKeyWithValue("endLine", last))
						} else {
							g.Expect(file).NotTo(HaveKey("startLine"))
							g.Expect(file).NotTo(HaveKey("endLine"))
						}
						got = append(got, matches...)
					}
					g.Expect(got).To(Equal(wanted))
				})
			}
		}
	}
}

func TestReadArtifactContinueRead(t *testing.T) {
	text, prefixed := numberedLines(3000, 1)
	f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{{"file", text, tar.TypeReg}}))

	t.Run("whole file", func(t *testing.T) {
		g := NewWithT(t)
		files := f.follow(t, readFluxArtifactFilesInput{Paths: []string{"file"}})
		g.Expect(len(files)).To(BeNumerically(">", 1))
		got := files[0]["content"].(string)
		start := files[0]["nextStartLine"].(int)
		g.Expect(got).To(Equal(strings.Join(strings.SplitAfter(text, "\n")[:start-1], "")))
		got = ""
		for _, file := range files[1:] {
			got += file["excerpt"].(string)
		}
		g.Expect(got).To(Equal(strings.Join(prefixed[start-1:], "")))
		for _, file := range files {
			g.Expect(file).NotTo(HaveKey("matchLines"))
			g.Expect(file).NotTo(HaveKey("matchLinesReturned"))
		}
	})
	t.Run("range", func(t *testing.T) {
		g := NewWithT(t)
		files := f.follow(t, readFluxArtifactFilesInput{Paths: []string{"file"}, StartLine: new(5.0), EndLine: new(2000.0)})
		g.Expect(len(files)).To(BeNumerically(">", 1))
		got := ""
		for _, file := range files {
			got += file["excerpt"].(string)
			if file["truncated"] == true {
				g.Expect(file["endLine"]).To(Equal(file["lastLine"]))
			}
		}
		g.Expect(got).To(Equal(strings.Join(prefixed[4:2000], "")))
		g.Expect(files[len(files)-1]).NotTo(HaveKey("truncated"))
	})
}

func TestReadArtifactLineOverLimit(t *testing.T) {
	long := "match " + strings.Repeat("x", artifactContentLimit)
	budgetLine := long[:artifactContentLimit-len("1:\t\n")]
	f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{
		{"first", long + "\nmatch two\nother\n", tar.TypeReg},
		{"last", "match one\n" + long + "\n", tar.TypeReg},
		// The line fits max_bytes and not what is left after the metadata of the file.
		{"budget", budgetLine + "\nmatch two\n", tar.TypeReg},
	}))
	for _, tc := range []struct {
		path, line string
		maxBytes   *float64
	}{{"first", long, new(20.0)}, {"first", long, nil}, {"budget", budgetLine, nil}} {
		g := NewWithT(t)
		// The text is clipped at max_bytes, or at what the metadata of the file leaves of the response.
		limit := artifactContentLimit - artifactFileOverhead - len(tc.path) - artifactLineIndent
		if tc.maxBytes != nil {
			limit = int(*tc.maxBytes)
		}
		// A search moves past the line that is returned cut.
		files := f.follow(t, readFluxArtifactFilesInput{Paths: []string{tc.path}, Grep: "match", Context: new(0.0), MaxBytes: tc.maxBytes})
		g.Expect(files).To(HaveLen(2), tc.path)
		g.Expect(files[0]).To(HaveKeyWithValue("matchLines", 2))
		g.Expect(files[0]).To(HaveKeyWithValue("matchLinesReturned", 0))
		g.Expect(files[0]).To(HaveKeyWithValue("lastLine", 1))
		g.Expect(files[0]).To(HaveKeyWithValue("matches", ("1:\t" + tc.line)[:limit]))
		g.Expect(files[1]).To(HaveKeyWithValue("matches", "2:\tmatch two\n"))
		// So does a whole read.
		files = f.follow(t, readFluxArtifactFilesInput{Paths: []string{tc.path}, MaxBytes: tc.maxBytes})
		g.Expect(len(files)).To(BeNumerically(">", 1), tc.path)
		g.Expect(files[0]).To(HaveKeyWithValue("content", tc.line[:limit]))
		g.Expect(files[1]["excerpt"]).To(HavePrefix("2:\tmatch two\n"))
	}

	// Nothing is left after the last line, which is returned cut.
	g := NewWithT(t)
	files := f.follow(t, readFluxArtifactFilesInput{Paths: []string{"last"}, Grep: "match"})
	g.Expect(files).To(HaveLen(2))
	g.Expect(files[0]).To(HaveKeyWithValue("matches", "1:\tmatch one\n"))
	g.Expect(files[1]).To(HaveKeyWithValue("truncated", true))
	g.Expect(files[1]).To(HaveKeyWithValue("lastLine", 2))
	g.Expect(files[1]).To(HaveKeyWithValue("matchLinesReturned", 0))
	g.Expect(files[1]).NotTo(HaveKey("nextStartLine"))
}

// TestReadArtifactLineFeedOverLimit checks a first line whose text fits max_bytes
// without its line feed, and one that is a byte longer.
func TestReadArtifactLineFeedOverLimit(t *testing.T) {
	const line = "1:\tx"
	f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{{"file", "x\nx\n", tar.TypeReg}}))
	for _, tc := range []struct{ maxBytes, returned int }{{len(line), 1}, {len(line) - 1, 0}} {
		g := NewWithT(t)
		files := f.follow(t, readFluxArtifactFilesInput{Paths: []string{"file"}, Grep: "x", Context: new(0.0), MaxBytes: new(float64(tc.maxBytes))})
		g.Expect(files).To(HaveLen(2))
		g.Expect(files[0]).To(HaveKeyWithValue("matches", line[:tc.maxBytes]))
		g.Expect(files[0]).To(HaveKeyWithValue("truncated", true))
		g.Expect(files[0]).To(HaveKeyWithValue("lastLine", 1))
		g.Expect(files[0]).To(HaveKeyWithValue("nextStartLine", 2))
		g.Expect(files[0]).To(HaveKeyWithValue("matchLines", 2))
		g.Expect(files[0]).To(HaveKeyWithValue("matchLinesReturned", tc.returned))
	}
}

func TestReadArtifactSearchCutInContext(t *testing.T) {
	g := NewWithT(t)
	f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{
		{"file", "one\nmatch\nthree\nfour\n", tar.TypeReg},
	}))
	input := readFluxArtifactFilesInput{Paths: []string{"file"}, Grep: "match"}

	// The cut falls after the match, on its context.
	input.MaxBytes = new(float64(len("1-\tone\n2:\tmatch\n3-\tthree\n")))
	file := f.parse(t, input).Files[0]
	g.Expect(file).To(HaveKeyWithValue("matches", "1-\tone\n2:\tmatch\n3-\tthree\n"))
	g.Expect(file).To(HaveKeyWithValue("truncated", true))
	g.Expect(file).To(HaveKeyWithValue("lastLine", 3))
	g.Expect(file).To(HaveKeyWithValue("matchLinesReturned", 1))
	g.Expect(file).NotTo(HaveKey("nextStartLine"))

	// The cut falls between the context and the match.
	input.MaxBytes = new(float64(len("1-\tone\n")))
	file = f.parse(t, input).Files[0]
	g.Expect(file).To(HaveKeyWithValue("matches", "1-\tone\n"))
	g.Expect(file).To(HaveKeyWithValue("matchLines", 1))
	g.Expect(file).To(HaveKeyWithValue("matchLinesReturned", 0))
	g.Expect(file).To(HaveKeyWithValue("nextStartLine", 2))
}

func TestReadArtifactSearchRange(t *testing.T) {
	const text = "match 1\n2\n3\n4\nmatch 5\n6\n7\n8\n9\n10\nmatch 11\n12\n"
	f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{{"file", text, tar.TypeReg}}))
	for _, tc := range []struct {
		name                string
		start, end, context *float64
		matches             string
		startLine, endLine  int
		matchLines          int
	}{
		{"match before and on the start", new(5.0), nil, new(0.0), "5:\tmatch 5\n--\n11:\tmatch 11\n", 5, 12, 2},
		{"matches just outside", new(2.0), new(10.0), new(1.0), "4-\t4\n5:\tmatch 5\n6-\t6\n", 2, 10, 1},
		{"context bounded by the range", new(5.0), new(6.0), new(2.0), "5:\tmatch 5\n6-\t6\n", 5, 6, 1},
		{"few matches", nil, new(10.0), new(0.0), "1:\tmatch 1\n--\n5:\tmatch 5\n", 1, 10, 2},
		{"end past the file", new(11.0), new(100.0), new(0.0), "11:\tmatch 11\n", 11, 12, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			input := readFluxArtifactFilesInput{Paths: []string{"file"}, Grep: "match", StartLine: tc.start, EndLine: tc.end, Context: tc.context}
			parsed := f.parse(t, input)
			g.Expect(parsed.MatchLines).To(HaveValue(Equal(tc.matchLines)))
			g.Expect(parsed.Files).To(HaveLen(1))
			g.Expect(parsed.Files[0]).To(Equal(map[string]any{
				"path": "file", "size": len(text), "lines": 12,
				"startLine": tc.startLine, "endLine": tc.endLine,
				"matchLines": tc.matchLines, "matches": tc.matches,
			}))

			input.Context, input.Count = nil, true
			parsed = f.parse(t, input)
			g.Expect(parsed.MatchLines).To(HaveValue(Equal(tc.matchLines)))
			g.Expect(parsed.Files).To(HaveLen(1))
			g.Expect(parsed.Files[0]).To(Equal(map[string]any{
				"path": "file", "size": len(text), "lines": 12, "matchLines": tc.matchLines,
			}))
		})
	}

	g := NewWithT(t)
	parsed := f.parse(t, readFluxArtifactFilesInput{Paths: []string{"file"}, Grep: "match", StartLine: new(2.0), EndLine: new(4.0), Context: new(5.0)})
	g.Expect(parsed.Files).To(BeEmpty())
	g.Expect(parsed.MatchLines).To(HaveValue(Equal(0)))
}

func TestReadArtifactMatchLinesOmitted(t *testing.T) {
	g := NewWithT(t)
	text, matching := numberedLines(4000, 2)
	f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{
		{"a", text, tar.TypeReg},
		{"b", text, tar.TypeReg},
		{"c", "other\n", tar.TypeReg},
		{"d", text, tar.TypeReg},
	}))
	parsed := f.parse(t, readFluxArtifactFilesInput{Grep: "match"})
	g.Expect(parsed.Truncated).To(BeTrue())
	g.Expect(parsed.Omitted).To(Equal([]string{"b", "d"}))
	g.Expect(parsed.FilesMatched).To(Equal(3))
	g.Expect(parsed.MatchLines).To(HaveValue(Equal(3 * len(matching))))
	g.Expect(parsed.Files).To(HaveLen(1))
	g.Expect(parsed.Files[0]).To(HaveKeyWithValue("matchLines", len(matching)))
	g.Expect(parsed.Files[0]).To(HaveKeyWithValue("matchLinesReturned", len(matchingLines(parsed.Files[0]["matches"].(string)))))
}

func TestReadArtifactCount(t *testing.T) {
	g := NewWithT(t)
	text, matching := numberedLines(4000, 2)
	f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{
		{"a", text, tar.TypeReg},
		{"b", "other\n", tar.TypeReg},
		{"c", "match\n", tar.TypeReg},
		{"image", "match\x00", tar.TypeReg},
	}))
	// max_bytes is ignored, whatever its value.
	for _, maxBytes := range []*float64{nil, new(1.0), new(0.0)} {
		parsed := f.parse(t, readFluxArtifactFilesInput{Grep: "match", Count: true, MaxBytes: maxBytes})
		g.Expect(parsed.Truncated).To(BeFalse())
		g.Expect(parsed.FilesMatched).To(Equal(2))
		g.Expect(parsed.MatchLines).To(HaveValue(Equal(len(matching) + 1)))
		g.Expect(parsed.Files).To(Equal([]map[string]any{
			{"path": "a", "size": len(text), "lines": 4000, "matchLines": len(matching)},
			{"path": "c", "size": len("match\n"), "lines": 1, "matchLines": 1},
		}))
	}
	parsed := f.parse(t, readFluxArtifactFilesInput{Grep: "absent", Count: true})
	g.Expect(parsed.Files).To(BeEmpty())
	g.Expect(parsed.MatchLines).To(HaveValue(Equal(0)))

	files := make([]testArchiveFile, 0, 1000)
	for i := range cap(files) {
		files = append(files, testArchiveFile{fmt.Sprintf("apps/app-%04d/config.yaml", i), "match\nother\nmatch\n", tar.TypeReg})
	}
	f = newArtifactFixtureWith(t, buildTestArchive(t, files))
	input := readFluxArtifactFilesInput{Grep: "match", Count: true}
	parsed = f.parse(t, input)
	g.Expect(parsed.Truncated).To(BeTrue())
	g.Expect(parsed.Omitted).To(HaveLen(artifactOmittedLimit))
	g.Expect(len(parsed.Files) + parsed.OmittedTotal).To(Equal(len(files)))
	g.Expect(parsed.MatchLines).To(HaveValue(Equal(2 * len(files))))
	_, entries, _ := strings.Cut(f.read(t, input, false), "\nfiles:\n")
	g.Expect(len(entries)).To(BeNumerically("<=", artifactContentLimit))
}

// TestReadArtifactCutFilesBudget checks that the fields of a cut file count
// towards the response limit when max_bytes cuts every file.
func TestReadArtifactCutFilesBudget(t *testing.T) {
	text, matching := numberedLines(20, 1)
	files := make([]testArchiveFile, 0, 400)
	for i := range cap(files) {
		files = append(files, testArchiveFile{fmt.Sprintf("apps/app-%04d/config.yaml", i), text, tar.TypeReg})
	}
	f := newArtifactFixtureWith(t, buildTestArchive(t, files))
	// Two whole lines fit, with or without their prefix.
	maxBytes := new(float64(len(matching[0]) + len(matching[1])))
	for _, input := range []readFluxArtifactFilesInput{
		{Paths: []string{"apps/**"}, MaxBytes: maxBytes},
		{Paths: []string{"apps/**"}, MaxBytes: maxBytes, Grep: "match"},
	} {
		t.Run("grep "+input.Grep, func(t *testing.T) {
			g := NewWithT(t)
			data := f.read(t, input, false)
			_, entries, found := strings.Cut(data, "\nfiles:\n")
			g.Expect(found).To(BeTrue())
			g.Expect(len(entries)).To(BeNumerically("<=", artifactContentLimit))

			var parsed parsedArtifactRead
			g.Expect(yamlv3.Unmarshal([]byte(data), &parsed)).To(Succeed())
			g.Expect(parsed.Omitted).To(HaveLen(artifactOmittedLimit))
			g.Expect(len(parsed.Files) + parsed.OmittedTotal).To(Equal(len(files)))
			// The files are left out because the response is full.
			g.Expect(len(entries)).To(BeNumerically(">", artifactContentLimit*9/10))
			for _, file := range parsed.Files {
				g.Expect(file).To(HaveKeyWithValue("truncated", true))
				g.Expect(file).To(HaveKeyWithValue("nextStartLine", file["lastLine"].(int)+1))
				if input.Grep == "" {
					g.Expect(file).NotTo(HaveKey("matchLinesReturned"))
				} else {
					g.Expect(file).To(HaveKeyWithValue("matchLinesReturned", 2))
				}
			}
		})
	}
}

// TestReadArtifactCutFilesFit checks that a cut file is returned only when its
// metadata and its text both fit what is left of the response.
func TestReadArtifactCutFilesFit(t *testing.T) {
	g := NewWithT(t)
	const line = "config line\n"
	files := make([]testArchiveFile, 0, 300)
	for i := range cap(files) {
		files = append(files, testArchiveFile{fmt.Sprintf("%04d", i), line + line, tar.TypeReg})
	}
	metadata := len(files[0].name) + artifactFileOverhead + artifactNextStartLineOverhead
	entry := metadata + len(line) + artifactLineIndent
	// The space left after the last whole entry holds the metadata of one more, and not its text.
	g.Expect(artifactContentLimit % entry).To(BeNumerically(">=", metadata))

	f := newArtifactFixtureWith(t, buildTestArchive(t, files))
	parsed := f.parse(t, readFluxArtifactFilesInput{Paths: []string{"*"}, MaxBytes: new(float64(len(line)))})
	g.Expect(parsed.Files).To(HaveLen(artifactContentLimit / entry))
	g.Expect(parsed.Omitted).To(HaveLen(len(files) - len(parsed.Files)))
	for _, file := range parsed.Files {
		g.Expect(file).To(HaveKeyWithValue("content", line))
		g.Expect(file).To(HaveKeyWithValue("nextStartLine", 2))
	}
}

func TestReadArtifactExactPath(t *testing.T) {
	g := NewWithT(t)
	f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{
		{"a*", "star\ntwo\n", tar.TypeReg},
		{"ab", "letter\n", tar.TypeReg},
		{"dir/[x", "open\ntwo\n", tar.TypeReg},
		{"{a,b}", "braces\ntwo\n", tar.TypeReg},
		{"a?", "question\ntwo\n", tar.TypeReg},
	}))
	for path, first := range map[string]string{"a*": "star", "./dir/[x": "open", "/{a,b}": "braces", "a?": "question"} {
		parsed := f.parse(t, readFluxArtifactFilesInput{Paths: []string{path}})
		g.Expect(parsed.Files).To(HaveLen(1), path)
		g.Expect(parsed.Files[0]).To(HaveKeyWithValue("content", first+"\ntwo\n"))
		parsed = f.parse(t, readFluxArtifactFilesInput{Paths: []string{path}, StartLine: new(2.0)})
		g.Expect(parsed.Files).To(HaveLen(1), path)
		g.Expect(parsed.Files[0]).To(HaveKeyWithValue("excerpt", "2:\ttwo\n"))
	}
}

func TestReadArtifactExactPathInList(t *testing.T) {
	g := NewWithT(t)
	f := newArtifactFixtureWith(t, buildTestArchive(t, []testArchiveFile{
		{"app/[id]/page.yaml", "match id\n", tar.TypeReg},
		{"app/i/page.yaml", "match i\n", tar.TypeReg},
		{"dir/[x", "match open\n", tar.TypeReg},
		{"other.yaml", "match other\n", tar.TypeReg},
	}))
	contents := func(paths ...string) map[string]any {
		found := map[string]any{}
		for _, file := range f.parse(t, readFluxArtifactFilesInput{Paths: paths}).Files {
			found[file["path"].(string)] = file["content"]
		}
		return found
	}
	g.Expect(contents("app/[id]/page.yaml", "other.yaml")).To(Equal(map[string]any{
		"app/[id]/page.yaml": "match id\n", "other.yaml": "match other\n",
	}))
	// The name of a file can be an invalid pattern.
	g.Expect(contents("dir/[x")).To(Equal(map[string]any{"dir/[x": "match open\n"}))
	g.Expect(contents("dir/[x", "other.yaml")).To(Equal(map[string]any{
		"dir/[x": "match open\n", "other.yaml": "match other\n",
	}))
	// A path that names no file is a glob.
	g.Expect(contents("app/[ij]/page.yaml", "other.yaml")).To(Equal(map[string]any{
		"app/i/page.yaml": "match i\n", "other.yaml": "match other\n",
	}))

	parsed := f.parse(t, readFluxArtifactFilesInput{Paths: []string{"app/[id]/page.yaml", "other.yaml"}, Grep: "match", Count: true})
	g.Expect(parsed.Files).To(HaveLen(2))
	g.Expect(parsed.Files[0]).To(HaveKeyWithValue("path", "app/[id]/page.yaml"))
	g.Expect(parsed.Files[1]).To(HaveKeyWithValue("path", "other.yaml"))

	g.Expect(f.read(t, readFluxArtifactFilesInput{Paths: []string{"other.yaml", "dir/[y"}}, true)).To(Equal("invalid pattern dir/[y"))
}

// expiringContext is cancelled after a number of checks.
type expiringContext struct {
	context.Context
	checks int
}

// Err counts down the checks and then reports a cancelled context.
func (c *expiringContext) Err() error {
	if c.checks == 0 {
		return context.Canceled
	}
	c.checks--
	return nil
}

func TestReadTextCancelled(t *testing.T) {
	text, _ := numberedLines(5*artifactScanLines, 1)
	match := regexp.MustCompile("match")
	for _, tc := range []struct {
		name string
		opts artifactReadOptions
	}{
		{"read", artifactReadOptions{start: 1, maxBytes: math.MaxInt}},
		{"skip to the range", artifactReadOptions{start: 4 * artifactScanLines, maxBytes: 1, ranged: true}},
		{"search", artifactReadOptions{start: 1, maxBytes: math.MaxInt, grep: match}},
		{"search after the cut", artifactReadOptions{start: 1, maxBytes: 100, grep: match}},
		{"search with no match", artifactReadOptions{start: 1, maxBytes: 100, grep: regexp.MustCompile("absent")}},
		{"count", artifactReadOptions{start: 1, grep: match, count: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.end = math.MaxInt
			for checks := range 3 {
				var file artifactReadFile
				_, _, err := file.readText(&expiringContext{t.Context(), checks}, text, tc.opts, math.MaxInt)
				NewWithT(t).Expect(err).To(MatchError(context.Canceled))
			}
		})
	}
}

func TestReadArtifactToolTexts(t *testing.T) {
	g := NewWithT(t)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	NewManager(nil, time.Second, false, true, false).RegisterTools(server, true)
	st, ct := mcp.NewInMemoryTransports()
	_, err := server.Connect(t.Context(), st, nil)
	g.Expect(err).NotTo(HaveOccurred())
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(t.Context(), ct, nil)
	g.Expect(err).NotTo(HaveOccurred())
	defer session.Close()
	result, err := session.ListTools(t.Context(), &mcp.ListToolsParams{})
	g.Expect(err).NotTo(HaveOccurred())
	index := slices.IndexFunc(result.Tools, func(tool *mcp.Tool) bool { return tool.Name == ToolReadFluxArtifactFiles })
	g.Expect(index).To(BeNumerically(">=", 0))
	tool := result.Tools[index]
	g.Expect(tool.Description).To(Equal("Reads or searches files in the artifact of a Flux source, or of the source a Kustomization or HelmRelease consumes. Whole files return content; start_line/end_line returns excerpt and grep returns matches with synthetic line-number prefixes (<line>: or <line>- and a tab, with -- between grep groups) that are not part of the file. Output is capped at ~32 KiB per call: a truncated file with more left reports nextStartLine (repeat the call on that path alone with start_line set to it, at the same artifact revision), and files that do not fit are listed in omitted."))
	properties := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
	for name, description := range map[string]string{
		"start_line": "1-based first line to return or search (default 1). Requires a single literal path in paths.",
		"end_line":   "1-based last line to return or search, inclusive (defaults to end of file). Same restriction as start_line.",
		"count":      "Return the number of matching lines per file instead of the lines. Requires grep; not with context.",
	} {
		g.Expect(properties[name]).To(HaveKeyWithValue("description", description))
	}
}
