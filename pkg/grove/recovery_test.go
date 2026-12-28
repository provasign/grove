package grove

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/provasign/grove/internal/store"
)

// An index is right when it holds what indexing the same files from nothing
// holds. These tests bring one there by the ways that used to leave it
// short: a run that stopped halfway, a second process, a compiler that
// failed, a file or a module that went away.

// stored is everything the index holds, positions included.
func stored(t *testing.T, root string) []string {
	t.Helper()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	edges, err := st.AllEdges(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	symbols, err := st.AllSymbols(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range edges {
		out = append(out, fmt.Sprintf("%s -%s-> %s %.4f %s %s %s", e.From, e.Type, e.To, e.Confidence, e.Source, e.Reason, e.Lines))
	}
	for _, s := range symbols {
		out = append(out, fmt.Sprintf("symbol %s %s %s %v", s.ID, s.Kind, s.Signature, s.Span))
	}
	sort.Strings(out)
	return out
}

// checkLikeNew compares root's index with one built from nothing.
func checkLikeNew(t *testing.T, root string) {
	t.Helper()
	fresh := filepath.Join(t.TempDir(), "r")
	if out, err := exec.Command("cp", "-R", root, fresh).CombinedOutput(); err != nil {
		t.Skipf("cp: %v %s", err, out)
	}
	if err := os.RemoveAll(filepath.Join(fresh, ".grove")); err != nil {
		t.Fatal(err)
	}
	e := engineAt(t, fresh, true)
	runIndex(t, e)
	e.Close()
	got, want := map[string]bool{}, map[string]bool{}
	for _, l := range stored(t, root) {
		got[l] = true
	}
	for _, l := range stored(t, fresh) {
		want[l] = true
		if !got[l] {
			t.Errorf("missing: %s", l)
		}
	}
	for l := range got {
		if !want[l] {
			t.Errorf("stale: %s", l)
		}
	}
}

// waiting is a context that ends after d.
func waiting(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func engineAt(t *testing.T, root string, oneShot bool) *Engine {
	t.Helper()
	e, err := Open(context.Background(), Config{RepoRoot: root, OneShot: oneShot})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func runIndex(t *testing.T, e *Engine) string {
	t.Helper()
	res, err := e.Index(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(res.Native, "\n")
}

// oneShotIndex is one `grove index` command.
func oneShotIndex(t *testing.T, root string) string {
	t.Helper()
	e := engineAt(t, root, true)
	defer e.Close()
	return runIndex(t, e)
}

func indexState(t *testing.T, root string) IndexState {
	t.Helper()
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	return r.State(context.Background())
}

func callersOf(t *testing.T, e *Engine, query string) string {
	t.Helper()
	r, err := e.ChangeImpact(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range r.Callers {
		out = append(out, c.QualifiedName)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

// goRepo is a small Go repository with enough unrelated packages for a
// one-file edit to take the incremental path.
func goRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeIncrRepo(t, root)
	for i := 0; i < 40; i++ {
		n := strconv.Itoa(i)
		put(t, root, "filler/p"+n+"/p.go", "package p"+n+"\n\nfunc A() int { return B() }\n\nfunc B() int { return 1 }\n")
	}
	return root
}

func filler(t *testing.T, root, ext, format string) {
	t.Helper()
	for i := 0; i < 40; i++ {
		put(t, root, "filler/p"+strconv.Itoa(i)+ext, strings.ReplaceAll(format, "#", strconv.Itoa(i)))
	}
}

const (
	runTwice    = "package app\n\nimport \"example.com/incr/core\"\n\nfunc Run() int { return core.Resolve() }\n\nfunc RunTwice() int { return core.Resolve() + core.Resolve() }\n"
	fillerEdit  = "package p3\n\nfunc A() int { return B() }\n\nfunc B() int { return 2 }\n"
	pyFiller    = "def a#():\n    return b#()\n\ndef b#():\n    return 1\n"
	tsFiller    = "export function a#() { return b#(); }\nfunction b#() { return 1; }\n"
	phpFiller   = "<?php\nfunction b#() { return 1; }\nfunction a#() { return b#(); }\n"
	afterAnEdit = 2 * time.Second
)

// stopAt runs an index that is cancelled when it reaches phase.
func stopAt(t *testing.T, root, phase string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e, err := Open(ctx, Config{RepoRoot: root, OneShot: true, OnIndexProgress: func(p IndexProgress) {
		if p.Phase == phase {
			cancel()
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := e.Index(ctx, ""); err == nil {
		t.Fatalf("the run was not stopped at %q", phase)
	}
}

func TestIndexStoppedHalfwayIsFinishedByTheNextRun(t *testing.T) {
	for _, phase := range []string{"persisting", "native", "resolving", "writing-edges"} {
		t.Run(phase, func(t *testing.T) {
			root := goRepo(t)
			oneShotIndex(t, root)
			put(t, root, "app/app.go", runTwice)
			if err := os.RemoveAll(filepath.Join(root, "filler/p9")); err != nil {
				t.Fatal(err)
			}
			stopAt(t, root, phase)
			e := engineAt(t, root, true)
			if phase != "persisting" {
				if stale, err := e.IndexNeedsRefresh(context.Background()); err != nil || !stale {
					t.Errorf("a half-finished index does not say it needs a refresh: %v %v", stale, err)
				}
			}
			if state := indexState(t, root); !state.Unfinished {
				t.Error("another repository reads this index as finished")
			}
			if r, err := CheckIntegrity(context.Background(), root); err != nil || r.Unfinished != (phase != "persisting") {
				t.Errorf("integrity report: %+v %v", r, err)
			}
			notes := runIndex(t, e)
			if state := indexState(t, root); state.Unfinished {
				t.Error("still unfinished after the next run")
			}
			if got := callersOf(t, e, "Resolve"); got != "Helper Run RunTwice" {
				t.Errorf("callers after recovery: %q", got)
			}
			if stale, err := e.IndexNeedsRefresh(context.Background()); err != nil || stale {
				t.Errorf("still to be refreshed after recovery: %v %v", stale, err)
			}
			e.Close()
			if phase != "persisting" && !strings.Contains(notes, "working through its 2 changed file(s) again") {
				t.Errorf("the recovery is not reported, or not limited to the changed files:\n%s", notes)
			}
			checkLikeNew(t, root)
			if again := oneShotIndex(t, root); !strings.Contains(again, "no file changes since last index") {
				t.Errorf("recovered twice:\n%s", again)
			}
		})
	}
}

// The commit an index describes is the last one it got through, not the one
// a run failed on.
func TestFailedRunKeepsTheIndexedCommit(t *testing.T) {
	root := goRepo(t)
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Skipf("git %v: %s", args, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "one")
	first := git("rev-parse", "HEAD")
	oneShotIndex(t, root)
	put(t, root, "app/app.go", runTwice)
	git("commit", "-q", "-a", "-m", "two")
	stopAt(t, root, "native")
	if s := indexState(t, root); s.Head != first {
		t.Errorf("the failed run claims commit %s, not %s", s.Head, first)
	}
	oneShotIndex(t, root)
	if s := indexState(t, root); s.Head != git("rev-parse", "HEAD") || s.Unfinished {
		t.Errorf("after recovery: %+v", s)
	}
}

// Stopped twice, with another edit of the same file and of its caller in
// between: the state before the first edit is what counts.
func TestIndexStoppedTwice(t *testing.T) {
	root := goRepo(t)
	oneShotIndex(t, root)
	put(t, root, "core/core.go", "package core\n\nfunc Resolve() int { return 2 }\n\nfunc Helper() int { return Resolve() }\n")
	stopAt(t, root, "native")
	put(t, root, "core/core.go", "package core\n\n// Resolve moved down.\nfunc Resolve() int { return 3 }\n\nfunc Helper() int { return Resolve() }\n")
	put(t, root, "app/app.go", runTwice)
	stopAt(t, root, "native")
	oneShotIndex(t, root)
	checkLikeNew(t, root)
}

func TestFirstIndexStoppedHalfway(t *testing.T) {
	root := goRepo(t)
	stopAt(t, root, "native")
	oneShotIndex(t, root)
	checkLikeNew(t, root)
}

// A long-lived engine and a command on the same repository.
func TestLongLivedEngineSeesAnotherProcess(t *testing.T) {
	root := t.TempDir()
	put(t, root, "core.py", "def resolve():\n    return 1\n")
	put(t, root, "app.py", "from core import resolve\n\ndef run():\n    return resolve()\n")
	filler(t, root, ".py", pyFiller)
	server := engineAt(t, root, false)
	defer server.Close()
	runIndex(t, server)
	if got := callersOf(t, server, "resolve"); got != "run" {
		t.Fatalf("callers: %q", got)
	}

	put(t, root, "app.py", "from core import resolve\n\ndef run():\n    return resolve()\n\ndef run_twice():\n    return resolve() + resolve()\n")
	oneShotIndex(t, root)
	// Nothing is left to index, yet what the server holds is old.
	runIndex(t, server)
	if got := callersOf(t, server, "resolve"); got != "run run_twice" {
		t.Errorf("the server answers from before the other process: %q", got)
	}

	put(t, root, "app.py", "from core import resolve\n\ndef run():\n    return resolve()\n\ndef run_thrice():\n    return resolve() + resolve()\n")
	oneShotIndex(t, root)
	put(t, root, "filler/p3.py", "def a3():\n    return b3()\n\ndef b3():\n    return 2\n")
	runIndex(t, server)
	if got := callersOf(t, server, "resolve"); got != "run run_thrice" {
		t.Errorf("the server's next index lost the other process's file: %q", got)
	}
	server.indexMu.Lock()
	server.runPendingCheck(context.Background(), waiting(t, afterAnEdit))
	note := server.spliceNote
	server.indexMu.Unlock()
	if note != "" {
		t.Errorf("the store check had something to put right: %s", note)
	}
	checkLikeNew(t, root)
}

func TestDeferredCheckLeavesAnotherProcessAlone(t *testing.T) {
	root := goRepo(t)
	server := engineAt(t, root, false)
	defer server.Close()
	server.holdPendingCheck = true
	runIndex(t, server)
	put(t, root, "filler/p3/p.go", fillerEdit)
	runIndex(t, server)
	if server.pendingCheck == nil {
		t.Fatal("the edit did not take the splice path")
	}
	put(t, root, "app/app.go", runTwice)
	oneShotIndex(t, root)
	server.indexMu.Lock()
	server.runPendingCheck(context.Background(), waiting(t, afterAnEdit))
	note := server.spliceNote
	server.indexMu.Unlock()
	if note != "" {
		t.Errorf("the check compared with another process's index: %s", note)
	}
	checkLikeNew(t, root)
}

// The check needs the index lock. While another process has it the check
// waits, and Close does not.
func TestDeferredCheckWaitsForTheLock(t *testing.T) {
	root := goRepo(t)
	server := engineAt(t, root, false)
	server.holdPendingCheck = true
	runIndex(t, server)
	put(t, root, "filler/p3/p.go", fillerEdit)
	runIndex(t, server)
	release := holdIndexLock(t, root)
	server.indexMu.Lock()
	server.runPendingCheck(context.Background(), waiting(t, 50*time.Millisecond))
	pending := server.pendingCheck != nil
	server.indexMu.Unlock()
	if !pending {
		t.Error("the check gave up instead of staying pending")
	}
	began := time.Now()
	server.Close()
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("Close waited %s for another process", took)
	}
	release()
}

// holdIndexLock takes the index lock as another process would.
func holdIndexLock(t *testing.T, root string) (release func()) {
	t.Helper()
	other := engineAt(t, root, true)
	inside, done := make(chan struct{}), make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = other.index(context.Background(), "", func(context.Context) (bool, error) {
			close(inside)
			<-done
			return false, nil
		})
	}()
	<-inside
	return func() {
		close(done)
		<-finished
		other.Close()
	}
}

// An edit anywhere made a long-lived engine drop what one function stores
// and another calls (Hooks(cb), self.cb()), and the library references.
func TestMarkersOutliveAnEdit(t *testing.T) {
	root := t.TempDir()
	filler(t, root, ".py", pyFiller)
	put(t, root, "handlers.py", "def on_save(x):\n    return x\n")
	put(t, root, "reg.py", "from handlers import on_save\n\nclass Hooks:\n    def __init__(self, cb):\n        self.cb = cb\n\n    def fire(self):\n        return self.cb(1)\n\ndef make():\n    return Hooks(on_save)\n")
	put(t, root, "client.py", "import requests\n\ndef pull():\n    return requests.get('x')\n")
	server := engineAt(t, root, false)
	runIndex(t, server)
	put(t, root, "filler/p3.py", "def a3():\n    return b3()\n\ndef b3():\n    return 2\n")
	runIndex(t, server)
	if got := callersOf(t, server, "on_save"); !strings.Contains(got, "Hooks.fire") {
		t.Errorf("callers of the stored function: %q", got)
	}
	server.Close()
	checkLikeNew(t, root)
}

func TestPHPLibraryReferencesOutliveAnEdit(t *testing.T) {
	root := t.TempDir()
	filler(t, root, ".php", phpFiller)
	put(t, root, "src/net.php", "<?php\nuse Acme\\Http\\Client;\nfunction pull() { $c = new Client(); }\n")
	oneShotIndex(t, root)
	put(t, root, "filler/p3.php", "<?php\nfunction b3() { return 2; }\nfunction a3() { return b3(); }\n")
	oneShotIndex(t, root)
	checkLikeNew(t, root)
	if all := strings.Join(stored(t, root), "\n"); !strings.Contains(all, "Acme\\Http#Client") {
		t.Error("no reference to the library is stored at all")
	}
}

// app.ts reaches helper through index.ts, which goes away.
func TestDeletedBarrelFile(t *testing.T) {
	for _, oneShot := range []bool{true, false} {
		t.Run(fmt.Sprint("oneShot=", oneShot), func(t *testing.T) {
			root := t.TempDir()
			filler(t, root, ".ts", tsFiller)
			put(t, root, "src/util.ts", "export function helper(): number { return 1; }\n")
			put(t, root, "src/index.ts", "export * from './util';\n")
			put(t, root, "src/app.ts", "import { helper } from './index';\nexport function main(): number { return helper(); }\n")
			e := engineAt(t, root, oneShot)
			runIndex(t, e)
			if oneShot {
				e.Close()
				e = engineAt(t, root, true)
			}
			if err := os.Remove(filepath.Join(root, "src/index.ts")); err != nil {
				t.Fatal(err)
			}
			put(t, root, "filler/p3.ts", "export function a3() { return b3(); }\nfunction b3() { return 4; }\n")
			if notes := runIndex(t, e); !strings.Contains(notes, "edge construction: incremental") {
				t.Fatalf("not the incremental path:\n%s", notes)
			}
			e.Close()
			checkLikeNew(t, root)
		})
	}
}

// A deleted Go package file takes the imports of it along: the splice left
// them in the store for the check to find.
func TestDeletedFileLeavesNoImports(t *testing.T) {
	root := goRepo(t)
	put(t, root, "core/more.go", "package core\n\nfunc More() int { return 1 }\n")
	server := engineAt(t, root, false)
	defer server.Close()
	server.holdPendingCheck = true
	runIndex(t, server)
	if err := os.Remove(filepath.Join(root, "core/more.go")); err != nil {
		t.Fatal(err)
	}
	put(t, root, "filler/p3/p.go", fillerEdit)
	runIndex(t, server)
	server.indexMu.Lock()
	server.runPendingCheck(context.Background(), waiting(t, afterAnEdit))
	note := server.spliceNote
	server.indexMu.Unlock()
	if note != "" {
		t.Error(note)
	}
	checkLikeNew(t, root)
}

// go list cannot load the module while one file imports a package nobody has
// written yet. The other edit of that run is caught up with later.
func TestChangesOfAFailedGoPassAreCaughtUpWith(t *testing.T) {
	root := goRepo(t)
	put(t, root, "svc/svc.go", "package svc\n\ntype Store struct{}\n\nfunc Open() *Store { return &Store{} }\n")
	put(t, root, "b/b.go", "package b\n\nimport \"example.com/incr/svc\"\n\ntype H struct{ mk func() *svc.Store }\n\nfunc NewH() H { return H{} }\n")
	put(t, root, "a/a.go", "package a\n\nfunc A() int { return 1 }\n")
	oneShotIndex(t, root)
	put(t, root, "a/a.go", "package a\n\nimport \"example.com/incr/newpkg\"\n\nfunc A() int { return newpkg.N() }\n")
	put(t, root, "b/b.go", "package b\n\nimport \"example.com/incr/svc\"\n\ntype H struct{ mk func() *svc.Store }\n\nfunc NewH() H { return H{mk: svc.Open} }\n\nfunc (h H) Put() { h.mk() }\n")
	if notes := oneShotIndex(t, root); !strings.Contains(notes, "go list failed") {
		t.Skipf("go list did not fail:\n%s", notes)
	}
	if again := oneShotIndex(t, root); !strings.Contains(again, "go has not got through 2 changed file(s)") {
		t.Errorf("a no-change run does not say what is missing:\n%s", again)
	}
	put(t, root, "newpkg/n.go", "package newpkg\n\nfunc N() int { return 1 }\n")
	notes := oneShotIndex(t, root)
	if !strings.Contains(notes, "go: incremental pass") {
		t.Errorf("catching up took a full pass:\n%s", notes)
	}
	checkLikeNew(t, root)
}

// A nested module folded into the root module changes what go list lists,
// though no Go file did.
func TestNestedModuleFoldedIntoTheRoot(t *testing.T) {
	root := goRepo(t)
	put(t, root, "apps/one/go.mod", "module example.com/incr/apps/one\n\ngo 1.22\n")
	put(t, root, "apps/one/inner/inner.go", "package inner\n\ntype W struct{}\n\nfunc New() *W { return &W{} }\n")
	put(t, root, "apps/one/main.go", "package main\n\nimport \"example.com/incr/apps/one/inner\"\n\ntype app struct{ mk func() *inner.W }\n\nfunc (a app) run() { a.mk() }\n\nfunc main() { a := app{mk: inner.New}; a.run() }\n")
	oneShotIndex(t, root)
	if err := os.Remove(filepath.Join(root, "apps/one/go.mod")); err != nil {
		t.Fatal(err)
	}
	oneShotIndex(t, root)
	checkLikeNew(t, root)
}

// A repository whose modules are all below its root.
func TestRepositoryWithoutARootModule(t *testing.T) {
	root := t.TempDir()
	put(t, root, "svc/a/go.mod", "module example.com/a\n\ngo 1.22\n")
	put(t, root, "svc/a/lib/lib.go", "package lib\n\nfunc Fetch() int { return 1 }\n")
	put(t, root, "svc/a/main.go", "package main\n\nimport \"example.com/a/lib\"\n\nfunc main() { lib.Fetch() }\n")
	put(t, root, "svc/b/go.mod", "module example.com/b\n\ngo 1.22\n")
	put(t, root, "svc/b/lib/lib.go", "package lib\n\nfunc Fetch() int { return 2 }\n")
	notes := oneShotIndex(t, root)
	if !strings.Contains(notes, "in its 2 nested module(s) are resolved from source, not type-checked") {
		t.Errorf("notes: %s", notes)
	}
	e := engineAt(t, root, true)
	defer e.Close()
	r, err := e.ChangeImpactScoped(context.Background(), "Fetch", "svc/a/lib/lib.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Callers) != 1 || r.Callers[0].FilePath != "svc/a/main.go" {
		t.Errorf("callers of a's Fetch: %v", r.Callers)
	}
	r, err = e.ChangeImpactScoped(context.Background(), "Fetch", "svc/b/lib/lib.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Callers) != 0 {
		t.Errorf("callers of b's Fetch: %v", r.Callers)
	}
}

// use.go passes T where Doer is asked for; the edge starts at T, in lib.
func TestUsedAsEndsWithTheUse(t *testing.T) {
	root := goRepo(t)
	put(t, root, "base/base.go", "package base\n\ntype Doer interface{ Do(n int) int }\n")
	put(t, root, "lib/lib.go", "package lib\n\ntype T struct{}\n\nfunc (t *T) Do(s string) int { return 2 }\n")
	put(t, root, "use/use.go", "package use\n\nimport (\n\t\"example.com/incr/base\"\n\t\"example.com/incr/lib\"\n)\n\nfunc Run(d base.Doer) int { return d.Do(1) }\n\nfunc Mk() int { t := &lib.T{}; return Run(t) }\n")
	oneShotIndex(t, root)
	if all := strings.Join(stored(t, root), "\n"); !strings.Contains(all, "used-as") {
		t.Fatal("the fixture makes no used-as edge")
	}
	put(t, root, "use/use.go", "package use\n\nimport \"example.com/incr/lib\"\n\nfunc Mk() int { t := &lib.T{}; return t.Do(\"\") }\n")
	oneShotIndex(t, root)
	checkLikeNew(t, root)
}

// A file that is not UTF-8, previewed: its names become patterns.
func TestPreviewOfALatin1File(t *testing.T) {
	root := t.TempDir()
	put(t, root, "a.ts", "export function main() {\n  return 1;\n}\n")
	e := engineAt(t, root, true)
	defer e.Close()
	runIndex(t, e)
	if _, _, err := e.PreviewChangeImpacts(context.Background(), [][2]string{{"main", "a.ts"}}, map[string][]byte{
		"a.ts": []byte("import { donn\xe9 as d } from './m';\nexport function main() {\n  return d(1);\n}\n")}); err != nil {
		t.Fatal(err)
	}
}
