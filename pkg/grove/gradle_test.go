package grove

import (
	"context"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/native"
)

// Milestone fixture: a real Gradle build. A test-only library keeps its
// dependency on test sites; production sites gain nothing from the test
// classpath; a project whose configuration fails to resolve is reported as
// such, not guessed.
func TestGradleContextsRealBuild(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	gradle := findGradle(t)
	noMaven(t)
	onPath(t, gradle)
	repo := t.TempDir()
	mavenArtifact(t, repo, "example.lib", "codec", "1.0", map[string]string{
		"example/lib/Codec.java": "package example.lib;\n\npublic class Codec {\n  public static int parse(String s) { return 1; }\n  public static int parse(int n) { return n; }\n}\n",
	})
	mavenArtifact(t, repo, "example.test", "testlib", "1.0", map[string]string{
		"example/test/Assert.java": "package example.test;\n\npublic class Assert {\n  public static void check(boolean b) {}\n}\n",
	})
	root, _ := filepath.EvalSymlinks(t.TempDir())
	repoURL := fileURL(repo)
	build := func(deps string) string {
		return "plugins { id 'java' }\nrepositories { maven { url = uri('" + repoURL + "') } }\ndependencies {\n" + deps + "}\n"
	}
	writeTree(t, root, map[string]string{
		"settings.gradle":                     "rootProject.name = 'fixture'\ninclude 'app', 'broken'\n",
		"app/build.gradle":                    build("  implementation 'example.lib:codec:1.0'\n  testImplementation 'example.test:testlib:1.0'\n"),
		"broken/build.gradle":                 build("  implementation 'example.lib:missing:9.9'\n"),
		"app/src/main/java/app/Main.java":     "package app;\n\nimport example.lib.Codec;\n\npublic class Main {\n  public int run() { return Codec.parse(\"x\") + Codec.parse(2); }\n}\n",
		"app/src/test/java/app/MainTest.java": "package app;\n\nimport example.lib.Codec;\nimport example.test.Assert;\n\npublic class MainTest {\n  public void t() { Assert.check(Codec.parse(\"y\") == 1); }\n}\n",
		"broken/src/main/java/b/B.java":       "package b;\n\npublic class B {\n  public int f() { return 1; }\n}\n",
	})
	indexRepo(t, root)

	_, used, _ := JavaClasspath(root)
	var contexts []string
	for _, c := range used.Contexts {
		contexts = append(contexts, c.Dir+"/"+c.Scope+" failed="+c.Failed)
	}
	if len(used.Contexts) == 0 {
		t.Fatalf("no Gradle contexts recorded: %+v", used)
	}
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	refs, err := r.AllExternalRefs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, x := range refs {
		seen[x.File+" "+x.Key] = true
	}
	for _, want := range []string{
		"app/src/main/java/app/Main.java jvm:example.lib#Codec.parse",
		"app/src/test/java/app/MainTest.java jvm:example.test#Assert.check",
		"app/src/test/java/app/MainTest.java jvm:example.lib#Codec.parse",
	} {
		if !seen[want] {
			t.Errorf("missing reference %s; have %v", want, seen)
		}
	}
	for _, c := range []struct {
		file, key, name, version, evidence string
	}{
		{"app/src/main/java/app/Main.java", "jvm:example.lib#Codec.parse", "example.lib:codec", "1.0", EvidenceLocked},
		{"app/src/test/java/app/MainTest.java", "jvm:example.lib#Codec.parse", "example.lib:codec", "1.0", EvidenceLocked},
		{"app/src/test/java/app/MainTest.java", "jvm:example.test#Assert.check", "example.test:testlib", "1.0", EvidenceLocked},
		// Production code naming a test-only type: not on its classpath.
		{"app/src/main/java/app/Other.java", "jvm:example.test#Assert.check", "example.test:testlib", "", EvidenceUnknown},
	} {
		d, ok := DependencyOf(root, nil, c.file, c.key)
		if !ok || d.Version != c.version || d.Evidence != c.evidence || (c.name != "" && d.Name != c.name) {
			t.Errorf("%s %s = %+v %v, want %s %s (%s); contexts %v", c.file, c.key, d, ok, c.name, c.version, c.evidence, contexts)
		}
	}
	d, ok := DependencyOf(root, nil, "broken/src/main/java/b/B.java", "jvm:example.lib#Codec")
	if !ok || d.Evidence != EvidenceUnknown || !strings.Contains(d.Note, "did not resolve") {
		t.Errorf("failed configuration = %+v %v; contexts %v", d, ok, contexts)
	}
}

// A Kotlin build with no Java source runs no Java pass; its classpath is
// still recorded, so Kotlin references get the build's versions.
func TestKotlinOnlyBuildRecordsClasspath(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	gradle := findGradle(t)
	noMaven(t)
	onPath(t, gradle)
	repo := t.TempDir()
	mavenArtifact(t, repo, "example.lib", "codec", "2.1", map[string]string{
		"example/lib/Codec.java": "package example.lib;\n\npublic class Codec {\n  public static int parse(String s) { return 1; }\n}\n",
	})
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"settings.gradle": "rootProject.name = 'kt'\n",
		// The java plugin gives the same compile classpaths the Kotlin
		// plugin would, without a plugin download.
		"build.gradle":                "plugins { id 'java' }\nrepositories { maven { url = uri('" + fileURL(repo) + "') } }\ndependencies { implementation 'example.lib:codec:2.1' }\n",
		"src/main/kotlin/app/Main.kt": "package app\n\nimport example.lib.Codec\n\nfun run(): Int {\n    return Codec.parse(\"x\")\n}\n",
	})
	indexRepo(t, root)
	_, used, ok := JavaClasspath(root)
	if !ok || len(used.Contexts) == 0 {
		t.Fatalf("no classpath recorded for a Kotlin-only build: %+v %v", used, ok)
	}
	d, ok := DependencyOf(root, nil, "src/main/kotlin/app/Main.kt", "jvm:example.lib#Codec.parse")
	if !ok || d.Name != "example.lib:codec" || d.Version != "2.1" {
		t.Errorf("Kotlin site = %+v %v", d, ok)
	}
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	st := r.State(context.Background())
	if !slices.Contains(st.Languages, "kotlin") || slices.Contains(st.Languages, "java") {
		t.Errorf("languages = %v, want kotlin and no java", st.Languages)
	}
	if ev := RefEvidence("jvm:example.lib#Codec.parse", "src/main/kotlin/app/Main.kt"); ev != "import-scoped" {
		t.Errorf("Kotlin site evidence = %q", ev)
	}
}

func TestRefEvidence(t *testing.T) {
	for _, c := range []struct{ key, file, want string }{
		{"go:example.com/x#F", "a.go", "resolved"},
		{"jvm:a.b#C.m", "A.java", "resolved"},
		{"jvm:a.b#C.m", "A.kt", "import-scoped"},
		{"npm:x#f", "a.ts", "resolved"},
		{"py:x#f", "a.py", "import-scoped"},
		{"rs:serde#de::Deserialize", "a.rs", "import-scoped"},
		{"php:Monolog#Logger.info", "a.php", "import-scoped"},
		{"cs:Newtonsoft.Json#JsonConvert.SerializeObject", "a.cs", "import-scoped"},
	} {
		if got := RefEvidence(c.key, c.file); got != c.want {
			t.Errorf("RefEvidence(%q, %q) = %q, want %q", c.key, c.file, got, c.want)
		}
	}
}

// fileURL is a file: URL for a local directory: file:///C:/x on Windows,
// where "file://" + path made the drive letter the URL's host and the
// build script failed to evaluate.
func fileURL(dir string) string {
	return (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(dir), "/")}).String()
}
