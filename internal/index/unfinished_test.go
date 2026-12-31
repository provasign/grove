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

func TestChangesAdd(t *testing.T) {
	edge := func(from, to string) core.Edge {
		return core.Edge{From: from, To: to, Type: core.EdgeCalls, Source: core.EvidenceSourceNative}
	}
	c := changes{Files: []string{"a.go"}, Symbols: []symbolKey{{ID: "a.go::A@1", File: "a.go"}},
		Incoming: []core.Edge{edge("c.go::C@1", "a.go::A@1"), edge("b.go::B@1", "a.go::A@1")}}
	c.add(changes{FileSet: true, Files: []string{"b.go", "a.go"},
		Symbols:  []symbolKey{{ID: "a.go::A@2", File: "a.go"}, {ID: "b.go::B@1", File: "b.go"}},
		Incoming: []core.Edge{edge("c.go::C@1", "a.go::A@1"), edge("d.go::D@1", "b.go::B@1")}})
	if got := strings.Join(c.Files, " "); got != "a.go b.go" || !c.FileSet {
		t.Errorf("files %q, file set %v", got, c.FileSet)
	}
	var ids, from []string
	for _, k := range c.Symbols {
		ids = append(ids, k.ID)
	}
	for _, e := range c.Incoming {
		from = append(from, e.From)
	}
	sort.Strings(from)
	if got := strings.Join(ids, " "); got != "a.go::A@1 b.go::B@1" {
		t.Errorf("symbols before the changes: %s", got)
	}
	// B's call is b.go's own fact, and b.go changed.
	if got := strings.Join(from, " "); got != "c.go::C@1 d.go::D@1" {
		t.Errorf("incoming edges from %s", got)
	}
}

func TestUnreadableNoteMeansEverything(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	i := New(parser.NewEngine(), st)
	ctx := context.Background()
	if c, err := i.loadUnfinished(ctx); c != nil || err != nil {
		t.Errorf("a new store has a note: %+v %v", c, err)
	}
	if err := st.SetMeta(ctx, metaUnfinished, "{half"); err != nil {
		t.Fatal(err)
	}
	if c, err := i.loadUnfinished(ctx); err != nil || c == nil || !c.All {
		t.Errorf("note: %+v %v", c, err)
	}
}

// goWith puts a go command on PATH that runs body first; $real is the
// real one.
func goWith(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in for go")
	}
	real, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\nreal="+real+"\n"+body+"\nexec \"$real\" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func nativeFacts(t *testing.T, st *store.Store) string {
	t.Helper()
	edges, err := st.EdgesBySource(context.Background(), string(core.EvidenceSourceNative))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range edges {
		if e.Type == core.EdgeCalls || e.Type == core.EdgeImplements || e.Type == core.EdgeOverrides {
			from, _, _ := strings.Cut(e.From, "@")
			to, _, _ := strings.Cut(e.To, "@")
			out = append(out, from+" "+string(e.Type)+" "+to)
		}
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

var slowGoRepo = map[string]string{
	"go.mod":    "module ex.com/m\n\ngo 1.22\n",
	"a/a.go":    "package a\n\ntype I interface{ Run() }\n\ntype T struct{}\n\nfunc (T) Run() { helper() }\n\nfunc helper() {}\n",
	"b/main.go": "package b\n\nimport \"ex.com/m/a\"\n\nfunc use(i a.I) { i.Run() }\n\nfunc Main() { v := a.T{}; v.Run(); use(v) }\n",
}

const slowGoEdit = "package a\n\nimport \"strings\"\n\ntype I interface{ Run() }\n\ntype T struct{}\n\nfunc (T) Run() { helper() }\n\nfunc helper() { _ = strings.ToUpper(\"x\") }\n"

// The compiled dependencies are not there in time: the pass types them from
// source within its budget, and no edge is lost.
func TestGoPassWithoutExportDataInTime(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "slow")
	goWith(t, "case \"$*\" in *-export*) [ -e "+flag+" ] && exec sleep 60;; esac")
	root := t.TempDir()
	writeFiles(t, root, slowGoRepo)
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	idx := NewWithNativeConfig(parser.NewEngine(), st, native.Config{Enabled: true, Timeout: 20 * time.Second, TimeoutPinned: true})
	if _, _, err := idx.Index(ctx, root); err != nil {
		t.Fatal(err)
	}
	before := nativeFacts(t, st)
	writeFiles(t, root, map[string]string{"a/a.go": slowGoEdit})
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, res, err := idx.Index(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if after := nativeFacts(t, st); after != before {
		t.Errorf("compiler edges after the edit:\n%s\nbefore:\n%s\n%s", after, before, strings.Join(res.Native, "\n"))
	}
}

// go hangs. The edges stay, the change is owed, a run with nothing to index
// says so, and the pass is made when it is due.
func TestHangingGoPassIsMadeUpFor(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "hang")
	goWith(t, "[ -e "+flag+" ] && exec sleep 60")
	root := t.TempDir()
	writeFiles(t, root, slowGoRepo)
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	idx := NewWithNativeConfig(parser.NewEngine(), st, native.Config{Enabled: true, Timeout: 20 * time.Second, TimeoutPinned: true})
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	idx.now = clock.now
	if _, _, err := idx.Index(ctx, root); err != nil {
		t.Fatal(err)
	}
	before := nativeFacts(t, st)
	if !strings.Contains(before, "T implements") {
		t.Fatalf("the fixture has no compiler edges:\n%s", before)
	}
	writeFiles(t, root, map[string]string{"a/a.go": slowGoEdit})
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	idx.nativeConfig.Timeout = 2 * time.Second
	run := func() string {
		t.Helper()
		_, res, err := idx.Index(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(res.Native, "\n")
	}
	if notes := run(); !strings.Contains(notes, "go: timed out after 2s") {
		t.Fatalf("notes:\n%s", notes)
	}
	if after := nativeFacts(t, st); !strings.Contains(after, "b/main.go::Main calls a/a.go::T.Run") {
		t.Errorf("another package's compiler edges are gone:\n%s", after)
	}
	// The first time-out is tried again at once, the second waits.
	if notes := run(); !strings.Contains(notes, "go: retrying the changes its last pass did not get through") || !strings.Contains(notes, "go: timed out after 2s") {
		t.Errorf("notes of the next run:\n%s", notes)
	}
	if notes := run(); !strings.Contains(notes, "go has not got through 1 changed file(s) (timed out after 2s); next retry in 2m0s") {
		t.Errorf("notes of a run with no change:\n%s", notes)
	}
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	idx.nativeConfig.Timeout = 20 * time.Second
	clock.t = clock.t.Add(3 * time.Minute)
	if notes := run(); !strings.Contains(notes, "go: retrying the changes its last pass did not get through") || !strings.Contains(notes, "go: incremental pass") {
		t.Errorf("notes of the retry:\n%s", notes)
	}
	if after := nativeFacts(t, st); after != before {
		t.Errorf("compiler edges after the retry:\n%s\nbefore:\n%s", after, before)
	}
	if notes := run(); !strings.Contains(notes, "no file changes since last index (run index --force") {
		t.Errorf("not settled:\n%s", notes)
	}
}

// Very many owed changes cost a full pass, not a note read by every run.
func TestOwedNoteStaysSmall(t *testing.T) {
	limit := maxOwedBytes
	defer func() { maxOwedBytes = limit }()
	for _, small := range []bool{false, true} {
		maxOwedBytes = limit
		if small {
			maxOwedBytes = 10
		}
		root := t.TempDir()
		ctx := context.Background()
		writeFiles(t, root, slowGoRepo)
		st, err := store.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		idx := New(parser.NewEngine(), st)
		if _, _, err := idx.Index(ctx, root); err != nil {
			t.Fatal(err)
		}
		if !idx.loadNativeComplete(ctx)["go"] {
			t.Skip("no Go pass")
		}
		writeFiles(t, root, map[string]string{"a/a.go": slowGoEdit})
		idx.nativeConfig.Timeout, idx.nativeConfig.TimeoutPinned = time.Nanosecond, true
		if _, _, err := idx.Index(ctx, root); err != nil {
			t.Fatal(err)
		}
		owes, done := idx.loadNativeOwed(ctx)["go"] != nil, idx.loadNativeComplete(ctx)["go"]
		if owes == small || done == small {
			t.Errorf("limit %d: owed %v, complete %v", maxOwedBytes, owes, done)
		}
		st.Close()
	}
}

// A changed build file is due for its analyzer. With no source of its
// languages in the repository, the pass stayed due and every index rebuilt
// the edges.
func TestChangedInputOfAnAnalyzerWithoutFiles(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	writeFiles(t, root, map[string]string{"package.json": "{}", "a.rb": "def a\n  b\nend\n\ndef b\nend\n"})
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	idx := New(parser.NewEngine(), st)
	if _, _, err := idx.Index(ctx, root); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{"package.json": "{\"name\":\"x\"}"})
	if _, _, err := idx.Index(ctx, root); err != nil {
		t.Fatal(err)
	}
	_, res, err := idx.Index(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(res.Native, "\n"); !strings.Contains(notes, "no file changes since last index") {
		t.Errorf("still at work:\n%s", notes)
	}
}
