package parser

import (
	"context"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/provasign/grove/internal/gitcmd"
)

// DirSkipper decides which directories a repository walk skips. Some names
// are always tool state or third-party trees. Others (bin, dist, target,
// .build) usually hold build output, but not always: Cargo's src/bin/*.rs, a C
// project's tests/bin/*.c and a checked-in dist/ are source. Those are
// skipped only when git tracks nothing in them; skipping by name alone left
// tracked source out of the index with no trace (jansson test/bin,
// 2026-10-14).
type DirSkipper struct {
	tracked map[string]bool // repo-relative dirs holding a git-tracked file
}

// NewDirSkipper reads root's tracked files once. Outside a git repository
// (or without git) the name rule alone applies.
func NewDirSkipper(root string) *DirSkipper {
	s := &DirSkipper{}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := gitcmd.Output(ctx, root, "ls-files", "-z")
	if err != nil {
		return s
	}
	s.tracked = map[string]bool{}
	for _, f := range strings.Split(string(out), "\x00") {
		for dir := path.Dir(f); dir != "." && dir != "/" && !s.tracked[dir]; dir = path.Dir(dir) {
			s.tracked[dir] = true
		}
	}
	return s
}

// Skip reports whether the directory rel (repo-relative) named name is
// skipped.
func (s *DirSkipper) Skip(rel, name string) bool {
	switch name {
	case ".git", ".grove", ".cache", ".venv", ".tox", ".next", ".idea",
		"node_modules", "vendor", "__pycache__",
		"coverage", ".pytest_cache", ".mypy_cache", ".ruff_cache":
		return true
	case "dist", "bin", "target", ".build", "vcpkg_installed":
		// .build is SwiftPM's: build output and the checkouts of the
		// packages the project depends on. vcpkg_installed is the
		// packages vcpkg installed for the project.
		return s == nil || !s.tracked[filepath.ToSlash(rel)]
	}
	return false
}

// relOf is p relative to root with forward slashes, or p when it is not
// under root.
func relOf(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return filepath.ToSlash(p)
	}
	return filepath.ToSlash(rel)
}
