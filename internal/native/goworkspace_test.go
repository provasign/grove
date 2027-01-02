package native

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

// workspaceForTest writes a repository whose go.mod replaces its library by
// a directory, with a go.work of its own, and vendors with the given command.
func workspaceForTest(t *testing.T, vendor ...string) string {
	t.Helper()
	root := cleanResolved(t.TempDir())
	for f, body := range map[string]string{
		"go.mod":           "module example.com/app\n\ngo 1.22\n\nrequire (\n\texample.com/ext v1.0.0\n\texample.com/lib v0.0.0\n)\n\nreplace example.com/ext => ./third/ext\n\nreplace example.com/lib => ./lib\n",
		"go.work":          "go 1.22\n\nuse (\n\t.\n\t./lib\n)\n",
		"main.go":          "package main\n\nimport (\n\t\"example.com/ext\"\n\t\"example.com/lib\"\n)\n\nfunc main() { ext.Do(); lib.Do() }\n",
		"lib/go.mod":       "module example.com/lib\n\ngo 1.22\n",
		"lib/lib.go":       "package lib\n\nfunc Do() {}\n",
		"third/ext/go.mod": "module example.com/ext\n\ngo 1.22\n",
		"third/ext/ext.go": "package ext\n\nfunc Do() {}\n",
	} {
		writeForTest(t, root, f, body)
	}
	if len(vendor) > 0 {
		cmd := exec.Command("go", vendor...)
		cmd.Dir = root
		cmd.Env = append(scrubbedEnv("GOTOOLCHAIN=local", "GOFLAGS=", "GOPROXY=off"), "GOWORK="+map[bool]string{true: filepath.Join(root, "go.work"), false: "off"}[vendor[0] == "work"])
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %v: %v\n%s", vendor, err, out)
		}
	}
	return root
}

func writeForTest(t *testing.T, root, f, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(f))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A vendor directory written by `go work vendor` is read with the
// workspace: without it the go command refuses it, and Kubernetes had no
// type-checked package at all. This needs nothing outside the repository, so
// it holds in untrusted mode too.
func TestGoVendoredWorkspaceLoads(t *testing.T) {
	for _, untrusted := range []string{"", "1"} {
		t.Setenv("GROVE_UNTRUSTED", untrusted)
		root := workspaceForTest(t, "work", "vendor")
		pkgs, _, _, why := goListPackages(context.Background(), Request{Root: root, Files: []string{"main.go"}}, newGoModuleDirs(root, []string{"main.go", "lib/lib.go"}))
		if why != "" || len(pkgs) == 0 {
			t.Fatalf("untrusted=%q: no listing: %s", untrusted, why)
		}
		if n, first := goListLoadErrors(pkgs); n > 0 {
			t.Fatalf("untrusted=%q: %d package(s) did not load: %s", untrusted, n, first)
		}
	}
}

// Where the root module loads without its own go.work, the workspace stays
// off, as before.
func TestGoOwnWorkspaceStaysOff(t *testing.T) {
	for name, vendor := range map[string][]string{"no vendor directory": nil, "the module's own vendor directory": {"mod", "vendor"}} {
		root := workspaceForTest(t, vendor...)
		if ws, ok := goWorkspaceFor(root); ok {
			t.Errorf("%s: followed %s", name, ws.file)
		}
	}
	// The workspace is another module's: root is not in it.
	root := workspaceForTest(t, "work", "vendor")
	writeForTest(t, root, "go.work", "go 1.22\n\nuse ./lib\n")
	if ws, ok := goWorkspaceFor(root); ok {
		t.Errorf("a go.work that does not list the root module: followed %s", ws.file)
	}
}

// In untrusted mode a go.work that names a directory outside the repository
// is not followed.
func TestGoVendoredWorkspaceOutsideUntrusted(t *testing.T) {
	for _, extra := range []string{"\nuse ../outside\n", "\nreplace example.com/x => ../outside\n"} {
		root := workspaceForTest(t, "work", "vendor")
		b, err := os.ReadFile(filepath.Join(root, "go.work"))
		if err != nil {
			t.Fatal(err)
		}
		writeForTest(t, root, "go.work", string(b)+extra)
		t.Setenv("GROVE_UNTRUSTED", "")
		if _, ok := goWorkspaceFor(root); !ok {
			t.Errorf("trusted, %q: not followed", strings.TrimSpace(extra))
		}
		t.Setenv("GROVE_UNTRUSTED", "1")
		if _, ok := goWorkspaceFor(root); ok {
			t.Errorf("untrusted, %q: followed", strings.TrimSpace(extra))
		}
	}
}

// The root module's listing does not name the packages of the other modules
// of its workspace. Calls into them are still calls within the repository.
func TestGoCallsIntoWorkspaceModule(t *testing.T) {
	root := workspaceForTest(t, "work", "vendor")
	sym := func(file, name, parent string, kind core.SymbolKind, line, end int) core.SymbolRecord {
		q := name
		if parent != "" {
			q = parent + "." + name
		}
		return core.SymbolRecord{ID: file + "::" + q + "@b", FilePath: file, BlobSHA: "b", Language: "go", Kind: kind,
			Name: name, QualifiedName: q, ParentSymbol: parent, Span: core.LineRange{Start: line, End: end}}
	}
	symbols := []core.SymbolRecord{
		sym("main.go", "main", "", core.KindFunction, 8, 8),
		sym("lib/lib.go", "Do", "", core.KindFunction, 3, 3),
	}
	files := []string{"main.go", "lib/lib.go"}
	res := goAnalyzer{}.Analyze(context.Background(), Request{Root: root, Files: files, Symbols: symbols})
	called, external := false, false
	for _, e := range res.Edges {
		called = called || e.Type == core.EdgeCalls && e.From == "main.go::main@b" && e.To == "lib/lib.go::Do@b" && e.Lines == "8:29"
		external = external || e.Type == core.EdgeExternalRef && strings.Contains(e.Lines, "example.com/lib#")
	}
	// Another repository that declares the module still finds the call.
	if !called || !external {
		t.Fatalf("called=%v external=%v: %+v\n%q", called, external, res.Edges, res.Diagnostics)
	}
}
