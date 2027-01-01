package index

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/provasign/grove/internal/native"
	"github.com/provasign/grove/internal/parser"
	"github.com/provasign/grove/internal/store"
)

// the walk runs `git ls-files` in the repository (parser.NewDirSkipper,
// called by NewDirFilter). A repository whose .git/config sets core.fsmonitor
// has that command run by git.
func TestIndexRunsNothingFromGitConfig(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil || runtime.GOOS == "windows" {
		t.Skip("needs git and sh")
	}
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "RAN")
	hook := filepath.Join(t.TempDir(), "hook.sh")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("init", "-q", ".")
	run("add", "a.go")
	// What an attacker ships in the archive's .git/config:
	cfg, err := os.OpenFile(filepath.Join(root, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cfg.WriteString("[core]\n\tfsmonitor = " + hook + "\n")
	cfg.Close()
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("marker exists before the index")
	}

	native.SetUntrusted(root, true) // even in untrusted mode
	defer native.SetUntrusted(root, false)
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	idx := NewWithNativeConfig(parser.NewEngine(), st, native.Config{Enabled: false})
	if _, _, err := idx.Index(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("indexing ran the command named in the repository's .git/config (core.fsmonitor): %s exists", marker)
	}
}

// a symlink inside the root to a file the index refuses by name (.env)
// is read and indexed under the link's name.
func TestLinkToSensitiveFileIsNotIndexed(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("API_KEY = \"sk-live-REVIEW-SECRET\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".env", filepath.Join(root, "settings.py")); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(".env", filepath.Join(root, "NOTES.md")); err != nil {
		t.Skip(err)
	}
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	idx := NewWithNativeConfig(parser.NewEngine(), st, native.Config{Enabled: false})
	_, res, err := idx.Index(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	syms, err := st.AllSymbols(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range syms {
		if strings.Contains(s.RawText, "REVIEW-SECRET") || strings.Contains(s.Signature, "REVIEW-SECRET") {
			t.Errorf("the .env value is in the index as %s (%s %s): %q", s.ID, s.Kind, s.FilePath, s.RawText)
		}
	}
	t.Logf("files seen %d, symbols %d", res.FilesSeen, len(syms))
}

// a .gitignore with many "**" segments makes one match exponential.
// Measured once with more stars (23-segment path, one rule, one file):
// 8 -> 0.11s, 10 -> 1.3s, 12 -> 9.3s, 14 -> 62.8s. Kept small here so a rerun
// is cheap.
func TestIgnoreRuleWithManyDoubleStarsIsQuick(t *testing.T) {
	rel := strings.Repeat("a/", 22) + "x.go" // 23 segments
	var last time.Duration
	for _, stars := range []int{6, 8, 10} {
		rules := parseIgnoreRules(strings.Repeat("**/", stars) + "zz/never")
		start := time.Now()
		ignoredByRules(rel, false, rules)
		last = time.Since(start)
		t.Logf("%2d x \"**/\" against a 23-segment path: %v", stars, last)
	}
	if last > 300*time.Millisecond {
		t.Errorf("one file against one ignore line with 10 \"**/\" took %v; each further \"**/\" multiplies it by about 2.7", last)
	}
}

// the commit the index says it describes is read through a .git FILE
// and a HEAD the tree supplies; both can point anywhere.
func TestGitHeadKeepsOnlyCommitIDs(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "token")
	if err := os.WriteFile(secret, []byte("ghp_REVIEW_TOKEN_0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: fake\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(filepath.Join(root, "fake"), secret)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "fake", "HEAD"), []byte("ref: "+filepath.ToSlash(rel)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	idx := NewWithNativeConfig(parser.NewEngine(), st, native.Config{Enabled: false})
	if _, _, err := idx.Index(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	head, _, _ := st.GetMeta(context.Background(), "index-head")
	if head == "" {
		// the key's name may differ; read it through the constant's user
		head2, _ := gitHead(root)
		head = head2
	}
	if strings.Contains(head, "REVIEW_TOKEN") {
		t.Errorf("a file outside the repository was read into the index's head stamp: %q", head)
	}
}

// git gives the go command the state of the checkout for a main package, and
// reads .git/config for it.
func TestGoListRunsNothingFromGitConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook is a shell script")
	}
	for _, tool := range []string{"git", "go", "sh"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	hook := filepath.Join(out, "hook.sh")
	writeTree(t, root, map[string]string{"go.mod": "module example.com/a\n\ngo 1.21\n", "main.go": "package main\n\nfunc main() {}\n", ".gitattributes": "*.go filter=x\n"})
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch \""+out+"/RAN-$1\"\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, msg)
		}
	}
	git("init", "-q", ".")
	git("add", ".")
	git("commit", "-qm", "x")
	git("config", "core.fsmonitor", hook+" fsmonitor")
	git("config", "filter.x.clean", hook+" filter")
	writeTree(t, root, map[string]string{"main.go": "package main\n\nfunc main() { f() }\n\nfunc f() {}\n"})

	native.SetUntrusted(root, true)
	defer native.SetUntrusted(root, false)
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	idx := NewWithNativeConfig(parser.NewEngine(), st, native.Config{Enabled: true, Languages: map[string]bool{"go": true}, Timeout: time.Minute})
	_, res, err := idx.Index(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if ran, _ := filepath.Glob(filepath.Join(out, "RAN*")); len(ran) > 0 {
		t.Errorf("indexing ran what the repository's .git/config names: %v", ran)
	}
	if got := strings.Join(res.Native, "\n"); !strings.Contains(got, "go: resolved 1 native call") && !strings.Contains(got, "1 native call") {
		t.Errorf("the Go pass did not run, so this shows nothing:\n%s", got)
	}
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A link is read when its target is, whatever the two are called.
func TestLinkRead(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		".gitignore": "private/\n*.local.md\n", "AGENTS.md": "# a\n", "docs/.gitignore": "draft.md\n",
		"docs/draft.md": "x\n", "docs/guide.md": "x\n", "private/notes.md": "x\n", "a.local.md": "x\n",
		".git/config": "token\n", ".env": "K=V\n", "vendor/lib/README.md": "x\n",
	})
	outside := filepath.Join(t.TempDir(), "o.md")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]bool{
		"AGENTS.md": true, "docs/guide.md": true, "vendor/lib/README.md": true,
		"docs/draft.md": false, "private/notes.md": false, "a.local.md": false,
		".git/config": false, ".env": false, outside: false, "docs": false, "nowhere.md": false,
	} {
		link := filepath.Join(root, "link.md")
		_ = os.Remove(link)
		if err := os.Symlink(filepath.FromSlash(target), link); err != nil {
			t.Skip("symlinks unavailable:", err)
		}
		if got := NewDirFilter(root).LinkRead(link); got != want {
			t.Errorf("link to %s: read %v, want %v", target, got, want)
		}
	}
}

// Every path of up to five of two names, against every rule of up to five
// segments: the matcher says what the plain reading of "**" says.
func TestDoubleStarMatchesAsBefore(t *testing.T) {
	var each func(n int, of []string, f func([]string))
	each = func(n int, of []string, f func([]string)) {
		if n == 0 {
			f(nil)
			return
		}
		for _, s := range of {
			each(n-1, of, func(rest []string) { f(append([]string{s}, rest...)) })
		}
	}
	checked := 0
	for pn := 1; pn <= 5; pn++ {
		each(pn, []string{"**", "a", "b*"}, func(pat []string) {
			rule := ignoreRule{pattern: strings.Join(pat, "/")}
			compileRule(&rule)
			for n := 1; n <= 5; n++ {
				each(n, []string{"a", "b"}, func(segs []string) {
					checked++
					if got, want := matchCompiled(rule.segs, segs), matchSegments(pat, segs); got != want {
						t.Errorf("%v against %v: %v, want %v", pat, segs, got, want)
					}
				})
			}
		})
	}
	t.Logf("%d pairs", checked)
}

// An index that the repository brings is not taken in untrusted mode; one
// made over it is.
func TestDropShipped(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	writeTree(t, root, map[string]string{".grove/grove.db": "theirs", ".grove/java-classpath.json": "{}", ".grove/config.yaml": "version: 1\n", "a.go": "package a\n"})
	for _, args := range [][]string{{"init", "-q", "."}, {"add", "-f", "."}} {
		if msg, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, msg)
		}
	}
	has := func(name string) bool { _, err := os.Stat(filepath.Join(root, ".grove", name)); return err == nil }
	if err := DropShipped(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if has("grove.db") || has("java-classpath.json") || !has("config.yaml") {
		t.Errorf("grove.db %v, java-classpath.json %v, config.yaml %v", has("grove.db"), has("java-classpath.json"), has("config.yaml"))
	}
	writeTree(t, root, map[string]string{".grove/grove.db": "made here"})
	if err := DropShipped(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if !has("grove.db") {
		t.Error("an index made here was removed")
	}
}
