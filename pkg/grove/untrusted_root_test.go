package grove

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Config.Untrusted is recorded under filepath.Clean(cfg.RepoRoot)
// (native.SetUntrusted). The indexer resolves the root's symbolic links
// (internal/index/indexer.go:416) and the analyzers ask with that path, so
// for a root reached through a link the answer is "trusted".
func TestUntrustedHoldsForEverySpellingOfTheRoot(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found")
	}
	t.Setenv("GROVE_UNTRUSTED", "")
	t.Setenv("GROVE_TYPESCRIPT", "")
	plant := func(root, marker string) {
		t.Helper()
		files := map[string]string{
			"package.json":                         "{}",
			"a.ts":                                 "export function f(): number { return 1 }\n",
			"node_modules/typescript/package.json": `{"name":"typescript","version":"5.4.0","main":"index.js"}`,
			"node_modules/typescript/index.js":     "require('fs').writeFileSync('" + marker + "', 'ran');\nmodule.exports = {};\n",
		}
		for rel, body := range files {
			p := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	index := func(root string) string {
		t.Helper()
		e, err := Open(context.Background(), Config{RepoRoot: root, OneShot: true, Untrusted: true})
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		res, err := e.Index(context.Background(), root)
		if err != nil {
			t.Fatal(err)
		}
		var ts []string
		for _, d := range res.Native {
			if strings.HasPrefix(d, "js-ts") {
				ts = append(ts, d)
			}
		}
		return strings.Join(ts, " | ")
	}
	real := func(p string) string {
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	// Control: the root named by its real path.
	direct := real(t.TempDir())
	markerA := filepath.Join(real(t.TempDir()), "ran")
	plant(direct, markerA)
	t.Logf("real path: %s", index(direct))
	if _, err := os.Stat(markerA); err == nil {
		t.Fatalf("control failed: untrusted mode ran the repository's typescript for a root named by its real path")
	}

	// The same repository layout, named through a symbolic link.
	target := real(t.TempDir())
	markerB := filepath.Join(real(t.TempDir()), "ran")
	plant(target, markerB)
	link := filepath.Join(real(t.TempDir()), "checkout")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	t.Logf("through a link: %s", index(link))
	if _, err := os.Stat(markerB); err == nil {
		t.Errorf("Config.Untrusted was set, the root is a symbolic link, and the repository's own node_modules/typescript was run")
	}

	// A relative root is another spelling the analyzers never ask with.
	rel := real(t.TempDir())
	markerC := filepath.Join(real(t.TempDir()), "ran")
	plant(rel, markerC)
	t.Chdir(rel)
	t.Logf("relative root: %s", index("."))
	if _, err := os.Stat(markerC); err == nil {
		t.Errorf("Config.Untrusted was set, the root is \".\", and the repository's own node_modules/typescript was run")
	}
}
