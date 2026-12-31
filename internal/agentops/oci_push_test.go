// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package agentops

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"

	fluxtar "github.com/fluxcd/pkg/tar"
	. "github.com/onsi/gomega"
)

// extractTarEntries decompresses tar+gzip data and returns the list of entry names.
func extractTarEntries(t *testing.T, data []byte) []string {
	t.Helper()
	g := NewWithT(t)

	gr, err := gzip.NewReader(bytes.NewReader(data))
	g.Expect(err).ToNot(HaveOccurred())
	defer gr.Close()

	tr := tar.NewReader(gr)
	var entries []string
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		g.Expect(err).ToNot(HaveOccurred())
		entries = append(entries, header.Name)
	}
	return entries
}

func TestBuildArtifact(t *testing.T) {
	g := NewWithT(t)

	dir := t.TempDir()
	g.Expect(os.MkdirAll(filepath.Join(dir, "skill-a"), 0o755)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "skill-a", "SKILL.md"), []byte("# skill-a"), 0o644)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "skill-a", "instructions.md"), []byte("do stuff"), 0o644)).To(Succeed())

	data, err := BuildArtifact(dir, []string{"skill-a"})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(data).ToNot(BeEmpty())

	// Verify normalized headers on all entries.
	gr, err := gzip.NewReader(bytes.NewReader(data))
	g.Expect(err).ToNot(HaveOccurred())
	defer gr.Close()

	tr := tar.NewReader(gr)
	var entries []string
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		g.Expect(err).ToNot(HaveOccurred())
		entries = append(entries, header.Name)
		g.Expect(header.Uid).To(Equal(0))
		g.Expect(header.Gid).To(Equal(0))
		g.Expect(header.Uname).To(BeEmpty())
		g.Expect(header.Gname).To(BeEmpty())
		g.Expect(header.ModTime.Unix()).To(BeNumerically("<=", 0))
	}

	g.Expect(entries).To(ContainElement("skill-a"))
	g.Expect(entries).To(ContainElement("skill-a/SKILL.md"))
	g.Expect(entries).To(ContainElement("skill-a/instructions.md"))
}

// artifactFile holds the contents and mode of a regular file in a test archive.
type artifactFile struct {
	content string
	mode    os.FileMode
}

// readArtifactFiles reads regular files and checks the type of every tar entry.
func readArtifactFiles(t *testing.T, data []byte) map[string]artifactFile {
	t.Helper()
	g := NewWithT(t)
	gr, err := gzip.NewReader(bytes.NewReader(data))
	g.Expect(err).ToNot(HaveOccurred())
	defer gr.Close()

	tr := tar.NewReader(gr)
	files := make(map[string]artifactFile)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return files
		}
		g.Expect(err).ToNot(HaveOccurred())
		if header.Typeflag == tar.TypeDir {
			continue
		}
		g.Expect(header.Typeflag).To(Equal(byte(tar.TypeReg)), header.Name)
		content, err := io.ReadAll(tr)
		g.Expect(err).ToNot(HaveOccurred())
		files[header.Name] = artifactFile{string(content), header.FileInfo().Mode()}
	}
}

func TestBuildArtifactResolvesSymlinks(t *testing.T) {
	tests := []struct {
		name     string
		link     string
		target   string
		wantPath string
		wantText string
		absolute bool
	}{
		{name: "file in skill", link: "guide", target: "guide.md", wantPath: "guide", wantText: "guide"},
		{name: "file in repository", link: "api", target: "../../docs/api.md", wantPath: "api", wantText: "api"},
		{name: "directory", link: "references", target: "../../docs", wantPath: "references/api.md", wantText: "api"},
		{name: "link in linked directory", link: "references", target: "../../docs", wantPath: "references/alias", wantText: "api"},
		{name: "symlinked SKILL.md", link: "SKILL.md", target: "guide.md", wantPath: "SKILL.md", wantText: "guide"},
		{name: "absolute link", link: "api", target: "docs/api.md", absolute: true, wantPath: "api", wantText: "api"},
		{name: "symlinked source", wantPath: "guide.md", wantText: "guide"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			root := t.TempDir()
			src := filepath.Join(root, "skills")
			skill := filepath.Join(src, "my-skill")
			docs := filepath.Join(root, "docs")
			g.Expect(os.Mkdir(filepath.Join(root, ".git"), 0o755)).To(Succeed())
			g.Expect(os.MkdirAll(skill, 0o755)).To(Succeed())
			g.Expect(os.Mkdir(docs, 0o755)).To(Succeed())
			g.Expect(os.WriteFile(filepath.Join(docs, "api.md"), []byte("api"), 0o644)).To(Succeed())
			g.Expect(os.Symlink("api.md", filepath.Join(docs, "alias"))).To(Succeed())
			g.Expect(os.WriteFile(filepath.Join(skill, "guide.md"), []byte("guide"), 0o644)).To(Succeed())
			if tt.link == "" {
				src = filepath.Join(root, "published")
				g.Expect(os.Symlink("skills", src)).To(Succeed())
			} else {
				target := tt.target
				if tt.absolute {
					target = filepath.Join(root, target)
				}
				g.Expect(os.Symlink(target, filepath.Join(skill, tt.link))).To(Succeed())
			}

			data, err := BuildArtifact(src, []string{"my-skill"})
			g.Expect(err).ToNot(HaveOccurred())
			files := readArtifactFiles(t, data)
			g.Expect(files["my-skill/"+tt.wantPath].content).To(Equal(tt.wantText))
		})
	}
}

func TestBuildArtifactSymlinkErrors(t *testing.T) {
	tests := []struct {
		name        string
		target      string
		extraLink   string
		extraTarget string
		wantPath    string
		wantError   string
		noGit       bool
	}{
		{name: "dangling link", target: "missing", wantPath: "link", wantError: "resolving symlink"},
		{name: "outside repository", target: "../../../outside", wantPath: "link", wantError: "outside root"},
		{name: "git config", target: "../../.git/config", wantPath: "link", wantError: ".git entry"},
		{name: "git config in linked directory", target: "../../docs", extraLink: "docs/config", extraTarget: "../.git/config",
			wantPath: "link/config", wantError: ".git entry"},
		{name: "repository root", target: "../..", wantPath: "link/.git", wantError: ".git entry"},
		{name: "directory cycle", target: ".", wantPath: "link", wantError: "directory cycle"},
		{name: "file cycle", target: "next", extraLink: "skills/my-skill/next", extraTarget: "link",
			wantPath: "link", wantError: "resolving symlink"},
		{name: "outside skills without repository", target: "../../docs", noGit: true, wantPath: "link", wantError: "outside root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			base, err := filepath.EvalSymlinks(t.TempDir())
			g.Expect(err).ToNot(HaveOccurred())
			root := filepath.Join(base, "repo")
			src := filepath.Join(root, "skills")
			skill := filepath.Join(src, "my-skill")
			g.Expect(os.MkdirAll(skill, 0o755)).To(Succeed())
			g.Expect(os.Mkdir(filepath.Join(root, "docs"), 0o755)).To(Succeed())
			g.Expect(os.WriteFile(filepath.Join(base, "outside"), nil, 0o644)).To(Succeed())
			if !tt.noGit {
				g.Expect(os.Mkdir(filepath.Join(root, ".git"), 0o755)).To(Succeed())
				g.Expect(os.WriteFile(filepath.Join(root, ".git", "config"), nil, 0o644)).To(Succeed())
			}
			g.Expect(os.Symlink(tt.target, filepath.Join(skill, "link"))).To(Succeed())
			if tt.extraLink != "" {
				g.Expect(os.Symlink(tt.extraTarget, filepath.Join(root, tt.extraLink))).To(Succeed())
			}

			data, err := BuildArtifact(src, []string{"my-skill"})
			g.Expect(data).To(BeNil())
			g.Expect(err).To(MatchError(HavePrefix("archiving skill my-skill: ")))
			g.Expect(err.Error()).To(ContainSubstring(filepath.Join("my-skill", tt.wantPath)))
			g.Expect(err.Error()).To(ContainSubstring(tt.wantError))
			if tt.wantError == "outside root" {
				wantRoot := root
				if tt.noGit {
					wantRoot = src
				}
				g.Expect(err.Error()).To(HaveSuffix("outside root " + wantRoot))
			}
		})
	}
}

func TestBuildArtifactSymlinkPermissions(t *testing.T) {
	g := NewWithT(t)
	root := t.TempDir()
	src := filepath.Join(root, "skills")
	skill := filepath.Join(src, "my-skill")
	scripts := filepath.Join(root, "scripts")
	g.Expect(os.Mkdir(filepath.Join(root, ".git"), 0o755)).To(Succeed())
	g.Expect(os.MkdirAll(skill, 0o755)).To(Succeed())
	g.Expect(os.Mkdir(scripts, 0o755)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(scripts, "run.sh"), []byte("#!/bin/sh\n"), 0o755)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(scripts, "notes.txt"), []byte("notes"), 0o644)).To(Succeed())
	g.Expect(os.Symlink("../../scripts/run.sh", filepath.Join(skill, "run.sh"))).To(Succeed())
	g.Expect(os.Symlink("../../scripts", filepath.Join(skill, "scripts"))).To(Succeed())

	data, err := BuildArtifact(src, []string{"my-skill"})
	g.Expect(err).ToNot(HaveOccurred())
	files := readArtifactFiles(t, data)
	extracted, installed := t.TempDir(), t.TempDir()
	g.Expect(fluxtar.Untar(bytes.NewReader(data), extracted, fluxtar.WithSkipSymlinks())).To(Succeed())
	g.Expect(CopySkillDir(filepath.Join(extracted, "my-skill"), installed)).To(Succeed())

	script, err := os.Stat(filepath.Join(scripts, "run.sh"))
	g.Expect(err).ToNot(HaveOccurred())
	exec := script.Mode() & 0o111
	g.Expect(exec).ToNot(BeZero())
	for path, want := range map[string]os.FileMode{"run.sh": exec, "scripts/run.sh": exec, "scripts/notes.txt": 0} {
		g.Expect(files).To(HaveKey("my-skill/" + path))
		g.Expect(files["my-skill/"+path].mode&0o111).To(Equal(want), path)
		info, err := os.Stat(filepath.Join(installed, path))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(info.Mode()&0o111).To(Equal(want), path)
	}
}

func TestBuildArtifactSkillWithGitFile(t *testing.T) {
	for name, withLink := range map[string]bool{"without symlinks": false, "with symlink": true} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			src := t.TempDir()
			skill := filepath.Join(src, "my-skill")
			g.Expect(os.Mkdir(skill, 0o755)).To(Succeed())
			g.Expect(os.WriteFile(filepath.Join(skill, ".git"), []byte("gitdir: ../module"), 0o644)).To(Succeed())
			g.Expect(os.WriteFile(filepath.Join(skill, "guide.md"), []byte("guide"), 0o644)).To(Succeed())
			if withLink {
				g.Expect(os.Symlink("guide.md", filepath.Join(skill, "guide"))).To(Succeed())
			}

			data, err := BuildArtifact(src, []string{"my-skill"})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(readArtifactFiles(t, data)["my-skill/.git"].content).To(Equal("gitdir: ../module"))
		})
	}
}

func TestBuildArtifactDigest(t *testing.T) {
	for name, withLink := range map[string]bool{"without symlinks": false, "with symlink": true} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			src := t.TempDir()
			names := []string{"skill-a", "skill-b"}
			g.Expect(os.Chmod(src, 0o751)).To(Succeed())
			for _, name := range names {
				dir := filepath.Join(src, name)
				g.Expect(os.Mkdir(dir, 0o755)).To(Succeed())
				g.Expect(os.Chmod(dir, 0o755)).To(Succeed())
				g.Expect(os.WriteFile(filepath.Join(dir, "guide.md"), []byte("guide"), 0o644)).To(Succeed())
			}
			guide := filepath.Join(src, "skill-a", "guide.md")
			if !withLink {
				// A direct archive preserves bits that the umask would clear on a copy.
				g.Expect(os.Chmod(guide, 0o666)).To(Succeed())
			}
			var want bytes.Buffer
			_, err := fluxtar.Tar(src, &want)
			g.Expect(err).ToNot(HaveOccurred())

			if withLink {
				g.Expect(os.Remove(guide)).To(Succeed())
				g.Expect(os.Symlink("../skill-b/guide.md", guide)).To(Succeed())
			}
			data, err := BuildArtifact(src, names)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(data).To(Equal(want.Bytes()))

			// Unselected entries do not affect either digest.
			other := filepath.Join(src, "other")
			g.Expect(os.Mkdir(other, 0o755)).To(Succeed())
			g.Expect(os.Symlink("missing", filepath.Join(other, "link"))).To(Succeed())
			data, err = BuildArtifact(src, names)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(data).To(Equal(want.Bytes()))
		})
	}
}

func TestBuildArtifactOnlyIncludesSkills(t *testing.T) {
	g := NewWithT(t)

	dir := t.TempDir()
	g.Expect(os.MkdirAll(filepath.Join(dir, "skill-a"), 0o755)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "skill-a", "SKILL.md"), []byte("# a"), 0o644)).To(Succeed())
	g.Expect(os.MkdirAll(filepath.Join(dir, "skill-b"), 0o755)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "skill-b", "SKILL.md"), []byte("# b"), 0o644)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "stray.txt"), []byte("junk"), 0o644)).To(Succeed())

	data, err := BuildArtifact(dir, []string{"skill-a"})
	g.Expect(err).ToNot(HaveOccurred())

	entries := extractTarEntries(t, data)
	g.Expect(entries).To(ContainElement("skill-a"))
	g.Expect(entries).To(ContainElement("skill-a/SKILL.md"))
	g.Expect(entries).ToNot(ContainElement("skill-b"))
	g.Expect(entries).ToNot(ContainElement("stray.txt"))
}

func TestBuildArtifactEmpty(t *testing.T) {
	g := NewWithT(t)

	_, err := BuildArtifact(t.TempDir(), nil)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("no skills to archive"))
}

func TestParseAnnotations(t *testing.T) {
	t.Run("valid key=value", func(t *testing.T) {
		g := NewWithT(t)

		annotations, err := ParseAnnotations([]string{
			"org.opencontainers.image.source=https://github.com/my-org/skills",
			"org.opencontainers.image.description=My skills",
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(annotations).To(HaveKeyWithValue("org.opencontainers.image.source", "https://github.com/my-org/skills"))
		g.Expect(annotations).To(HaveKeyWithValue("org.opencontainers.image.description", "My skills"))
	})

	t.Run("value containing equals", func(t *testing.T) {
		g := NewWithT(t)

		annotations, err := ParseAnnotations([]string{
			"key=value=with=equals",
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(annotations).To(HaveKeyWithValue("key", "value=with=equals"))
	})

	t.Run("malformed input", func(t *testing.T) {
		g := NewWithT(t)

		_, err := ParseAnnotations([]string{"noequals"})
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("key=value"))
	})
}

func TestNormalizeGitURL(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "git protocol to https",
			input:    "git://github.com/my-org/repo.git",
			expected: "https://github.com/my-org/repo",
		},
		{
			name:     "strip .git suffix",
			input:    "https://github.com/my-org/repo.git",
			expected: "https://github.com/my-org/repo",
		},
		{
			name:     "SSH to https",
			input:    "git@github.com:my-org/repo.git",
			expected: "https://github.com/my-org/repo",
		},
		{
			name:     "already https",
			input:    "https://github.com/my-org/repo",
			expected: "https://github.com/my-org/repo",
		},
		{
			name:     "strip HTTPS credentials",
			input:    "https://x-access-token:ghp_secret@github.com/my-org/repo.git",
			expected: "https://github.com/my-org/repo",
		},
		{
			name:     "strip HTTPS credentials with host port",
			input:    "https://user:secret@git.example.com:8443/my-org/repo.git",
			expected: "https://git.example.com:8443/my-org/repo",
		},
		{
			name:     "strip SSH userinfo",
			input:    "ssh://git@github.com/my-org/repo.git",
			expected: "ssh://github.com/my-org/repo",
		},
		{
			name:     "reject malformed credential URL",
			input:    "https://user:secret@github.com/%zz",
			expected: "",
		},
		{
			name:     "reject opaque credential URL",
			input:    "https:user:secret@github.com/my-org/repo.git",
			expected: "",
		},
		{
			name:     "reject hostless credential URL",
			input:    "https:///user:secret@github.com/my-org/repo.git",
			expected: "",
		},
		{
			name:     "reject hostless git SSH credential URL",
			input:    "git+ssh:///user:secret@git.example.com/my-org/repo.git",
			expected: "",
		},
		{
			name:     "reject path-like credential URL",
			input:    "https/user:secret@git.example.com/my-org/repo.git",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(NormalizeGitURL(tt.input)).To(Equal(tt.expected))
		})
	}
}
