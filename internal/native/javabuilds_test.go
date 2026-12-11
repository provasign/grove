package native

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFailedContextsNote(t *testing.T) {
	if n := failedContextsNote([]JavaClasspathContext{{Dir: "a", Scope: "main", Classpath: []string{"x.jar"}}}); n != "" {
		t.Errorf("note for resolved contexts: %q", n)
	}
	n := failedContextsNote([]JavaClasspathContext{
		{Dir: "", Scope: "test", Failed: "Could not resolve all files\nfor configuration ':testCompileClasspath'."},
		{Dir: "", Scope: "main", Failed: "Could not resolve"},
		{Dir: "svc", Scope: "main", Failed: "x"},
	})
	want := "the build tool could not resolve the classpath of svc, the root build (Could not resolve all files for configuration ':testCompileClasspath'.)"
	if n != want {
		t.Errorf("note:\n%s\nwant:\n%s", n, want)
	}
}

func TestNestedNode(t *testing.T) {
	for in, want := range map[string]string{"p:app": "p:svc/app", "p:": "p:svc", "m:g:a:1": "m:g:a:1", "p::lib": "p::lib"} {
		if got := nestedNode("svc", in); got != want {
			t.Errorf("nestedNode(%q) = %q, want %q", in, got, want)
		}
	}
}

// A pom.xml below the root that the root pom does not list as a module is
// its own build; a directory without JVM source, a module of the root and
// a test fixture are not asked.
func TestNestedBuildsChosen(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"pom.xml":                                 "<project><artifactId>root</artifactId><modules><module>core</module></modules></project>",
		"core/pom.xml":                            "<project><artifactId>core</artifactId></project>",
		"core/src/main/java/a/A.java":             "package a; class A {}",
		"service/pom.xml":                         "<project><artifactId>service</artifactId></project>",
		"service/src/main/java/b/B.java":          "package b; class B {}",
		"docs/pom.xml":                            "<project><artifactId>docs</artifactId></project>",
		"core/src/test/resources/fixture/pom.xml": "<project><artifactId>fx</artifactId></project>",
		"core/src/test/resources/fixture/C.java":  "class C {}",
	}
	for p, c := range files {
		f := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// No mvn on PATH: each build asked answers with a note naming why,
	// which says which ones were asked.
	t.Setenv("PATH", t.TempDir())
	_, note, _ := withNestedBuilds(context.Background(), &jdk{home: "/jdk"}, root, t.TempDir(), "", "", nil)
	if !strings.HasPrefix(note, "service: mvn not found") || strings.Contains(note, "docs") || strings.Contains(note, "fixture") || strings.Contains(note, "core") {
		t.Errorf("note: %q", note)
	}
}

func TestGoListUntidy(t *testing.T) {
	out := []byte(`{"ImportPath":"example.com/demo","DepsErrors":[{"Err":"missing go.sum entry for module providing package github.com/gin-gonic/gin (imported by example.com/demo); to add:\n\tgo get example.com/demo"}]}`)
	if got := goListUntidy(out); got != "missing go.sum entry for module providing package github.com/gin-gonic/gin (imported by example.com/demo)" {
		t.Errorf("untidy: %q", got)
	}
	if got := goListUntidy([]byte(`{"ImportPath":"example.com/demo","Error":{"Err":"build constraints exclude all Go files"}}`)); got != "" {
		t.Errorf("another load error read as untidy: %q", got)
	}
}

// The no-JDK record names what was looked for and what to install, and
// dependency answers read it as a classpath that is not whole.
func TestRecordNoJDK(t *testing.T) {
	root := t.TempDir()
	recordNoJDK(root)
	var rec JavaClasspathUsed
	b, err := os.ReadFile(filepath.Join(root, ".grove", JavaClasspathUsedFile))
	if err != nil || json.Unmarshal(b, &rec) != nil {
		t.Fatalf("no record: %v", err)
	}
	if len(rec.Classpath) != 0 || !strings.HasPrefix(rec.Note, "no JDK") || !strings.Contains(rec.Note, "JAVA_HOME") {
		t.Errorf("record %+v", rec)
	}
}

// Gradle's failure report names what went wrong and, under it, the causes;
// the note carries the last one, which is the reason.
func TestGradleErrorLineCause(t *testing.T) {
	stderr := "FAILURE: Build failed with an exception.\n\n* What went wrong:\nGradle could not start your build.\n> Could not create service of type X.\n   > 'other' has different root\n\n* Try:\n> Run with --stacktrace option to get the stack trace.\n"
	if got, want := gradleErrorLine(stderr, nil), "Gradle could not start your build: 'other' has different root"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	stderr = "* What went wrong:\nCould not resolve all files for configuration ':testCompileClasspath'.\n\n* Try:\n> Run with --info\n"
	if got, want := gradleErrorLine(stderr, nil), "Could not resolve all files for configuration ':testCompileClasspath'."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The Gradle project cache goes beside the init script, unless that is on
// another drive than the project.
func TestGradleProjectCacheDir(t *testing.T) {
	tmp := t.TempDir()
	if got := gradleProjectCacheDir(t.TempDir(), tmp); got != filepath.Join(tmp, "gradle-project-cache") {
		t.Errorf("same volume: %q", got)
	}
	if filepath.VolumeName(`C:\x`) != "" { // Windows
		if got := gradleProjectCacheDir(`Q:\repo`, `C:\tmp`); got != "" {
			t.Errorf("another drive: %q", got)
		}
	}
}
