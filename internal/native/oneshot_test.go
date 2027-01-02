package native

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/provasign/grove/internal/core"
)

func script(t *testing.T, path, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in for a tool")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func source(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDescendants(t *testing.T) {
	table := "  1 0\n 10 1\n 11 10\n 12 11\n 13 10\n 20 1\nPID PPID\n 11 11\n"
	got := descendants(table, 10)
	slices.Sort(got)
	if !slices.Equal(got, []int{11, 12, 13}) {
		t.Errorf("descendants of 10: %v", got)
	}
	if got := descendants(table, 20); len(got) != 0 {
		t.Errorf("descendants of 20: %v", got)
	}
}

// A wrapper that starts the real tool as a child, instead of becoming it,
// kept the index waiting past the deadline, and the child kept running.
func TestDeadlineEndsATool(t *testing.T) {
	root := t.TempDir()
	mark := filepath.Join(root, "finished")
	script(t, filepath.Join(root, "tool"), "sh -c 'sleep 6; echo done > "+mark+"'\nexit 0\n")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	began := time.Now()
	if out, err := oneShot(ctx, filepath.Join(root, "tool")).Output(); err == nil {
		t.Errorf("the tool finished: %q", out)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("returned after %s", took)
	}
	time.Sleep(time.Until(began.Add(8 * time.Second)))
	if _, err := os.Stat(mark); err == nil {
		t.Error("the tool's child ran on to its end")
	}
}

func TestExportWaitLeavesTimeForTheFallback(t *testing.T) {
	t.Setenv("GROVE_GO_EXPORT_TIMEOUT", "")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if w := goExportWait(ctx); w > 15*time.Second || w < 10*time.Second {
		t.Errorf("wait %s of 30s", w)
	}
	if w := goExportWait(context.Background()); w != 2*time.Minute {
		t.Errorf("wait without a deadline: %s", w)
	}
}

func TestJVMBuildFiles(t *testing.T) {
	for _, f := range []string{"pom.xml", "a/build.gradle.kts", "core/spring-core.gradle", "gradle/dependencies.gradle",
		"gradle/libs.versions.toml", "gradle/test.versions.toml", "gradle.lockfile", "gradle/dependency-locks/compile.lockfile",
		"buildSrc/src/main/kotlin/Versions.kt", "build-logic/conventions/src/main/kotlin/java-library.gradle.kts", "gradle.properties"} {
		if got := CompilerInputAnalyzers(f); !slices.Equal(got, []string{"java", "kotlin"}) {
			t.Errorf("%s: %v", f, got)
		}
	}
	for _, f := range []string{"src/main/java/A.java", "app/Versions.kt", "Cargo.toml", "app.properties"} {
		if jvmBuildFile(f) {
			t.Errorf("%s taken for a build file", f)
		}
	}
	root := t.TempDir()
	source(t, root, map[string]string{"build.gradle": "apply from: 'gradle/dependencies.gradle'\n", "gradle/dependencies.gradle": "ext.v='1'\n"})
	before := buildFilesKey(root, "jdk")
	source(t, root, map[string]string{"gradle/dependencies.gradle": "ext.v='2'\n"})
	if buildFilesKey(root, "jdk") == before {
		t.Error("an edited script keeps the cached classpath")
	}
}

// One module's repository wants a login. The note says to let the build read
// NEXUS_PW, and doing that has to help.
func TestPartialClasspathIsAskedForAgain(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	jarA, jarB, allowed := filepath.Join(bin, "a.jar"), filepath.Join(bin, "b.jar"), filepath.Join(bin, "logged-in")
	source(t, bin, map[string]string{"a.jar": "x", "b.jar": "x"})
	module := func(name, jar string) string {
		return "echo '[INFO] --- dependency:3.6.1:build-classpath (default-cli) @ " + name + " ---'\necho '[INFO] Dependencies classpath:'\necho " + jar + "\n"
	}
	script(t, filepath.Join(bin, "mvn"), "echo run >> "+bin+"/runs\ncase \"$*\" in *collect*) exit 1;; esac\n"+module("a", jarA)+
		"if [ -n \"$NEXUS_PW\" ] || [ -e "+allowed+" ]; then\n"+module("b", jarB)+"exit 0\nfi\n"+
		"echo '[ERROR] Failed to execute goal on project b: 401 Unauthorized'\nexit 1\n")
	source(t, root, map[string]string{
		"pom.xml":   "<project><artifactId>p</artifactId><modules><module>a</module><module>b</module></modules></project>",
		"a/pom.xml": "<project><artifactId>a</artifactId></project>",
		"b/pom.xml": "<project><artifactId>b</artifactId></project>",
	})
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NEXUS_PW", "pw")
	runs := func() int {
		b, _ := os.ReadFile(filepath.Join(bin, "runs"))
		return strings.Count(string(b), "run")
	}
	j := &jdk{home: "/nonexistent", java: "/nonexistent/java"}
	ask := func(ctx context.Context, again bool) (string, string) {
		cp, note, _ := javacClasspathCachedContexts(ctx, j, root, t.TempDir(), again)
		return cp, note
	}
	ctx := context.Background()
	if cp, note := ask(ctx, true); strings.Contains(cp, jarB) || !strings.Contains(cp, jarA) || note == "" {
		t.Fatalf("first: %q %q", cp, note)
	}
	n := runs()
	if ask(ctx, false); runs() != n {
		t.Error("an incremental run asked Maven again for an unchanged build")
	}

	// A full pass asks again, and once: the Kotlin pass takes the answer.
	source(t, bin, map[string]string{"logged-in": ""})
	run := withClasspathMemo(ctx)
	if cp, note := ask(run, true); !strings.Contains(cp, jarB) || note != "" {
		t.Errorf("full pass after the login: %q %q", cp, note)
	}
	n = runs()
	if ask(run, true); runs() != n {
		t.Error("one index run asked twice")
	}
	if ask(withClasspathMemo(ctx), true); runs() != n {
		t.Error("a complete answer was asked for again")
	}

	// Naming the variable is a change of its own.
	_ = os.Remove(allowed)
	before := buildFilesKey(root, j.home)
	t.Setenv("GROVE_BUILD_ENV", "NEXUS_PW")
	if buildFilesKey(root, j.home) == before {
		t.Error("GROVE_BUILD_ENV keeps the classpath from before it was set")
	}
}

func TestNeutralDirectoryIsOutsideTheRepository(t *testing.T) {
	root := t.TempDir()
	// Not the temporary directory either: other users write to it.
	if dir := neutralNodeCWD(root); cleanResolved(dir) == cleanResolved(os.TempDir()) || isUnder(cleanResolved(root), cleanResolved(dir)) {
		t.Errorf("neutral directory %q", dir)
	}
	inside := filepath.Join(root, "tmp")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", inside)
	t.Setenv("TMP", inside)
	if dir := neutralNodeCWD(root); isUnder(cleanResolved(root), cleanResolved(dir)) {
		t.Errorf("neutral directory %q is in the repository", dir)
	}
}

// Out of time, whatever the analyzer: nothing counts as analyzed, the stored
// edges are to be carried, and the changes stay owed.
func TestIncrementalPassOutOfTime(t *testing.T) {
	root := t.TempDir()
	source(t, root, map[string]string{
		"go.mod": "module ex.com/m\n\ngo 1.22\n", "a/a.go": "package a\n\nfunc A() { B() }\n\nfunc B() {}\n",
		"pyproject.toml": "", "a.py": "import b\n", "b.py": "x = 1\n",
		"p/A.java": "package p;\nclass A { void a() { b(); } void b() {} }\n",
	})
	fn := func(file, lang, name string) core.SymbolRecord {
		return core.SymbolRecord{ID: file + "::" + name + "@1", FilePath: file, Name: name, QualifiedName: name, Kind: core.KindFunction, Language: lang, Span: core.LineRange{Start: 3, End: 3}, RawText: "x"}
	}
	symbols := []core.SymbolRecord{fn("a/a.go", "go", "A"), fn("a.py", "python", "f"), fn("p/A.java", "java", "a")}
	files := []string{"a/a.go", "a.py", "b.py", "p/A.java"}
	languages := map[string]bool{"go": true, "python": true, "java": true}
	for _, resident := range []bool{false, true} {
		cfg := Config{Enabled: true, Timeout: time.Nanosecond, TimeoutPinned: true, Resident: resident, Languages: languages}
		res := AnalyzeChangedFiles(context.Background(), root, symbols, cfg, languages, []string{"a/a.go", "a.py", "p/A.java"}, files)
		for name := range languages {
			if slices.Contains(res.Unavailable, name) {
				continue
			}
			why, ok := res.Incomplete[name]
			if !ok || why.Full || why.Reason == "" {
				t.Errorf("resident=%v %s: incomplete=%+v %v", resident, name, why, ok)
			}
			if !slices.Contains(res.SkippedLanguages, name) {
				t.Errorf("resident=%v %s: its stored edges are not carried", resident, name)
			}
		}
		if len(res.CaughtUp) > 0 || len(res.Completed) > 0 {
			t.Errorf("resident=%v: caught up %v, completed %v", resident, res.CaughtUp, res.Completed)
		}
	}
	StopTSWorkers(root)
}

// What an analyzer owes comes back with the next request, from the state
// before the first of the changes.
func TestTakeOnOwedChanges(t *testing.T) {
	before := core.SymbolRecord{ID: "a@1", FilePath: "a.go", Signature: "func A()"}
	between := core.SymbolRecord{ID: "a@2", FilePath: "a.go", Signature: "func A(int)"}
	other := core.SymbolRecord{ID: "b@1", FilePath: "b.go"}
	r := Request{ChangedFiles: []string{"a.go", "b.go"}, CallerFiles: []string{"c.go"}, PrevChanged: []core.SymbolRecord{between, other}}
	r.takeOn(Owed{ChangedFiles: []string{"a.go", "z.go"}, CallerFiles: []string{"d.go"}, PrevChanged: []core.SymbolRecord{before}, FileSetChanged: true})
	if !slices.Equal(r.ChangedFiles, []string{"a.go", "b.go", "z.go"}) || !slices.Equal(r.CallerFiles, []string{"c.go", "d.go"}) || !r.FileSetChanged {
		t.Errorf("request: %+v", r)
	}
	var ids []string
	for _, s := range r.PrevChanged {
		ids = append(ids, s.ID)
	}
	if !slices.Equal(ids, []string{"a@1", "b@1"}) {
		t.Errorf("symbols before the changes: %v", ids)
	}
}

// Two tests of one file each declare a type Actual.
func TestDeclaredTwiceInOneFile(t *testing.T) {
	root := t.TempDir()
	source(t, root, map[string]string{"a.test.ts": "it('a', () => {\n  type Actual = A\n})\n\n\n\n\n\n\nit('b', () => {\n  type Actual = B\n})\n"})
	parsed := core.SymbolRecord{ID: "a.test.ts::<top-level>@1", FilePath: "a.test.ts", BlobSHA: "1", Name: "<top-level>", Language: "typescript", Span: core.LineRange{Start: 1, End: 12}}
	decls := []compilerDecl{{File: "a.test.ts", Name: "Actual", Qualified: "Actual", Kind: "type", Start: 2, End: 2}, {File: "a.test.ts", Name: "Actual", Qualified: "Actual", Kind: "type", Start: 11, End: 11}}
	first := compilerDeclaredSymbolsFor(Request{Root: root, Symbols: []core.SymbolRecord{parsed}}, "typescript", decls)
	if len(first) != 1 {
		t.Fatalf("first pass: %v", first)
	}
	if again := compilerDeclaredSymbolsFor(Request{Root: root, Symbols: append([]core.SymbolRecord{parsed}, first...)}, "typescript", decls); len(again) != 0 {
		t.Errorf("declared again: %v", again)
	}
}

// Offline, two of three modules resolve, online all do. The first pass asks
// online as well (a CI job has no second), and a worse answer does not replace
// a better one.
func TestPartialClasspathIsAskedForOnline(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	source(t, bin, map[string]string{"a.jar": "x", "b.jar": "x", "c.jar": "x"})
	ok := func(name string) string {
		return "echo '[INFO] --- dependency:3.6.1:build-classpath (default-cli) @ " + name + " ---'\necho '[INFO] Dependencies classpath:'\necho " + filepath.Join(bin, name+".jar") + "\n"
	}
	failed := func(name string) string {
		return "echo '[ERROR] Failed to execute goal on project " + name + ": Could not resolve dependencies'\n"
	}
	down, worse := filepath.Join(bin, "down"), filepath.Join(bin, "worse")
	script(t, filepath.Join(bin, "mvn"), "case \"$*\" in *collect*) exit 1;; esac\n"+ok("a")+
		"if [ -e "+worse+" ]; then\n"+failed("b")+failed("c")+"exit 1\nfi\n"+ok("b")+
		"case \"$*\" in *'-o '*) "+failed("c")+"exit 1;; esac\n"+
		"if [ -e "+down+" ]; then\n"+failed("c")+"exit 1\nfi\n"+ok("c")+"exit 0\n")
	source(t, root, map[string]string{
		"pom.xml":   "<project><artifactId>p</artifactId><modules><module>a</module><module>b</module><module>c</module></modules></project>",
		"a/pom.xml": "<project><artifactId>a</artifactId></project>",
		"b/pom.xml": "<project><artifactId>b</artifactId></project>",
		"c/pom.xml": "<project><artifactId>c</artifactId></project>",
	})
	source(t, bin, map[string]string{"down": ""})
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	j := &jdk{home: "/nonexistent", java: "/nonexistent/java"}
	ask := func(again bool) string {
		cp, note, _ := javacClasspathCachedContexts(withClasspathMemo(context.Background()), j, root, t.TempDir(), again)
		var jars []string
		for _, e := range filepath.SplitList(cp) {
			jars = append(jars, filepath.Base(e))
		}
		if note != "" {
			jars = append(jars, "partial")
		}
		return strings.Join(jars, " ")
	}
	for _, step := range []struct {
		what   string
		before func()
		again  bool
		want   string
	}{
		{"first", nil, true, "a.jar b.jar partial"},
		{"registry down", nil, true, "a.jar b.jar partial"},
		{"fewer than before", func() { source(t, bin, map[string]string{"worse": ""}) }, true, "a.jar b.jar partial"},
		{"incremental after it", func() { _ = os.Remove(worse) }, false, "a.jar b.jar partial"},
		{"registry back", func() { _ = os.Remove(down) }, true, "a.jar b.jar c.jar"},
		{"a new checkout", func() { _ = os.RemoveAll(filepath.Join(root, ".grove")) }, true, "a.jar b.jar c.jar"},
	} {
		if step.before != nil {
			step.before()
		}
		if got := ask(step.again); got != step.want {
			t.Errorf("%s: %s, want %s", step.what, got, step.want)
		}
	}
}

// A module whose libraries do not resolve offline is listed from POMs alone. The
// list names jars that nobody downloaded: no complete classpath, and one more
// reason to ask online.
func TestListedJarsAreDownloaded(t *testing.T) {
	root, bin, repo := t.TempDir(), t.TempDir(), t.TempDir()
	here, late := filepath.Join(repo, "g", "here", "1", "here-1.jar"), filepath.Join(repo, "g", "late", "1", "late-1.jar")
	source(t, repo, map[string]string{"g/here/1/here-1.jar": "x"})
	source(t, root, map[string]string{
		"pom.xml":   "<project><artifactId>p</artifactId><modules><module>a</module><module>b</module></modules></project>",
		"a/pom.xml": "<project><artifactId>a</artifactId></project>",
		"b/pom.xml": "<project><artifactId>b</artifactId></project>",
	})
	down := filepath.Join(bin, "down")
	header := func(goal, module string) string {
		return "echo '[INFO] --- dependency:3.6.1:" + goal + " (default-cli) @ " + module + " ---'\n"
	}
	script(t, filepath.Join(bin, "mvn"), "case \"$*\" in *collect*)\n"+header("collect", "b")+"echo '[INFO]    g:late:jar:1:compile'\nexit 0;;\nesac\n"+
		header("build-classpath", "a")+"echo '[INFO] Dependencies classpath:'\necho "+here+"\n"+header("build-classpath", "b")+
		"case \"$*\" in *'-o '*) off=1;; esac\n"+
		"if [ -n \"$off\" ] || [ -e "+down+" ]; then echo '[ERROR] Failed to execute goal on project b: Could not resolve dependencies'; exit 1; fi\n"+
		"mkdir -p "+filepath.Dir(late)+"; echo x > "+late+"\necho '[INFO] Dependencies classpath:'\necho "+late+"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GROVE_MAVEN_ARGS", "-Dmaven.repo.local="+repo)
	ask := func() (string, string) {
		cp, note, _ := javacClasspathCachedContexts(withClasspathMemo(t.Context()), &jdk{home: "/nonexistent", java: "/nonexistent/java"}, root, t.TempDir(), true)
		return cp, note
	}
	source(t, bin, map[string]string{"down": ""})
	if cp, note := ask(); cp != here || !strings.Contains(note, "late-1.jar") {
		t.Errorf("registry down: %q, %q", cp, note)
	}
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	if cp, note := ask(); cp != here+string(os.PathListSeparator)+late || note != "" {
		t.Errorf("registry back: %q, %q", cp, note)
	}
}

// The script Grove gives Gradle reports what it cannot resolve and goes on, so
// Gradle exits 0 with an empty cache too. Each run here writes the answer
// named for it; the project's own wrapper is what runs, on Windows as well.
func TestGradleDownloadsWhatItsCacheLacks(t *testing.T) {
	jars := t.TempDir()
	source(t, jars, map[string]string{"a.jar": "x", "b.jar": "x"})
	ok := func(root, dir, jar string) string {
		return "#grove-context\t" + filepath.Join(root, dir) + "\tcompileClasspath\n" + filepath.Join(jars, jar) + "\n"
	}
	failed := func(root, dir, why string) string {
		return "#grove-failed\t" + filepath.Join(root, dir) + "\tcompileClasspath\t" + why + "\n"
	}
	for _, c := range []struct {
		name, want    string
		local, online func(root string) string // nil: Gradle fails
	}{
		{"empty cache", "a.jar b.jar",
			func(r string) string { return failed(r, "a", "offline") + failed(r, "b", "offline") },
			func(r string) string { return ok(r, "a", "a.jar") + ok(r, "b", "b.jar") }},
		{"half of it cached", "a.jar b.jar",
			func(r string) string { return ok(r, "a", "a.jar") + failed(r, "b", "offline") },
			func(r string) string { return ok(r, "a", "a.jar") + ok(r, "b", "b.jar") }},
		{"all cached", "a.jar b.jar",
			func(r string) string { return ok(r, "a", "a.jar") + ok(r, "b", "b.jar") }, nil},
		{"no network", "a.jar failed:offline",
			func(r string) string { return ok(r, "a", "a.jar") + failed(r, "b", "offline") }, nil},
		{"less online", "a.jar failed:offline",
			func(r string) string { return ok(r, "a", "a.jar") + failed(r, "b", "offline") },
			func(r string) string { return failed(r, "a", "down") + failed(r, "b", "down") }},
		{"the registry says why", "failed:401",
			func(r string) string { return failed(r, "a", "offline") },
			func(r string) string { return failed(r, "a", "401") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, tmp := t.TempDir(), t.TempDir()
			out := filepath.Join(tmp, "gradle-cp.txt")
			for name, answer := range map[string]func(string) string{"local": c.local, "online": c.online} {
				if answer != nil {
					source(t, tmp, map[string]string{name: answer(root)})
				}
			}
			local, online := filepath.Join(tmp, "local"), filepath.Join(tmp, "online")
			wrapper, body := "gradlew", "#!/bin/sh\ncase \"$*\" in *"+gradleNoReport+"*) ;; *) exit 1;; esac\ncase \"$*\" in *--offline*) cat '"+local+"' > '"+out+"~';; *) cat '"+online+"' > '"+out+"~';; esac\n"
			if runtime.GOOS == "windows" {
				wrapper = "gradlew.bat"
				body = "@echo off\r\necho %* | find \"--offline\" >nul\r\nif errorlevel 1 goto online\r\n" +
					"copy /y \"" + local + "\" \"" + out + "~\" >nul\r\nexit /b 0\r\n:online\r\n" +
					"copy /y \"" + online + "\" \"" + out + "~\" >nul\r\nexit /b %errorlevel%\r\n"
			}
			if err := os.WriteFile(filepath.Join(root, wrapper), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			a, why, answered := gradleClasspathWith(context.Background(), &jdk{home: tmp, java: filepath.Join(tmp, "java")}, gradleWrapper(root), root, filepath.Join(tmp, "s.gradle"), out)
			if !answered {
				t.Fatalf("no answer: %s", why)
			}
			var got []string
			for _, e := range filepath.SplitList(a.cp) {
				got = append(got, filepath.Base(e))
			}
			for _, x := range a.contexts {
				if x.Failed != "" {
					got = append(got, "failed:"+x.Failed)
					break
				}
			}
			if g := strings.Join(got, " "); g != c.want {
				t.Errorf("%s, want %s", g, c.want)
			}
		})
	}
}

// rust-analyzer installed later is news for the Rust pass; rustup's proxy
// without the component is not rust-analyzer.
func TestRustAnalyzerInstalled(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	source(t, root, map[string]string{"Cargo.toml": ""})
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("RUSTUP_HOME", "")
	t.Setenv("PATH", filepath.Join(home, ".cargo", "bin"))
	t.Setenv("GROVE_RUST_ANALYZER", "")
	script(t, filepath.Join(home, ".cargo", "bin", "rust-analyzer"), "exit 1\n")
	if RustAnalyzerInstalled(root) {
		t.Error("the proxy alone counts")
	}
	script(t, filepath.Join(home, ".rustup", "toolchains", "stable", "bin", "rust-analyzer"), "exit 0\n")
	if !RustAnalyzerInstalled(root) {
		t.Error("the component does not count")
	}
	if RustAnalyzerInstalled(t.TempDir()) {
		t.Error("asked for in a repository without Rust")
	}
}

func TestOwedBudget(t *testing.T) {
	for _, c := range []struct {
		owed Owed
		want time.Duration
	}{
		{Owed{}, 30 * time.Second},
		{Owed{Timeouts: 2}, 2 * time.Minute},
		{Owed{Timeouts: 9}, editCap},
		{Owed{Timeouts: 9, Scheduled: true}, completionCap},
	} {
		if got := c.owed.budget(30 * time.Second); got != c.want {
			t.Errorf("%+v: %s, want %s", c.owed, got, c.want)
		}
	}
}
