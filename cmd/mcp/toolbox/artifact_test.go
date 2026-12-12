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
		for _, tool := range []string{ToolListFluxArtifactFiles, ToolReadFluxArtifactFiles} {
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
	g.Expect(text).To(ContainSubstring("filesSearched: 4\nfilesMatched: 1\nfiles:"))
	g.Expect(text).To(HaveSuffix("    matches: |\n      1-\tone\n      2:\tTwo\n      3-\tthree\n      --\n      6-\tsix\n      7:\ttWo\n"))
	input = readFluxArtifactFilesInput{Paths: []string{"apps/a.yaml"}, MaxBytes: new(9.0)}
	g.Expect(f.read(t, input, false)).To(HaveSuffix("    truncated: true\n    lastLine: 2\n    content: |\n      one\n      Two\n"))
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
		{readFluxArtifactFilesInput{Grep: "x", StartLine: new(1.0)}, "start_line and end_line need a single file path, not a glob, and no grep"},
		{readFluxArtifactFilesInput{Paths: []string{"a", "b"}, EndLine: new(1.0)}, "start_line and end_line need a single file path"},
		{readFluxArtifactFilesInput{Paths: []string{"**/file"}, StartLine: new(1.0)}, "start_line and end_line need a single file path"},
		{readFluxArtifactFilesInput{Paths: []string{"large"}, StartLine: new(0.0)}, "start_line must be an integer"},
		{readFluxArtifactFilesInput{Paths: []string{"large"}, EndLine: new(1.5)}, "end_line must be an integer"},
		{readFluxArtifactFilesInput{Paths: []string{"large"}, StartLine: new(3.0), EndLine: new(2.0)}, "start_line is after end_line"},
		{readFluxArtifactFilesInput{Paths: []string{"large"}, StartLine: new(2.0)}, "start_line is past the end"},
		{readFluxArtifactFilesInput{Paths: make([]string, artifactPathsLimit+1)}, "at most 100 paths are allowed"},
	} {
		NewWithT(t).Expect(f.read(t, tc.input, true)).To(ContainSubstring(tc.err))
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
	_, cut, err := file.readText(text, artifactReadOptions{start: 1, end: math.MaxInt, maxBytes: 100}, 100)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cut).To(BeTrue())
	// The line does not fit max_bytes, so max_bytes cuts it whatever the budget.
	file = artifactReadFile{}
	_, cut, err = file.readText(text, artifactReadOptions{start: 1, end: math.MaxInt, maxBytes: 50}, 60)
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
