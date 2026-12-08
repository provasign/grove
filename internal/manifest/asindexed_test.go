package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Answers keep the versions the index was built against. A go.mod bump
// since shows the current version beside the indexed one; a go.work that
// now uses the module (the index was built without one) is named.
func TestResolvedAsIndexed(t *testing.T) {
	parent, _ := filepath.EvalSymlinks(t.TempDir())
	root := filepath.Join(parent, "app")
	write := func(rel, body string) {
		p := filepath.Join(parent, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("app/go.mod", "module example.com/app\n\ngo 1.22\n\nrequire example.com/lib v1.0.0\n")
	WriteResolvedAtIndex(root)
	write("app/go.mod", "module example.com/app\n\ngo 1.22\n\nrequire example.com/lib v1.2.0\n")
	write("go.work", "go 1.22\n\nuse ./app\n")
	var lib Resolved
	for _, d := range ResolvedAsIndexed(root) {
		if d.Name == "example.com/lib" {
			lib = d
		}
	}
	if lib.Version != "v1.0.0" || lib.Current != "v1.2.0" {
		t.Errorf("lib = %+v, want indexed v1.0.0 with current v1.2.0", lib)
	}
	if !strings.Contains(lib.Note, "built without a go.work") {
		t.Errorf("workspace change not shown: %q", lib.Note)
	}
	// No record: the current files.
	if err := os.Remove(filepath.Join(root, ".grove", ResolvedAtIndexFile)); err != nil {
		t.Fatal(err)
	}
	for _, d := range ResolvedAsIndexed(root) {
		if d.Name == "example.com/lib" && (d.Version != "v1.2.0" || d.Current != "") {
			t.Errorf("without a record = %+v", d)
		}
	}
}
