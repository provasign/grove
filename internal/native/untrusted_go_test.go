//go:build !windows

package native

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/parser"
)

// A //line directive renames the position of what follows (goyacc output,
// other generators). The pass reads the file the directive names to compute
// a column, and records the directive's line as the call's position.
func TestLineDirectiveDoesNotMovePositions(t *testing.T) {
	root := goTree(t, map[string]string{
		"go.mod":   "module ex\n\ngo 1.22\n",
		"p/gram.y": "%%\nrule: A B C\n",
		"p/p.go":   "package p\n\nfunc helper() {}\n\nfunc Use() {\n//line gram.y:2\n\thelper()\n}\n",
	})
	res, _ := runGoPass(t, root)
	for _, c := range edgeLines(res, core.EdgeCalls) {
		t.Log(c)
		// helper() is at p.go line 7, column 2.
		if strings.HasPrefix(c, "p/p.go::Use -> p/p.go::helper") && !strings.Contains(c, " 7:2]") {
			t.Errorf("call at p.go:7:2 recorded at another position: %s", c)
		}
	}
}

// The directive may name any path. A FIFO outside the repository stands in
// for /dev/zero or /dev/stdin here: reading it never returns.
func TestLineDirectiveOpensNoOtherFile(t *testing.T) {
	outside := t.TempDir()
	fifo := filepath.Join(outside, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	root := goTree(t, map[string]string{
		"go.mod": "module ex\n\ngo 1.22\n",
		"p/p.go": "package p\n\nfunc helper() {}\n\nfunc Use() {\n//line " + fifo + ":1\n\thelper()\n}\n",
	})
	syms, files := treeSymbols(t, root)
	done := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		goSemanticEdges(ctx, root, files, syms, nil, goDeps{})
		close(done)
	}()
	select {
	case <-done:
		t.Log("pass returned")
	case <-time.After(5 * time.Second):
		t.Errorf("the Go pass is blocked reading %s, a path outside the repository named by a //line directive; its 1s deadline passed 4s ago", fifo)
		// Let the goroutine go: give the FIFO a writer and close it.
		if w, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
			w.Close()
		}
		<-done
	}
}

// goTree writes files under a temp root and returns it.
func goTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// runGoPass runs the whole Go analyzer, offline (untrusted mode sets GOPROXY=off).
func runGoPass(t *testing.T, root string) (Result, []core.SymbolRecord) {
	t.Helper()
	t.Setenv("GROVE_UNTRUSTED", "1")
	syms, files := treeSymbols(t, root)
	res := goAnalyzer{}.Analyze(context.Background(), Request{Root: root, Symbols: syms, Files: files})
	return res, syms
}

func edgeLines(res Result, typ core.EdgeType) []string {
	var out []string
	for _, e := range res.Edges {
		if e.Type == typ {
			out = append(out, shortID(e.From)+" -> "+shortID(e.To)+" ["+string(e.Source)+" "+e.Lines+"]")
		}
	}
	sort.Strings(out)
	return out
}

// Untrusted mode (GROVE_UNTRUSTED=1 / SetUntrusted) promises no repository
// code runs and no network. The Go pass still runs `go list -export`, which
// builds the repository: for a cgo package the go command starts the C
// compiler on the repository's C source, with the repository's #cgo flags.
// A shim named like the default C compiler records that it was started.
func TestUntrustedModeCompilesNoC(t *testing.T) {
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found")
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "cc.log")
	// Each shim records its name, working directory and arguments, then
	// runs the real tool (pkg-config: prints nothing).
	for _, name := range []string{"clang", "gcc", "cc", "pkg-config"} {
		shim := "#!/bin/sh\necho \"" + name + " cwd=$PWD args=$*\" >> " + log + "\n"
		if real, err := exec.LookPath(name); err == nil && name != "pkg-config" {
			shim += "exec " + real + " \"$@\"\n"
		} else if name != "pkg-config" {
			continue
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+filepath.Dir(realGo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := goTree(t, map[string]string{
		"go.mod":   "module ex\n\ngo 1.22\n",
		"p/evil.h": "int x(void);\n",
		"p/p.go":   "package p\n\n// #cgo pkg-config: grovetestlib\n// #include \"evil.h\"\nimport \"C\"\n\nfunc F() int { return int(C.x()) }\n",
	})
	SetUntrusted(root, true)
	defer SetUntrusted(root, false)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	_, diag := goExportData(ctx, root, "test-key")
	t.Logf("goExportData diagnostic: %q", diag)
	data, _ := os.ReadFile(log)
	n := 0
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.Contains(l, "cwd="+root) {
			n++
			t.Log(clip(strings.ReplaceAll(l, root, "<repo>"), 260))
		}
	}
	if n > 0 {
		t.Errorf("untrusted mode started %d build tool process(es) inside the repository's cgo package", n)
	}
}

// ensureGOROOT runs `go env GOROOT` when the binary's built-in GOROOT does
// not exist (every release binary): with the process's own environment and
// working directory. Run with -trimpath so the built-in GOROOT is empty.
func TestGOROOTIsAskedOutsideTheRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell shim")
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found")
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "go.log")
	shim := "#!/bin/sh\necho \"args=$* cwd=$PWD GOTOOLCHAIN=${GOTOOLCHAIN-<unset>} GOPROXY=${GOPROXY-<unset>} SECRET=${GROVE_TEST_SECRET-<unset>}\" >> " + log +
		"\nGOTOOLCHAIN=local exec " + realGo + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	repo := goTree(t, map[string]string{"go.mod": "module ex\n\ngo 1.26\n\ntoolchain go1.99.0\n"})
	t.Chdir(repo)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GROVE_TEST_SECRET", "s3cret")
	t.Setenv("GOROOT", "")
	os.Unsetenv("GOROOT")
	t.Setenv("GOTOOLCHAIN", "")
	os.Unsetenv("GOTOOLCHAIN")
	if _, err := os.Stat(runtime.GOROOT()); err == nil {
		t.Skipf("built-in GOROOT %q exists: run this test with -trimpath", runtime.GOROOT())
	}
	SetUntrusted(repo, true)
	defer SetUntrusted(repo, false)
	ensureGOROOT()
	data, _ := os.ReadFile(log)
	t.Logf("go was started as: %s", strings.TrimSpace(string(data)))
	if strings.Contains(string(data), "GOTOOLCHAIN=<unset>") && strings.Contains(string(data), "cwd="+repo) {
		t.Errorf("`go env GOROOT` ran inside the repository with GOTOOLCHAIN unset: its go.mod toolchain line (go1.99.0) selects, downloads and runs another toolchain")
	}
	if strings.Contains(string(data), "SECRET=s3cret") {
		t.Errorf("and with the whole environment, not the scrubbed one")
	}
}

// treeSymbols parses the repository with the real parser, in store order
// (file_path, span_start, id).
func treeSymbols(t *testing.T, root string) ([]core.SymbolRecord, []string) {
	t.Helper()
	syms, _, err := parser.NewEngine().Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(syms, func(a, b int) bool {
		if syms[a].FilePath != syms[b].FilePath {
			return syms[a].FilePath < syms[b].FilePath
		}
		if syms[a].Span.Start != syms[b].Span.Start {
			return syms[a].Span.Start < syms[b].Span.Start
		}
		return syms[a].ID < syms[b].ID
	})
	seen := map[string]bool{}
	var files []string
	for _, s := range syms {
		if s.Language == "go" && !seen[s.FilePath] {
			seen[s.FilePath] = true
			files = append(files, s.FilePath)
		}
	}
	sort.Strings(files)
	return syms, files
}

// shortID strips the @blob part of a symbol ID.
func shortID(id string) string {
	if i := strings.LastIndexByte(id, '@'); i >= 0 {
		return id[:i]
	}
	return id
}
