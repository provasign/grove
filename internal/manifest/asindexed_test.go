package manifest

import (
	"encoding/json"
	"os"
	"os/exec"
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

// Review acceptance test: a go.work replace is the version built. The
// result agrees with go list's selection, and no note carries the
// replacement's machine path.
func TestGoWorkReplaceIsSelected(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not available")
	}
	parent, _ := filepath.EvalSymlinks(t.TempDir())
	write := func(rel, body string) {
		p := filepath.Join(parent, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("app/go.mod", "module example.com/app\n\ngo 1.22\n\nrequire example.com/lib v1.2.3\n")
	write("app/main.go", "package main\n\nimport \"example.com/lib\"\n\nfunc main() { lib.F() }\n")
	write("libdir/go.mod", "module example.com/lib\n\ngo 1.22\n")
	write("libdir/lib.go", "package lib\n\nfunc F() {}\n")
	write("go.work", "go 1.22\n\nuse ./app\n\nreplace example.com/lib v1.2.3 => ./libdir\n")
	root := filepath.Join(parent, "app")
	cmd := exec.Command(goBin, "list", "-m", "-f", "{{if .Replace}}{{.Replace.Path}}{{end}}", "example.com/lib")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GOPROXY=off", "GOWORK="+filepath.Join(parent, "go.work"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "libdir") {
		t.Fatalf("go list did not select the replacement: %s", out)
	}
	var lib Resolved
	for _, d := range ScanResolved(root) {
		if d.Name == "example.com/lib" {
			lib = d
		}
	}
	if !lib.Local || !strings.Contains(lib.Note, "go.work") {
		t.Errorf("lib = %+v, want the go.work replacement (local)", lib)
	}
	b, _ := json.Marshal(lib)
	if strings.Contains(string(b), parent) {
		t.Errorf("a machine path in %s", b)
	}
}
