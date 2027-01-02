package native

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func fakeJDK(t *testing.T, version string) string {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"javac": "#!/bin/sh\necho 'javac " + version + "'\n",
		"java":  "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// The resolver runs as a single-file source program, which needs Java 11+.
func TestProbeJDKRequiresJava11(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake JDK")
	}
	if j := probeJDK(fakeJDK(t, "1.8.0_392")); j != nil {
		t.Fatalf("Java 8 accepted: %+v", j)
	}
	home := fakeJDK(t, "17.0.2")
	j := probeJDK(home)
	if j == nil || j.home != home || j.java != filepath.Join(home, "bin", "java") {
		t.Fatalf("Java 17 rejected or wrong launcher: %+v", j)
	}
	if probeJDK(t.TempDir()) != nil {
		t.Fatal("empty home accepted")
	}
}

// The version comes from the JDK's own file, so a javac that cannot start in
// time does not turn Java off.
func TestProbeJDKReadsItsReleaseFile(t *testing.T) {
	for version, want := range map[string]bool{"17.0.2": true, "1.8.0_392": false} {
		home, exe := t.TempDir(), ""
		if runtime.GOOS == "windows" {
			exe = ".exe"
		}
		source(t, home, map[string]string{"bin/java" + exe: "", "bin/javac" + exe: "", "release": "IMPLEMENTOR=\"x\"\nJAVA_VERSION=\"" + version + "\"\n"})
		if got := probeJDK(home) != nil; got != want {
			t.Errorf("%s: found %v", version, got)
		}
	}
}

// Source roots that redefine the same classes (guava's guava/ and
// android/guava/) land in separate batches; package-info.java files shared by
// every root do not count as conflicts.
func TestJavaBatchesSeparateDuplicateClassRoots(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := []string{
		"guava/src/com/x/A.java", "android/guava/src/com/x/A.java",
		"guava/src/com/x/package-info.java", "testlib/src/com/x/package-info.java",
		"testlib/src/com/x/T.java",
	}
	for _, f := range files {
		body := "package com.x;\n"
		if filepath.Base(f) != "package-info.java" {
			body += "class " + strings.TrimSuffix(filepath.Base(f), ".java") + " {}\n"
		}
		write(f, body)
	}
	batches, _ := javaBatches(root, files)
	if len(batches) != 2 {
		t.Fatalf("want 2 batches, got %d: %+v", len(batches), batches)
	}
	batchOf := map[string]int{}
	for i, b := range batches {
		for _, f := range b.files {
			batchOf[f] = i
		}
	}
	if batchOf["guava/src/com/x/A.java"] == batchOf["android/guava/src/com/x/A.java"] {
		t.Errorf("duplicate classes share a batch: %+v", batches)
	}
	if n := len(batches[0].files) + len(batches[1].files); n != len(files) {
		t.Errorf("files attributed %d times, want %d", n, len(files))
	}
}

// The resolved classpath is reused while build files are unchanged (no Maven
// start per incremental index); editing a pom.xml changes the key.
func TestJavacClasspathCacheFollowsBuildFiles(t *testing.T) {
	root := t.TempDir()
	pom := filepath.Join(root, "pom.xml")
	if err := os.WriteFile(pom, []byte("<project/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	jar := filepath.Join(root, "lib.jar")
	if err := os.WriteFile(jar, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	j := &jdk{home: "/jdk"}
	key := buildFilesKey(root, j.home)
	if key == "" {
		t.Fatal("no key for a Maven project")
	}
	cache := filepath.Join(root, ".grove", "java-classpath.json")
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"Key": key, "Classpath": jar, "Format": 11})
	if err := os.WriteFile(cache, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if cp, _ := javacClasspathCached(context.Background(), j, root, t.TempDir()); cp != jar {
		t.Fatalf("cache hit returned %q, want %q", cp, jar)
	}
	// A module's jar that was not on disk when the merged list was made
	// joins it once it is, and the cache is rewritten.
	late := filepath.Join(root, "late.jar")
	b, _ = json.Marshal(map[string]any{"Key": key, "Classpath": jar, "Format": 11,
		"Contexts": []map[string]any{{"dir": "m", "scope": "main", "classpath": []string{jar, late}}}})
	if err := os.WriteFile(cache, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if cp, _ := javacClasspathCached(context.Background(), j, root, t.TempDir()); cp != jar {
		t.Fatalf("a missing jar was added: %q", cp)
	}
	if err := os.WriteFile(late, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := jar + string(os.PathListSeparator) + late
	if cp, _ := javacClasspathCached(context.Background(), j, root, t.TempDir()); cp != want {
		t.Fatalf("after the jar arrived: %q, want %q", cp, want)
	}
	if b, _ := os.ReadFile(cache); !strings.Contains(string(b), "late.jar\",") {
		t.Errorf("the cache was not rewritten: %s", b)
	}
	if err := os.WriteFile(pom, []byte("<project><dependencies/></project>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if buildFilesKey(root, j.home) == key {
		t.Fatal("editing pom.xml did not change the classpath key")
	}
	if buildFilesKey(t.TempDir(), j.home) != "" {
		t.Fatal("a project without build files must not get a key")
	}
}

// A Maven project with no dependencies: mvn succeeds and writes an empty
// classpath. That is a resolved classpath with nothing on it, not a
// failure; a failing mvn with no output still is one.
func TestMavenWithNoDependenciesIsResolved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in for mvn")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "pom.xml"), []byte("<project/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	mvn := func(exit string) {
		script := "#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in -Dmdep.outputFile=*) : > \"${a#-Dmdep.outputFile=}\";; esac; done\nexit " + exit + "\n"
		if err := os.WriteFile(filepath.Join(bin, "mvn"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	j := &jdk{home: fakeJDK(t, "21")}

	mvn("0")
	if cp, note := javacClasspath(context.Background(), j, root, t.TempDir()); cp != "" || note != "" {
		t.Fatalf("no dependencies: classpath %q, note %q; want both empty", cp, note)
	}
	mvn("1")
	if _, note := javacClasspath(context.Background(), j, root, t.TempDir()); !strings.Contains(note, "not resolvable") {
		t.Fatalf("failing mvn: note %q", note)
	}
}

// After a failed build, a module Maven skipped is recorded as failed (to be
// collected, or named), matched by its <name> in the Reactor Summary; a
// module only an inactive profile declares is not.
func TestMavenSkippedModules(t *testing.T) {
	root := t.TempDir()
	for dir, pom := range map[string]string{
		"api":     "<project><artifactId>jjwt-api</artifactId><name>JJWT :: API</name></project>",
		"impl":    "<project><parent><artifactId>root</artifactId><name>Root</name></parent><artifactId>jjwt-impl</artifactId><name>JJWT :: Impl</name></project>",
		"ext":     "<project><artifactId>jjwt-ext</artifactId><name>${project.artifactId}</name></project>",
		"profile": "<project><artifactId>jjwt-bench</artifactId><name>JJWT :: Bench</name></project>",
	} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "pom.xml"), []byte(pom), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	modules := map[string]string{"jjwt-api": "api", "jjwt-impl": "impl", "jjwt-ext": "ext", "jjwt-bench": "profile"}
	log := `[INFO] Reactor Summary for JJWT 0.12.6:
[INFO]
[INFO] JJWT :: API ........................................ FAILURE [  1.2 s]
[INFO] JJWT :: Impl ....................................... SKIPPED
[INFO] jjwt-ext ........................................... SKIPPED
`
	contexts := []JavaClasspathContext{{Dir: "api", Scope: "all", Failed: "could not resolve"}}
	var got []string
	for _, c := range withSkippedModules(root, log, contexts, modules) {
		got = append(got, c.Dir+" "+c.Failed)
	}
	want := []string{"api could not resolve", "ext skipped: Maven stopped after an earlier module failed",
		"impl skipped: Maven stopped after an earlier module failed"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if n := len(withSkippedModules(root, "[INFO] BUILD FAILURE\n", contexts, modules)); n != 1 {
		t.Errorf("no summary: %d contexts, want the 1 given", n)
	}
}

// javac's error count is added to the classpath record of the pass.
func TestRecordJavacErrors(t *testing.T) {
	root := t.TempDir()
	writeJavaClasspathUsed(root, "/a.jar", "", "", nil)
	recordJavacErrors(root, 3000, 70000)
	b, err := os.ReadFile(filepath.Join(root, ".grove", JavaClasspathUsedFile))
	if err != nil {
		t.Fatal(err)
	}
	var rec JavaClasspathUsed
	if json.Unmarshal(b, &rec) != nil || rec.AttributedFiles != 3000 || rec.CompileErrors != 70000 || len(rec.Classpath) != 1 {
		t.Errorf("record: %+v", rec)
	}
}

// Each Gradle project's output file is read in project-path order, whole,
// whatever order the projects ran in.
func TestReadGradleOut(t *testing.T) {
	out := filepath.Join(t.TempDir(), "gradle-cp.txt")
	if _, err := readGradleOut(out); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no files: %v", err)
	}
	for name, text := range map[string]string{"~b": "#grove-context\t/r/b\tcompileClasspath\n/b.jar", "~": "#grove-context\t/r\tcompileClasspath\n/root.jar\n", "~a": "#grove-context\t/r/a\tcompileClasspath\n/a.jar\n"} {
		if err := os.WriteFile(out+name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := readGradleOut(out)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range parseGradleClasspath(string(b), "/r") {
		got = append(got, c.Dir+"="+strings.Join(c.Classpath, ","))
	}
	if strings.Join(got, " ") != "=/root.jar a=/a.jar b=/b.jar" {
		t.Errorf("contexts: %v", got)
	}
	removeGradleOut(out)
	if len(gradleOutFiles(out)) != 0 {
		t.Error("files left after remove")
	}
}

// A Maven repository that accepts connections and never answers must not
// hold the index: online runs carry a limit on a silent request, unless the
// project or the user set one.
func TestMavenArgsLimitASilentRepository(t *testing.T) {
	t.Setenv("MAVEN_ARGS", "")
	t.Setenv("MAVEN_OPTS", "")
	root := t.TempDir()
	const limit = "-Daether.connector.requestTimeout=30000"
	if got := strings.Join(mavenArgs(withBuildOptions(context.Background(), root), root, false, "-B", "x"), " "); got != limit+" -B x" {
		t.Fatalf("online: %q", got)
	}
	if got := strings.Join(mavenArgs(withBuildOptions(context.Background(), root), root, true, "-B", "x"), " "); got != "-o -B x" {
		t.Fatalf("offline: %q", got)
	}
	t.Setenv("MAVEN_OPTS", "-Daether.connector.requestTimeout=5000")
	if got := strings.Join(mavenArgs(withBuildOptions(context.Background(), root), root, false, "x"), " "); got != "x" {
		t.Fatalf("limit set by the user: %q", got)
	}
	t.Setenv("MAVEN_OPTS", "")
	if err := os.MkdirAll(filepath.Join(root, ".mvn"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".mvn", "maven.config"), []byte("-Daether.connector.requestTimeout=5000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(mavenArgs(withBuildOptions(context.Background(), root), root, false, "x"), " "); got != "x" {
		t.Fatalf("limit set by the project: %q", got)
	}
}

// A run that could not get the dependency plugin is not repeated with the
// classpath sent to a file: it would wait and fail the same way.
func TestMavenWithoutThePluginRunsOncePerMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in for mvn")
	}
	root, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "pom.xml"), []byte("<project/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(bin, "runs")
	script := "#!/bin/sh\necho \"$1\" >> '" + runs + "'\necho \"[ERROR] No plugin found for prefix 'dependency' in the current project\"\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "mvn"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MAVEN_ARGS", "")
	t.Setenv("MAVEN_OPTS", "")
	if _, note := javacClasspath(context.Background(), &jdk{home: fakeJDK(t, "21")}, root, t.TempDir()); !strings.Contains(note, "not resolvable") {
		t.Fatalf("note %q", note)
	}
	b, _ := os.ReadFile(runs)
	if got := string(b); got != "-o\n-Daether.connector.requestTimeout=30000\n" {
		t.Fatalf("mvn ran with first arguments:\n%s", got)
	}
}
