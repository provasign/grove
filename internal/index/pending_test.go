package index

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/native"
	"github.com/provasign/grove/internal/parser"
	"github.com/provasign/grove/internal/store"
)

// django 7b09ce8280 renamed a module and changed the files importing it; the
// Python pass ran out of time, twice, and both runs looked like any other. The
// index says what it waits for, a copy of it on another machine does too and
// gives the next pass more time, and that pass leaves what a full index has.
func TestTimedOutPassIsPendingUntilDone(t *testing.T) {
	real, err := exec.LookPath("python3")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs python3 and a shell")
	}
	hang, bin := filepath.Join(t.TempDir(), "hang"), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "python3"), []byte("#!/bin/sh\n[ -e "+hang+" ] && exec sleep 60\nexec "+real+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := t.TempDir()
	const module = "class Thing:\n    pass\n\ndef make() -> Thing:\n    return Thing()\n"
	user := func(name string) string {
		return "from pkg." + name + " import Thing\n\ndef use(t: Thing) -> Thing:\n    return t\n"
	}
	writeFiles(t, root, map[string]string{"pyproject.toml": "[project]\nname = \"p\"\n", "pkg/__init__.py": "", "pkg/old.py": module, "one.py": user("old"), "two.py": user("old"), "other.py": "def other():\n    return 1\n"})
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	idx := NewWithNativeConfig(parser.NewEngine(), st, native.Config{Enabled: true, Timeout: 20 * time.Second})
	run := func() string {
		t.Helper()
		_, res, err := idx.Index(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(res.Native, "\n")
	}
	pending := func() []core.PendingAnalysis {
		t.Helper()
		s, err := st.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s.Pending
	}
	if notes := run(); len(pending()) != 0 || !strings.Contains(notes, "python: full pass") {
		t.Fatalf("after a finished index: %+v\n%s", pending(), notes)
	}

	if err := os.Rename(filepath.Join(root, "pkg/old.py"), filepath.Join(root, "pkg/new.py")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{"one.py": user("new"), "two.py": user("new")})
	if err := os.WriteFile(hang, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	idx.nativeConfig.Timeout = time.Second
	run()
	p := pending()
	if len(p) != 1 || p[0].Analyzer != "python" || p[0].Files == 0 || !p[0].TimedOut || !p[0].Stale || !strings.Contains(p[0].Reason, "timed out after 1s") {
		t.Fatalf("pending: %+v", p)
	}

	// Saved and loaded elsewhere: the retry schedule stays behind. The next
	// commit touches Python again, and the machine is as slow.
	if err := st.SetMeta(ctx, metaNativeRetry, ""); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{"other.py": "def other():\n    return 2\n"})
	if notes := run(); !strings.Contains(notes, "timed out after 2s") {
		t.Errorf("the second try did not get more time:\n%s", notes)
	}
	if p := pending(); len(p) != 1 || !p[0].Stale || p[0].Files < 3 {
		t.Errorf("pending after the second try: %+v", p)
	}

	// Nothing changed since: it is still pending, then made up for.
	if err := st.SetMeta(ctx, metaNativeRetry, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(hang); err != nil {
		t.Fatal(err)
	}
	idx.nativeConfig.Timeout = 20 * time.Second
	if notes := run(); !strings.Contains(notes, "python: incremental pass") {
		t.Errorf("not made up for by an incremental pass:\n%s", notes)
	}
	if p := pending(); len(p) != 0 {
		t.Errorf("still pending: %+v", p)
	}
	facts := func(st *store.Store) string {
		edges, err := st.AllEdges(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range edges {
			out = append(out, e.From+" "+string(e.Type)+" "+e.To+" "+string(e.Source)+" "+string(e.Reason))
		}
		sort.Strings(out)
		return strings.Join(out, "\n")
	}
	got := facts(st)
	fresh := t.TempDir()
	if err := os.CopyFS(fresh, os.DirFS(root)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(fresh, ".grove")); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, _, err := NewWithNativeConfig(parser.NewEngine(), st2, native.Config{Enabled: true, Timeout: 20 * time.Second}).Index(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if want := facts(st2); got != want || !strings.Contains(got, "one.py::use") {
		t.Errorf("edges:\n%s\n\nfull index:\n%s", got, want)
	}
}

// A first pass that did not finish leaves nothing old behind, and a tool that
// was never there nothing to wait for; one that went missing does.
func TestPendingAnalysis(t *testing.T) {
	late := native.Result{Incomplete: map[string]native.Incomplete{"python": {Full: true, TimedOut: true, Reason: "timed out after 30m0s"}}}
	gone := native.Result{Incomplete: map[string]native.Incomplete{"python": {Unavailable: true, Reason: "python3 not found"}}}
	done := map[string]bool{"python": true}
	none := map[string]bool{}
	if p := pendingAnalysis(none, none, nil, late, nil); len(p) != 1 || p[0].Stale || !p[0].TimedOut || p[0].Files != 0 {
		t.Errorf("first pass: %+v", p)
	}
	if p := pendingAnalysis(none, none, nil, gone, nil); len(p) != 0 {
		t.Errorf("never there: %+v", p)
	}
	p := pendingAnalysis(none, done, nil, gone, nil)
	if len(p) != 1 || !p[0].Stale || p[0].Reason != "python3 not found" {
		t.Fatalf("went missing: %+v", p)
	}
	if again := pendingAnalysis(none, none, nil, gone, p); len(again) != 1 || !again[0].Stale {
		t.Errorf("still missing on the next run: %+v", again)
	}
	if again := pendingAnalysis(done, none, nil, native.Result{Completed: []string{"python"}}, p); len(again) != 0 {
		t.Errorf("after a finished pass: %+v", again)
	}
	if again := pendingAnalysis(none, none, nil, native.Result{NoFiles: []string{"python"}}, p); len(again) != 0 {
		t.Errorf("no Python left: %+v", again)
	}
}
