package grove

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// R-P: a repository that ships ".grove" as a symlink (git stores symlinks)
// sends everything Grove does in its index directory to the link's target:
// the database, a .gitignore of "*", chmod 0700, and the removal of the
// directories "home" and "go-build" (native.CleanupLegacyCaches).
func TestLinkedFolderIsLeftAlone(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(base, "victim-dir") // any directory the user can write
	put(t, victim, "home/precious.txt", "not Grove's\n")
	put(t, victim, "go-build/also.txt", "not Grove's\n")
	put(t, victim, "notes.txt", "x\n")
	if err := os.Chmod(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "repo")
	put(t, root, "a.go", "package a\n\nfunc A() {}\n")
	if err := os.Symlink("../victim-dir", filepath.Join(root, ".grove")); err != nil {
		t.Skip(err)
	}
	native := false
	e, err := Open(context.Background(), Config{RepoRoot: root, OneShot: true, Untrusted: true, NativeAnalyzers: &native})
	if err == nil {
		if _, err := e.Index(context.Background(), ""); err != nil {
			t.Fatal(err)
		}
		e.Close()
		t.Error("a repository whose .grove is a link was opened")
	} else if !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("the error does not say why: %v", err)
	}
	if _, err := RemoveIndex(context.Background(), root); err == nil {
		t.Error("an index was removed through the link")
	}

	entries, _ := os.ReadDir(victim)
	var names []string
	for _, en := range entries {
		names = append(names, en.Name())
	}
	sort.Strings(names)
	info, _ := os.Stat(victim)
	t.Logf("the directory outside the repository now holds: %s (mode %v)", strings.Join(names, " "), info.Mode().Perm())
	if _, err := os.Stat(filepath.Join(victim, "home", "precious.txt")); err != nil {
		t.Errorf("victim-dir/home was deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(victim, "go-build", "also.txt")); err != nil {
		t.Errorf("victim-dir/go-build was deleted: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(victim, ".gitignore")); err == nil {
		t.Errorf("a .gitignore was written there: %q", b)
	}
	if _, err := os.Stat(filepath.Join(victim, "grove.db")); err == nil {
		t.Errorf("the index database was written there")
	}
	// Windows has no such permissions: every folder reads as 0777.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Errorf("its mode was changed from 0755 to %v", info.Mode().Perm())
	}
}
