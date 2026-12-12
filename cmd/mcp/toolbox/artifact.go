// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package toolbox

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/k8s"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/artifact"
)

// artifactArchive indexes regular files, symlinks, and directory descendant counts for one call.
type artifactArchive struct {
	k8s.ArtifactContext
	files map[string]archiveFile
	dirs  map[string]int
}

// archiveFile holds tar header metadata, and the text and binary flag of the
// regular files read during unpacking.
type archiveFile struct {
	size    int64
	text    string
	binary  bool
	symlink bool
}

// artifactKind validates the object reference and returns the canonical kind for resolution.
func artifactKind(kind, namespace, name string) (string, error) {
	if kind == "" || name == "" || namespace == "" {
		return "", errors.New("kind, name and namespace are required")
	}
	info, err := fluxcdv1.FindFluxKindInfo(kind)
	if err != nil || !strings.EqualFold(info.Name, kind) {
		return "", fmt.Errorf("unsupported kind %s", kind)
	}
	if info.Name == fluxcdv1.FluxHelmRepositoryKind {
		return "", errors.New("HelmRepository is not supported; use the HelmChart or the HelmRelease")
	}
	if info.Name != fluxcdv1.FluxKustomizationKind && info.Name != fluxcdv1.FluxHelmReleaseKind && !slices.Contains(artifact.DownloadableKinds, info.Name) {
		return "", fmt.Errorf("unsupported kind %s", kind)
	}
	return info.Name, nil
}

// loadArtifact resolves the validated reference and fetches its archive, retaining
// only selected text. A nil predicate reads tar headers only.
func (m *Manager) loadArtifact(ctx context.Context, kind, namespace, name string, keepText func(name string) bool) (*artifactArchive, error) {
	client, err := m.kubeClient.GetClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get Kubernetes client: %w", err)
	}
	resolved, err := client.ResolveArtifact(ctx, kind, namespace, name)
	if err != nil {
		return nil, err
	}
	url := resolved.Artifact.URL
	body, _, err := artifact.Fetch(ctx, m.artifactClient, url, artifact.MaxSize)
	if err != nil {
		return nil, fmt.Errorf("%s: fetch %s: %w", resolved.Source.Object, url, err)
	}
	defer body.Close()
	// Leave one byte beyond the enforced limit so gzip can always read to EOF.
	compressed := &io.LimitedReader{R: body, N: artifact.MaxSize + 1}
	archive := &artifactArchive{
		ArtifactContext: *resolved,
		files:           make(map[string]archiveFile),
		dirs:            map[string]int{".": 0},
	}
	if err := archive.unpack(compressed, 100<<20, keepText); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			err = fmt.Errorf("%w: limit %d bytes", artifact.ErrTooLarge, artifact.MaxSize)
		}
		return nil, fmt.Errorf("%s: fetch %s: %w", resolved.Source.Object, url, err)
	}
	archive.Artifact.ArchiveSize = int(artifact.MaxSize + 1 - compressed.N)
	return archive, nil
}

// unpack limits both the entire gzip stream and the logical sizes of tar entries.
// It consumes the gzip trailer to verify the checksum even after the final tar entry.
// Only regular files matching keepText are read and classified; the others,
// and all files when keepText is nil, keep the size from their tar header.
func (a *artifactArchive) unpack(compressed io.Reader, maxSize int64, keepText func(name string) bool) error {
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return err
	}
	defer gz.Close()
	limited := &io.LimitedReader{R: gz, N: maxSize + 1}
	tr := tar.NewReader(limited)
	remaining := maxSize
	for {
		h, err := tr.Next()
		if limited.N == 0 {
			break
		}
		if err == io.EOF {
			break
		}
		if err != nil && !errors.Is(err, tar.ErrInsecurePath) {
			return err
		}
		if h.Size > remaining {
			return fmt.Errorf("uncompressed artifact exceeds %d bytes", maxSize)
		}
		remaining -= h.Size
		name := path.Clean(h.Name)
		if !fs.ValidPath(name) || name == "." {
			continue
		}
		file := archiveFile{size: h.Size}
		switch h.Typeflag {
		case tar.TypeDir:
			a.dirs[name] = 0
		case tar.TypeSymlink:
			file.symlink = true
			a.files[name] = file
		case tar.TypeReg:
			if keepText != nil && keepText(name) {
				b, err := io.ReadAll(tr)
				if limited.N == 0 {
					return fmt.Errorf("uncompressed artifact exceeds %d bytes", maxSize)
				}
				if err != nil {
					return err
				}
				file.text, file.binary = artifactText(b)
			}
			a.files[name] = file
		default:
			continue
		}
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if _, ok := a.dirs[dir]; ok {
				break
			}
			a.dirs[dir] = 0
		}
	}
	_, err = io.Copy(io.Discard, limited)
	if limited.N == 0 {
		return fmt.Errorf("uncompressed artifact exceeds %d bytes", maxSize)
	}
	for name := range a.files {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			a.dirs[dir]++
		}
	}
	return err
}

// artifactText returns the text of a file with CRLF normalized to LF and a
// leading byte order mark removed. A file that is not UTF-8, or that holds a
// control character other than tab and line feed after the normalization, a
// Unicode line or paragraph separator, or the noncharacter U+FFFE or U+FFFF, is binary.
func artifactText(b []byte) (string, bool) {
	if !utf8.Valid(b) {
		return "", true
	}
	text := strings.TrimPrefix(strings.ReplaceAll(string(b), "\r\n", "\n"), "\uFEFF")
	if strings.IndexFunc(text, func(r rune) bool {
		return (unicode.IsControl(r) && r != '\t' && r != '\n') ||
			r == '\u2028' || r == '\u2029' || r == '\uFEFF' || r == '\uFFFE' || r == '\uFFFF'
	}) >= 0 {
		return "", true
	}
	return text, false
}

// artifactPath canonicalizes a user path relative to the artifact root.
func artifactPath(p string) string { return path.Clean(strings.TrimLeft(p, "/")) }

// artifactInteger applies an optional numeric argument's default and inclusive bounds.
func artifactInteger(name string, value *float64, fallback, low, high int) (int, error) {
	if value == nil {
		return fallback, nil
	}
	n := int(*value)
	if float64(n) != *value || n < low || n > high {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", name, low, high)
	}
	return n, nil
}
