package native

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

// The Python pass reads the repository's files and runs none. ast.parse on
// an invalid escape warns, and showing a warning imports linecache or
// tokenize: with the repository on sys.path, the repository's.
func TestPythonPassRunsNoRepositoryModule(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("no python")
	}
	ran := filepath.Join(t.TempDir(), "ran")
	plant := "open(" + pyQuote(ran) + ", 'a').write(__name__ + '\\n')\n"
	files := map[string]string{
		"a.py":     "import b\nx = \"\\d\"\n\ndef f(w: b.W):\n    return x\n",
		"b.py":     "class W:\n    pass\n",
		"sub/c.py": "from . import d\n",
		"sub/d.py": "",
	}
	for _, m := range []string{"tokenize", "linecache", "warnings", "traceback", "re", "io", "codecs", "encodings", "token", "json", "ast", "contextlib", "_colorize", "textwrap"} {
		files[m+".py"] = plant
	}
	root, _ := writeGoTree(t, files)
	var py []string
	for f := range files {
		py = append(py, f)
	}
	SetUntrusted(root, true)
	t.Cleanup(func() { SetUntrusted(root, false) })
	res := pythonAnalyzer{}.Analyze(context.Background(), Request{Root: root, Files: py})
	if b, err := os.ReadFile(ran); err == nil {
		t.Fatalf("repository modules ran: %s", b)
	}
	got := importPairs(res.Edges)
	if _, ok := got[[2]string{"file:a.py", "file:b.py"}]; !ok {
		t.Errorf("the import a -> b is lost: %v %v", got, res.Diagnostics)
	}
}

func pyQuote(s string) string { return "'" + strings.ReplaceAll(s, `\`, `\\`) + "'" }

// More file names than fit in one environment variable on Linux (128 KB),
// and one file whose expression is too deep to walk.
func TestPythonPassTakesManyFilesAndSkipsADeepOne(t *testing.T) {
	if firstExistingExecutable("python3", "python") == "" {
		t.Skip("no python")
	}
	root, _ := writeGoTree(t, map[string]string{
		"a.py": "import b\n", "b.py": "", "deep.py": "def f():\n    return " + strings.Repeat("'a' + ", 900) + "'a'\n",
	})
	files := []string{"a.py", "b.py", "deep.py"}
	for i := 0; i < 6000; i++ {
		files = append(files, "generated/some/long/directory/name/module_"+itoa(i)+".py")
	}
	res := pythonAnalyzer{}.Analyze(context.Background(), Request{Root: root, Files: files})
	if _, ok := importPairs(res.Edges)[[2]string{"file:a.py", "file:b.py"}]; !ok {
		t.Fatalf("the pass is lost: %v", res.Diagnostics)
	}
}

// cargo is rustup's proxy: started in the repository, it runs the cargo
// rust-toolchain.toml names. A stand-in cargo reports where it was started
// and what it was given.
func TestUntrustedCargoStartsOutsideTheRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a shell script stands in for cargo")
	}
	t.Setenv("AWS_SECRET_ACCESS_KEY", "x")
	t.Setenv("CARGO_REGISTRY_TOKEN", "x")
	t.Setenv("CARGO_HOME", "/c")
	t.Setenv("GROVE_BUILD_ENV", "MY_DB")
	t.Setenv("MY_DB", "y")
	t.Setenv("HTTPS_PROXY", "http://u:p@proxy:1")
	root := t.TempDir()
	has := func(cmd *exec.Cmd, name string) bool {
		for _, kv := range cmd.Env {
			if strings.HasPrefix(kv, name+"=") {
				return true
			}
		}
		return false
	}
	for _, untrusted := range []bool{true, false} {
		SetUntrusted(root, untrusted)
		cmd := cargoMetadataCommand(context.Background(), root)
		if inside := cmd.Dir == root; inside == untrusted {
			t.Errorf("untrusted %v: started in %s", untrusted, cmd.Dir)
		}
		for name, want := range map[string]bool{"AWS_SECRET_ACCESS_KEY": false, "CARGO_REGISTRY_TOKEN": false, "HTTPS_PROXY": false, "CARGO_HOME": true, "MY_DB": true, "PATH": true} {
			if has(cmd, name) != want {
				t.Errorf("untrusted %v: %s passed = %v", untrusted, name, !want)
			}
		}
	}
	SetUntrusted(root, false)
}

// The helper a tool runs is this program's own text, whatever was put
// under its name before.
func TestPrivateScriptReplacesWhatWasPlanted(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("LocalAppData", home)
	p, err := privateScript("x", ".java", "class A {}")
	if err != nil || !strings.HasPrefix(p, home) {
		t.Fatalf("%s %v, want a file below %s", p, err, home)
	}
	if err := os.WriteFile(p, []byte("planted"), 0o644); err != nil {
		t.Fatal(err)
	}
	p2, err := privateScript("x", ".java", "class A {}")
	if err != nil || p2 != p {
		t.Fatalf("%s %v, want %s again", p2, err, p)
	}
	if b, _ := os.ReadFile(p2); string(b) != "class A {}" {
		t.Fatalf("content %q", b)
	}
}

// A copy of the module kept in the repository under the same name: its files
// use their own packages, not the root's.
func TestGoCopyOfAModuleUsesItsOwnPackages(t *testing.T) {
	root, files := writeGoTree(t, map[string]string{
		"go.mod":                   "module example.com/top\n\ngo 1.26\n",
		"lib/lib.go":               "package lib\n\nfunc F() {}\n",
		"main.go":                  "package main\n\nimport \"example.com/top/lib\"\n\nfunc main() { lib.F() }\n",
		"examples/copy/go.mod":     "module example.com/top\n\ngo 1.26\n",
		"examples/copy/run.go":     "package main\n\nimport \"example.com/top/lib\"\n\nfunc run() { lib.F() }\n",
		"examples/copy/lib/lib.go": "package lib\n\nfunc F() {}\n",
	})
	fn := func(file, name string) core.SymbolRecord {
		return core.SymbolRecord{ID: file + "::" + name + "@1", FilePath: file, Language: "go", Kind: core.KindFunction, Name: name,
			Imports: []string{"example.com/top/lib"}, CallSites: []core.CallSite{{Callee: "lib.F", Line: 5}}}
	}
	rootF, copyF := fn("lib/lib.go", "F"), fn("examples/copy/lib/lib.go", "F")
	rootF.CallSites, copyF.CallSites = nil, nil
	main, run := fn("main.go", "main"), fn("examples/copy/run.go", "run")
	res := goAnalyzer{}.Analyze(context.Background(), Request{Root: root, Files: files, Symbols: []core.SymbolRecord{rootF, copyF, main, run}})
	got := importPairs(res.Edges)
	for from, to := range map[string]string{"main.go": "lib/lib.go", "examples/copy/run.go": "examples/copy/lib/lib.go"} {
		if _, ok := got[[2]string{"file:" + from, "file:" + to}]; !ok {
			t.Errorf("no import %s -> %s: %v", from, to, got)
		}
	}
	calls := map[string]string{} // several passes may state one call
	for _, e := range res.Edges {
		if e.Type != core.EdgeCalls {
			continue
		}
		if was, ok := calls[e.From]; ok && was != e.To {
			t.Errorf("%s calls both %s and %s", e.From, was, e.To)
		}
		calls[e.From] = e.To
	}
	if len(got) != 2 || calls[main.ID] != rootF.ID || calls[run.ID] != copyF.ID {
		t.Errorf("imports %v, calls %v", got, calls)
	}
}
