// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package agentops

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// findRepoRoot returns the closest ancestor of dir (including dir) with a .git
// entry, or dir if there is none. dir must be an absolute, resolved path.
func findRepoRoot(dir string) (string, error) {
	for path := dir; ; path = filepath.Dir(path) {
		_, err := os.Lstat(filepath.Join(path, ".git"))
		if err == nil {
			return path, nil
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("finding repository root: %w", err)
		}
		if filepath.Dir(path) == path {
			return dir, nil
		}
	}
}

// checkSymlinks reports whether dir contains links. It follows linked directories
// and rejects unresolved links, cycles, targets outside root and links into .git.
func checkSymlinks(root, dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return false, err
	}

	found := false
	stack := make(map[string]bool)
	var walk func(path, name string, mode os.FileMode, linked bool) error
	walk = func(path, name string, mode os.FileMode, linked bool) error {
		if linked && strings.EqualFold(filepath.Base(name), ".git") {
			return fmt.Errorf("linked directory contains .git entry at %s", name)
		}
		if mode&os.ModeSymlink != 0 {
			found = true
			linked = true
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return archivePathError("resolving symlink", name, err)
			}
			rel, err := filepath.Rel(root, target)
			if err != nil || !filepath.IsLocal(rel) {
				return fmt.Errorf("symlink %s resolves outside root %s", name, root)
			}
			for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
				if strings.EqualFold(part, ".git") {
					return fmt.Errorf("symlink %s resolves to a .git entry", name)
				}
			}
			info, err := os.Stat(target)
			if err != nil {
				return archivePathError("checking symlink", name, err)
			}
			path, mode = target, info.Mode()
		}
		if !mode.IsDir() {
			return nil
		}
		if stack[path] {
			return fmt.Errorf("directory cycle at %s", name)
		}
		stack[path] = true
		defer delete(stack, path)

		entries, err := os.ReadDir(path)
		if err != nil {
			return archivePathError("reading directory", name, err)
		}
		for _, entry := range entries {
			if err := walk(filepath.Join(path, entry.Name()), filepath.Join(name, entry.Name()), entry.Type(), linked); err != nil {
				return err
			}
		}
		return nil
	}
	err = walk(dir, filepath.Base(dir), info.Mode(), false)
	return found, err
}

// archivePathError reports a filesystem error using the path in the archive.
func archivePathError(op, name string, err error) error {
	if e, ok := err.(*os.PathError); ok {
		err = e.Err
	}
	return fmt.Errorf("%s %s: %w", op, name, err)
}
