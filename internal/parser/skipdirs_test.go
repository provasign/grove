package parser

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// SwiftPM's .build holds build output and the checkouts of the packages a
// project depends on: skipped unless git tracks a file in it, like bin,
// dist and target.
func TestDirSkipperSwiftBuildDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	for _, f := range []string{".build/checkouts/dep/src/a.c", "kept/.build/gen.c", "Package.swift"} {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("// x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "kept/.build/gen.c", "Package.swift"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	s := NewDirSkipper(root)
	if !s.Skip(".build", ".build") {
		t.Error("an untracked .build is not skipped")
	}
	if s.Skip("kept/.build", ".build") {
		t.Error("a .build with a tracked file is skipped")
	}
	var none *DirSkipper
	if !none.Skip(".build", ".build") {
		t.Error("without git, .build is not skipped")
	}
}
