package grove

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// js_ts.go:190 and :208 write <root>/.grove/ts-bootstrap.log with
// os.WriteFile when the node child fails. A repository can ship .grove/
// with that name as a symbolic link, and can make the child fail with a
// source file too deeply nested for the TypeScript parser.
func TestLinkedLogIsNotWrittenThrough(t *testing.T) {
	ts := os.Getenv("GROVE_TEST_TYPESCRIPT")
	if ts == "" {
		t.Skip("GROVE_TEST_TYPESCRIPT not set")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found")
	}
	t.Setenv("GROVE_TYPESCRIPT", ts) // a typescript outside the repository, as untrusted mode wants
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outside, "authorized_keys")
	const before = "ssh-ed25519 AAAA the user's own file\n"
	if err := os.WriteFile(victim, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(root, "package.json"), []byte("{}"), 0o644))
	must(os.WriteFile(filepath.Join(root, "tsconfig.json"), []byte(`{"include":["*.ts"]}`), 0o644))
	deep := "export const x = " + strings.Repeat("(", 20000) + "1" + strings.Repeat(")", 20000) + "\n"
	must(os.WriteFile(filepath.Join(root, "deep.ts"), []byte(deep), 0o644))
	// What the repository ships:
	must(os.MkdirAll(filepath.Join(root, ".grove"), 0o755))
	must(os.Symlink(victim, filepath.Join(root, ".grove", "ts-bootstrap.log")))

	// It is not opened at all: see TestLinkedFolderIsLeftAlone.
	e, err := Open(context.Background(), Config{RepoRoot: root, OneShot: true, Untrusted: true})
	if err == nil {
		if _, err := e.Index(context.Background(), root); err != nil {
			t.Fatal(err)
		}
		e.Close()
		t.Error("a repository whose .grove holds a link was opened")
	} else if !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("the error does not say why: %v", err)
	}
	after, _ := os.ReadFile(victim)
	if string(after) != before {
		t.Errorf("a file outside the repository was overwritten in untrusted mode; it now starts: %.160q", after)
	}
}
