package grove

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/native"
	"github.com/provasign/grove/internal/store"
)

// A compiler that is missing, fails, or is turned off for a while. Whatever
// happened in between, once it is there again and its turn has come the
// index is like new, and until then it does not claim to be.

func indexAs(t *testing.T, root string, change func(*Config)) string {
	t.Helper()
	cfg := Config{RepoRoot: root, OneShot: true}
	if change != nil {
		change(&cfg)
	}
	e, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	return runIndex(t, e)
}

func withMeta(t *testing.T, root string, do func(st *store.Store)) {
	t.Helper()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	do(st)
}

// retriesDue is time passing: every scheduled retry is due.
func retriesDue(t *testing.T, root string) {
	t.Helper()
	withMeta(t, root, func(st *store.Store) {
		raw, _, _ := st.GetMeta(context.Background(), "native-retry")
		state := map[string]map[string]any{}
		if raw == "" || json.Unmarshal([]byte(raw), &state) != nil {
			return
		}
		for _, r := range state {
			r["next"] = 1
		}
		b, _ := json.Marshal(state)
		if err := st.SetMeta(context.Background(), "native-retry", string(b)); err != nil {
			t.Fatal(err)
		}
	})
}

func metaOf(t *testing.T, root, key string) (v string) {
	t.Helper()
	withMeta(t, root, func(st *store.Store) { v, _, _ = st.GetMeta(context.Background(), key) })
	return v
}

// settled: nothing is left to do.
func settled(t *testing.T, root string) {
	t.Helper()
	retriesDue(t, root)
	if notes := oneShotIndex(t, root); !strings.Contains(notes, "no file changes since last index (run index --force") {
		t.Errorf("still at work:\n%s", notes)
	}
}

const (
	libGo   = "package a\n\ntype I interface{ Run() }\n\ntype T struct{}\n\nfunc (T) Run() { helper() }\n\nfunc helper() {\n\ttype loc struct{ n int }\n\tv := loc{1}\n\t_ = v.n\n}\n"
	libGo2  = "package a\n\ntype I interface{ Run() }\n\ntype T struct{}\n\nfunc (T) Run() { helper() }\n\ntype U struct{}\n\nfunc (U) Run() { helper() }\n\nfunc helper() {}\n"
	javaB   = "package p.b;\npublic class B {\n  public B foo() { return this; }\n  public B baz() { return this; }\n}\n"
	javaA   = "package p.a;\nimport p.b.B;\npublic class A {\n  static <X> X id(X x) { return x; }\n  void run(B b) { id(b.baz()).foo(); }\n}\n"
	javaA2  = "package p.a;\nimport p.b.B;\npublic class A {\n  static <X> X id(X x) { return x; }\n  void run(B b) { id(b.baz()).foo(); }\n  void run2(B b) { id(b.baz()).foo(); }\n}\n"
	fillerF = "package p.f#;\npublic class F {\n  public F foo() { return bar(); }\n  F bar() { return this; }\n}\n"
)

func typedGoRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	put(t, root, "go.mod", "module ex.com/m\n\ngo 1.22\n")
	put(t, root, "a/a.go", libGo)
	put(t, root, "b/main.go", "package b\n\nimport \"ex.com/m/a\"\n\nfunc use(i a.I) { i.Run() }\n\nfunc Main() { v := a.T{}; v.Run(); use(v) }\n")
	for i := 0; i < 20; i++ {
		n := strconv.Itoa(i)
		put(t, root, "filler/p"+n+"/p.go", "package p"+n+"\n\ntype H struct{ f func() int }\n\nfunc A() int { h := H{f: B}; return h.f() }\n\nfunc B() int { return 1 }\n")
	}
	return root
}

func javaRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	put(t, root, "settings.gradle", "rootProject.name='x'\n")
	put(t, root, "p/b/B.java", javaB)
	put(t, root, "p/a/A.java", javaA)
	for i := 0; i < 20; i++ {
		n := strconv.Itoa(i)
		put(t, root, "p/f"+n+"/F.java", strings.ReplaceAll(fillerF, "#", n))
	}
	if notes := oneShotIndex(t, root); !strings.Contains(notes, "javac attributed") {
		t.Skipf("no JDK:\n%s", notes)
	}
	return root
}

// withoutGo runs do with no go on PATH.
func withoutGo(t *testing.T, do func()) {
	t.Helper()
	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	do()
	t.Setenv("PATH", path)
}

func forced(c *Config) { c.ForceIndex = true }

func TestGoMissingForAWhile(t *testing.T) {
	for name, meanwhile := range map[string]func(t *testing.T, root string){
		"an edit": func(t *testing.T, root string) {
			put(t, root, "a/a.go", libGo2)
			withoutGo(t, func() { oneShotIndex(t, root) })
		},
		"a deletion": func(t *testing.T, root string) {
			_ = os.RemoveAll(filepath.Join(root, "filler/p1"))
			withoutGo(t, func() { oneShotIndex(t, root) })
		},
		"a forced run": func(t *testing.T, root string) {
			withoutGo(t, func() { indexAs(t, root, forced) })
		},
		"a forced run stopped, then a run": func(t *testing.T, root string) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			e, err := Open(ctx, Config{RepoRoot: root, OneShot: true, ForceIndex: true, OnIndexProgress: func(p IndexProgress) {
				if p.Phase == "native" {
					cancel()
				}
			}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Index(ctx, ""); err == nil {
				t.Fatal("not stopped")
			}
			e.Close()
			withoutGo(t, func() { oneShotIndex(t, root) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := typedGoRepo(t)
			oneShotIndex(t, root)
			meanwhile(t, root)
			retriesDue(t, root)
			oneShotIndex(t, root)
			checkLikeNew(t, root)
			settled(t, root)
		})
	}
}

func TestCompilersTurnedOffForAWhile(t *testing.T) {
	off := false
	for name, turnOff := range map[string]func(*Config){
		"all":  func(c *Config) { c.NativeAnalyzers = &off },
		"only": func(c *Config) { c.NativeDisabledLanguages = []string{"go"} },
	} {
		t.Run(name, func(t *testing.T) {
			root := typedGoRepo(t)
			oneShotIndex(t, root)
			put(t, root, "a/a.go", libGo2)
			indexAs(t, root, turnOff)
			if s := indexState(t, root); len(s.NativeComplete) != 0 {
				t.Errorf("complete without compiler edges: %v", s.NativeComplete)
			}
			retriesDue(t, root)
			if notes := indexAs(t, root, turnOff); !strings.Contains(notes, "no file changes") {
				t.Errorf("a compiler that is off is asked for:\n%s", notes)
			}
			oneShotIndex(t, root)
			checkLikeNew(t, root)
			settled(t, root)
		})
	}
}

// Owed or invalidated, then turned off: nothing to do until it is on again.
func TestNoWorkForACompilerThatIsOff(t *testing.T) {
	off := func(c *Config) { c.NativeDisabledLanguages = []string{"go"} }
	quiet := func(t *testing.T, root string) {
		t.Helper()
		for i := 0; i < 2; i++ {
			retriesDue(t, root)
			if notes := indexAs(t, root, off); !strings.Contains(notes, "no file changes") {
				t.Errorf("run %d:\n%s", i, notes)
			}
		}
	}
	t.Run("invalidated", func(t *testing.T) {
		root := typedGoRepo(t)
		indexAs(t, root, off)
		put(t, root, "go.mod", "module ex.com/m\n\ngo 1.21\n")
		indexAs(t, root, off)
		quiet(t, root)
	})
	t.Run("owed", func(t *testing.T) {
		root := typedGoRepo(t)
		oneShotIndex(t, root)
		put(t, root, "a/a.go", "package a\n\nimport \"ex.com/m/nope\"\n\nfunc F() { nope.X() }\n")
		oneShotIndex(t, root)
		if metaOf(t, root, "native-owed") == "{}" {
			t.Skip("go list did not fail")
		}
		quiet(t, root)
	})
}

// foo is called something else while javac fails, and has its name back when
// it works again. Its caller is in a package nobody edited.
func TestRenameTakenBackAfterAFailedPass(t *testing.T) {
	root := javaRepo(t)
	put(t, root, "p/b/B.java", strings.ReplaceAll(javaB, "foo", "fooRenamed"))
	t.Setenv("GROVE_NATIVE_TIMEOUT", "1ms")
	oneShotIndex(t, root)
	t.Setenv("GROVE_NATIVE_TIMEOUT", "")
	put(t, root, "p/b/B.java", javaB)
	oneShotIndex(t, root)
	checkLikeNew(t, root)
	settled(t, root)
}

func TestJDKMissingForAWhile(t *testing.T) {
	t.Run("a forced run", func(t *testing.T) {
		root := javaRepo(t)
		put(t, root, "p/a/A.java", javaA2)
		back := native.HideJDK()
		indexAs(t, root, forced)
		back()
		retriesDue(t, root)
		oneShotIndex(t, root)
		checkLikeNew(t, root)
	})
	t.Run("edits", func(t *testing.T) {
		root := javaRepo(t)
		back := native.HideJDK()
		for i := 0; i < 3; i++ {
			put(t, root, "p/a/A.java", javaA2+strings.Repeat("// x\n", i))
			oneShotIndex(t, root)
		}
		for i := 0; i < 8; i++ {
			retriesDue(t, root)
			oneShotIndex(t, root)
		}
		notes := oneShotIndex(t, root)
		back()
		// Looking for a JDK is cheap and stays frequent.
		if !strings.Contains(notes, "java has no completed pass") || strings.Contains(notes, "h") && strings.Contains(notes, "next retry in 1h") {
			t.Errorf("notes without a JDK:\n%s", notes)
		}
		var state map[string]struct{ Next int64 }
		_ = json.Unmarshal([]byte(metaOf(t, root, "native-retry")), &state)
		if wait := time.Until(time.Unix(0, state["java"].Next)); wait > 11*time.Minute {
			t.Errorf("next look for a JDK in %s", wait)
		}
		retriesDue(t, root)
		oneShotIndex(t, root)
		checkLikeNew(t, root)
	})
}

// Failures that take no time must not buy a hanging tool more of it.
func TestBudgetGrowsWithTimeoutsOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in for go")
	}
	root := typedGoRepo(t)
	oneShotIndex(t, root)
	for i := 0; i < 3; i++ {
		put(t, root, "a/a.go", fmt.Sprintf("package a\n\nimport \"ex.com/m/newpkg\"\n\nfunc F() int { return newpkg.N() + %d }\n", i))
		oneShotIndex(t, root)
	}
	var state map[string]struct{ Failures, Timeouts int }
	if err := json.Unmarshal([]byte(metaOf(t, root, "native-retry")), &state); err != nil {
		t.Fatal(err)
	}
	if s := state["go"]; s.Failures != 3 || s.Timeouts != 0 {
		t.Errorf("after three failures: %+v", s)
	}
}

func TestLoweredFloorBringsEdgesBack(t *testing.T) {
	root := typedGoRepo(t)
	high, none := 0.95, 0.0
	indexAs(t, root, func(c *Config) { c.MinEdgeConfidence = &high })
	put(t, root, "filler/p3/p.go", "package p3\n\nfunc A() int { return B() }\n\nfunc B() int { return 2 }\n")
	indexAs(t, root, func(c *Config) { c.MinEdgeConfidence = &none })
	checkLikeNew(t, root)
	if notes := indexAs(t, root, func(c *Config) { c.MinEdgeConfidence = &none }); !strings.Contains(notes, "no file changes") {
		t.Errorf("the same floor again:\n%s", notes)
	}
}

// Another process holds the index lock while the background check waits for
// it. Neither Index nor Close waits with it.
func TestNobodyWaitsForTheBackgroundCheck(t *testing.T) {
	root := typedGoRepo(t)
	server := engineAt(t, root, false)
	server.holdPendingCheck = true
	runIndex(t, server)
	put(t, root, "filler/p3/p.go", "package p3\n\nfunc A() int { return B() }\n\nfunc B() int { return 2 }\n")
	runIndex(t, server)
	release := holdIndexLock(t, root)
	server.checkInBackground()
	time.Sleep(100 * time.Millisecond)
	began := time.Now()
	if _, err := server.Index(waiting(t, time.Second), ""); err == nil {
		t.Error("indexed without the lock")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("Index with a second to go returned after %s", took)
	}
	server.checkInBackground()
	time.Sleep(100 * time.Millisecond)
	began = time.Now()
	server.Close()
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("Close took %s", took)
	}
	release()
	oneShotIndex(t, root)
	checkLikeNew(t, root)
}

// Very many owed changes cost a full pass, not a note read by every run.
func TestOwedNoteStaysSmall(t *testing.T) {
	root := t.TempDir()
	put(t, root, "go.mod", "module ex.com/m\n\ngo 1.22\n")
	body := func(v int) string {
		var b strings.Builder
		b.WriteString("package p\n\n")
		for k := 0; k < 100; k++ {
			fmt.Fprintf(&b, "func SomeQuiteLongFunctionName%d(argument int, other string) (int, error) { return %d, nil }\n", k, v)
		}
		return b.String()
	}
	for i := 0; i < 220; i++ {
		put(t, root, fmt.Sprintf("some/longer/directory/p%d/p.go", i), body(1))
	}
	oneShotIndex(t, root)
	for i := 0; i < 180; i++ {
		put(t, root, fmt.Sprintf("some/longer/directory/p%d/p.go", i), body(2))
	}
	t.Setenv("GROVE_NATIVE_TIMEOUT", "1ms")
	oneShotIndex(t, root)
	if n := len(metaOf(t, root, "native-owed")); n > 2<<20 {
		t.Errorf("%d bytes owed", n)
	}
	if done := metaOf(t, root, core.MetaNativeComplete); strings.Contains(done, "go") {
		t.Errorf("complete with nothing owed: %s", done)
	}
}
