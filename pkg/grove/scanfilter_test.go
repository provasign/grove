package grove

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The scans a query runs over the files read no file the index leaves out:
// one ignored, a secret one, or either through a link.
func TestScansReadWhatTheIndexReads(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, ".gitignore", "generated/\n")
	put(t, root, "app.py", "class Widget:\n    size = 1\n\n\ndef use(w):\n    return Widget, w.size\n")
	put(t, root, "generated/gen.py", "x = Widget\ny = w.size\n")
	put(t, root, ".env", "KEY = Widget\n")
	if err := os.Symlink(".env", filepath.Join(root, "settings.py")); err != nil {
		t.Skip(err)
	}
	outside := filepath.Join(t.TempDir(), "other.py")
	if err := os.WriteFile(outside, []byte("z = Widget\nz.size\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "other.py")); err != nil {
		t.Fatal(err)
	}
	native := false
	e, err := Open(context.Background(), Config{RepoRoot: root, OneShot: true, NativeAnalyzers: &native})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := e.Index(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	res, err := e.References(context.Background(), "Widget")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Refs) == 0 {
		t.Error("no reference found in app.py")
	}
	var files []string
	for _, r := range res.Refs {
		files = append(files, r.File)
	}
	occs, _ := e.memberScanner()("size", []string{"python"})
	if len(occs) == 0 {
		t.Error("no use of size found in app.py")
	}
	for _, o := range occs {
		files = append(files, o.File)
	}
	if got := strings.Join(files, " "); strings.Contains(got, "gen.py") || strings.Contains(got, "settings.py") || strings.Contains(got, "other.py") {
		t.Errorf("read: %s", got)
	}
}
