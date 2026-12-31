// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package agentops

import (
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"
)

func TestFindRepoRoot(t *testing.T) {
	tests := []struct {
		name     string
		gitDir   string
		gitFile  string
		wantRoot string
	}{
		{name: "git directory", gitDir: ".git", wantRoot: "."},
		{name: "git file", gitFile: "nested/.git", wantRoot: "nested"},
		{name: "nested repository", gitDir: ".git", gitFile: "nested/skills/.git", wantRoot: "nested/skills"},
		{name: "no repository", wantRoot: "nested/skills"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			base, err := filepath.EvalSymlinks(t.TempDir())
			g.Expect(err).ToNot(HaveOccurred())
			dir := filepath.Join(base, "nested", "skills")
			g.Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
			if tt.gitDir != "" {
				g.Expect(os.Mkdir(filepath.Join(base, tt.gitDir), 0o755)).To(Succeed())
			}
			if tt.gitFile != "" {
				g.Expect(os.WriteFile(filepath.Join(base, tt.gitFile), []byte("gitdir: ../worktree"), 0o644)).To(Succeed())
			}

			root, err := findRepoRoot(dir)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(root).To(Equal(filepath.Join(base, tt.wantRoot)))
		})
	}
}

func TestCheckSymlinks(t *testing.T) {
	g := NewWithT(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	g.Expect(err).ToNot(HaveOccurred())
	skill := filepath.Join(root, "my-skill")
	docs := filepath.Join(root, "docs")
	g.Expect(os.Mkdir(skill, 0o755)).To(Succeed())
	g.Expect(os.Mkdir(docs, 0o755)).To(Succeed())

	found, err := checkSymlinks(root, skill)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(found).To(BeFalse())

	for _, name := range []string{"docs", "references"} {
		g.Expect(os.Symlink("../docs", filepath.Join(skill, name))).To(Succeed())
	}
	found, err = checkSymlinks(root, skill)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(found).To(BeTrue())

	g.Expect(os.WriteFile(filepath.Join(docs, ".GiT"), nil, 0o644)).To(Succeed())
	_, err = checkSymlinks(root, skill)
	g.Expect(err).To(MatchError(ContainSubstring(filepath.Join("my-skill", "docs", ".GiT"))))
}
