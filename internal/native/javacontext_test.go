package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each Maven module's classpath is read from the log under the header that
// names it; a module whose dependencies failed is listed with the reason.
func TestParseMavenClasspathLog(t *testing.T) {
	sep := string(os.PathListSeparator)
	log := strings.Join([]string{
		"[INFO] --- dependency:3.1.1:build-classpath (default-cli) @ parent ---",
		"[INFO] Dependencies classpath:",
		"",
		"[INFO] --- dependency:3.1.1:build-classpath (default-cli) @ core ---",
		"[INFO] Dependencies classpath:",
		"/m2/a/1.0/a-1.0.jar" + sep + "/m2/b/2.0/b-2.0.jar",
		"[INFO] --- maven-dependency-plugin:3.7.0:build-classpath (default-cli) @ web ---",
		"[INFO] Dependencies classpath:",
		"/m2/a/1.1/a-1.1.jar",
		"[ERROR] Failed to execute goal on project gwt: Could not resolve dependencies for project x:gwt:jar:1",
	}, "\n")
	ctxs, printed := parseMavenClasspathLog(log, map[string]string{"parent": "", "core": "core", "web": "apps/web"})
	if !printed {
		t.Fatal("printed = false")
	}
	if len(ctxs) != 4 {
		t.Fatalf("contexts = %+v", ctxs)
	}
	if ctxs[1].Dir != "core" || len(ctxs[1].Classpath) != 2 || ctxs[2].Dir != "apps/web" || ctxs[2].Classpath[0] != "/m2/a/1.1/a-1.1.jar" {
		t.Errorf("module contexts = %+v", ctxs)
	}
	if ctxs[3].Dir != "gwt" || !strings.Contains(ctxs[3].Failed, "Could not resolve") {
		t.Errorf("failed module = %+v", ctxs[3])
	}
}

// An optional dependency is listed with " (optional)" after its file; it
// is on the module's production classpath like any compile dependency.
func TestParseMavenScopesOptional(t *testing.T) {
	log := strings.Join([]string{
		"[INFO] --- dependency:3.6.0:build-classpath (default-cli) @ lib ---",
		"[INFO] Dependencies classpath:",
		"/m2/xz-1.9.jar" + string(os.PathListSeparator) + "/m2/osgi-6.jar" + string(os.PathListSeparator) + "/m2/junit-4.jar",
		"[INFO] --- dependency:3.6.0:list (default-cli) @ lib ---",
		"[INFO] The following files have been resolved:",
		"[INFO]    org.tukaani:xz:jar:1.9:compile:/m2/xz-1.9.jar (optional) -- module org.tukaani.xz",
		"[INFO]    org.osgi:org.osgi.core:jar:6.0.0:provided:/m2/osgi-6.jar -- module org.osgi.core (auto)",
		"[INFO]    junit:junit:jar:4.13.2:test:/m2/junit-4.jar (optional)",
		"[INFO] ------------------------------------------------------------------------",
	}, "\n")
	ctxs, _ := parseMavenClasspathLog(log, map[string]string{"lib": ""})
	if len(ctxs) != 2 || ctxs[0].Scope != "main" {
		t.Fatalf("contexts = %+v", ctxs)
	}
	if got := strings.Join(ctxs[0].Classpath, ","); got != "/m2/xz-1.9.jar,/m2/osgi-6.jar" {
		t.Errorf("main classpath = %s", got)
	}
}

// A module that depends on a sibling nobody installed does not resolve;
// dependency:collect lists its dependencies from POMs alone. Each becomes
// the file the local repository keeps for it; the sibling is its output
// directory when built, and nothing otherwise (its sources are compiled).
func TestParseMavenCollectLog(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "target", "classes"), 0o755); err != nil {
		t.Fatal(err)
	}
	log := strings.Join([]string{
		"[INFO] ---------------------------< mini.mm:parent >---------------------------",
		"[INFO] --- dependency:3.7.0:collect (default-cli) @ parent ---",
		"[INFO] The following files have been resolved:",
		"[INFO]    none",
		"[INFO] -----------------------------< mini.mm:a >------------------------------",
		"[INFO] -----------------------------< mini.mm:b >------------------------------",
		"[INFO] -----------------------------< mini.mm:c >------------------------------",
		"[INFO] --- dependency:3.7.0:collect (default-cli) @ b ---",
		"[INFO] The following files have been resolved:",
		"[INFO]    mini.mm:a:jar:1.0:compile",
		"[INFO]    mini.mm:c:jar:1.0:compile",
		"[INFO]    org.apache.commons:commons-text:jar:1.12.0:compile -- module org.apache.commons.text",
		"[INFO]    org.x:native:jar:linux:2.0:runtime",
		"[INFO]    org.x:bom:pom:1.0:compile",
		"[INFO]    org.x:fixtures:test-jar:tests:3.0:test (optional)",
		"[INFO]    other:a:jar:9:test",
		"[INFO] ------------------------------------------------------------------------",
		"[ERROR] Failed to execute goal on project c: Could not resolve dependencies",
		// The goal's header printed, then the plugin failed: d collected nothing.
		"[INFO] -----------------------------< mini.mm:d >------------------------------",
		"[INFO] --- dependency:3.11.0:collect (default-cli) @ d ---",
		"[WARNING] The POM for mini.mm:a:jar:sources:1.0 is missing, no dependency information available",
		"[ERROR] Failed to execute goal org.apache.maven.plugins:maven-dependency-plugin:3.11.0:collect (default-cli) on project d: Execution default-cli failed",
	}, "\n")
	got := parseMavenCollectLog(log, root, map[string]string{"parent": "", "a": "a", "b": "b", "c": "c", "d": "d"}, "/m2")
	if _, ok := got["d"]; ok {
		t.Errorf("d's goal failed: %+v", got["d"])
	}
	if _, ok := got["c"]; ok {
		t.Errorf("c's goal did not run: %+v", got["c"])
	}
	if p, ok := got[""]; !ok || len(p.entries) != 0 {
		t.Errorf("the parent collected nothing: %+v %v", p, ok)
	}
	b := got["b"]
	want := []string{
		filepath.Join(root, "a", "target", "classes"), // built sibling; c is not built
		filepath.FromSlash("/m2/org/apache/commons/commons-text/1.12.0/commons-text-1.12.0.jar"),
		filepath.FromSlash("/m2/org/x/native/2.0/native-2.0-linux.jar"),
		filepath.FromSlash("/m2/org/x/fixtures/3.0/fixtures-3.0-tests.jar"),
		filepath.FromSlash("/m2/other/a/9/a-9.jar"), // same artifactId as a module, another group
	}
	if strings.Join(b.entries, ",") != strings.Join(want, ",") {
		t.Errorf("b entries:\n got %v\nwant %v", b.entries, want)
	}
	ctxs := splitMavenScopes([]JavaClasspathContext{{Dir: "b", Scope: "all", Classpath: b.entries}}, map[string]map[string]string{"b": b.scopes})
	if len(ctxs) != 2 || strings.Join(ctxs[0].Classpath, ",") != strings.Join(want[:2], ",") || len(ctxs[1].Classpath) != 5 {
		t.Errorf("main has compile scope only, test everything: %+v", ctxs)
	}
}

func TestMavenLocalRepository(t *testing.T) {
	sep := string(filepath.Separator)
	file := filepath.FromSlash("/home/u/repo/org/apache/commons/commons-text/1.12.0/commons-text-1.12.0.jar")
	log := "[INFO]    org.apache.commons:commons-text:jar:1.12.0:compile:" + file + " -- module org.apache.commons.text\n"
	if got := mavenLocalRepository(context.Background(), t.TempDir(), log); got != filepath.FromSlash("/home/u/repo") {
		t.Errorf("from a listed file: %s (sep %s)", got, sep)
	}
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, ".mvn"), 0o755)
	_ = os.WriteFile(filepath.Join(root, ".mvn", "maven.config"), []byte("-T1C -Dmaven.repo.local=.repo\n"), 0o644)
	if got := mavenLocalRepository(context.Background(), root, ""); got != filepath.Join(root, ".repo") {
		t.Errorf("from .mvn/maven.config: %s", got)
	}
}

func TestMavenModuleDirs(t *testing.T) {
	root := t.TempDir()
	for rel, pom := range map[string]string{
		"pom.xml":              "<project><artifactId>parent</artifactId><modules><module>core</module><module>apps/web</module></modules></project>",
		"android/pom.xml":      "<project><artifactId>parent</artifactId><modules><module>core</module></modules></project>",
		"android/core/pom.xml": "<project><artifactId>core</artifactId></project>",
		"core/pom.xml":         "<project><parent><artifactId>parent</artifactId></parent><artifactId>core</artifactId></project>",
		"apps/web/pom.xml":     "<project><parent>\n<artifactId>parent</artifactId>\n</parent>\n<artifactId> web </artifactId></project>",
	} {
		p := filepath.Join(root, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(pom), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := mavenModuleDirs(root)
	if got["parent"] != "" || got["core"] != "core" || got["web"] != "apps/web" || len(got) != 3 {
		t.Errorf("modules = %v", got)
	}
}

// Gradle's main and test compile classpaths are kept apart per project;
// runtime configurations are not contexts; a failed one carries its reason.
func TestParseGradleClasspath(t *testing.T) {
	root := "/r"
	raw := strings.Join([]string{
		"#grove-context\t/r\tcompileClasspath",
		"/g/a-1.0.jar",
		"#grove-context\t/r\truntimeClasspath",
		"/g/runtime-only.jar",
		"#grove-context\t/r/lib\ttestCompileClasspath",
		"/g/a-2.0.jar",
		"/g/junit.jar",
		"#grove-failed\t/r/lib\tcompileClasspath\tCould not resolve x",
	}, "\n")
	ctxs := parseGradleClasspath(raw, root)
	if len(ctxs) != 3 {
		t.Fatalf("contexts = %+v", ctxs)
	}
	if ctxs[0].Dir != "" || ctxs[0].Scope != "main" || len(ctxs[0].Classpath) != 1 {
		t.Errorf("root main = %+v", ctxs[0])
	}
	if ctxs[1].Dir != "lib" || ctxs[1].Scope != "test" || len(ctxs[1].Classpath) != 2 {
		t.Errorf("lib test = %+v", ctxs[1])
	}
	if ctxs[2].Scope != "main" || ctxs[2].Failed != "Could not resolve x" {
		t.Errorf("lib main failed = %+v", ctxs[2])
	}
	if strings.TrimSpace(stripGradleMarkers(raw)) == "" {
		t.Error("stripGradleMarkers dropped classpath entries")
	}
}

func TestParseGradleEdgesAndArtifacts(t *testing.T) {
	root := "/r"
	raw := strings.Join([]string{
		"#grove-context\t/r/app\ttestCompileClasspath",
		"/c/guava.jar",
		"#grove-artifact\t/r/app\ttestCompileClasspath\tm:g:guava:1\t/c/guava.jar",
		"#grove-edge\t/r/app\ttestCompileClasspath\tp:/r/app\tp:/r/core",
		"#grove-context\t/r/app\ttestRuntimeClasspath",
		"#grove-artifact\t/r/app\ttestRuntimeClasspath\tm:h:h2:2\t/c/h2.jar",
		"#grove-artifact\t/r/app\ttestRuntimeClasspath\tp::core\t/r/core/build/libs/core.jar",
		"#grove-edge\t/r/app\ttestRuntimeClasspath\tp:/r/core\tm:g:guava:1",
		"#grove-edge-failed\t/r/app\ttestRuntimeClasspath\tp:/r/app\tx:y:2",
		"/c/h2.jar", // a runtime classpath's files are not javac's
		"#grove-context\t/r\tcompileClasspath",
		"#grove-edge\t/r\tcompileClasspath\tp:/r\tm:g:guava:1",
	}, "\n")
	ctxs := parseGradleClasspath(raw, root)
	if len(ctxs) != 2 {
		t.Fatalf("contexts: %+v", ctxs)
	}
	app := ctxs[0]
	if app.Dir != "app" || app.Scope != "test" || len(app.Classpath) != 1 {
		t.Fatalf("app test context: %+v", app)
	}
	want := []JavaDependencyEdge{
		{Config: "testCompileClasspath", From: "p:app", To: "p:core"},
		{Config: "testRuntimeClasspath", From: "p:core", To: "m:g:guava:1"},
		{Config: "testRuntimeClasspath", From: "p:app", Failed: "x:y:2"},
	}
	if fmt.Sprint(app.Edges) != fmt.Sprint(want) {
		t.Errorf("edges:\n got  %+v\n want %+v", app.Edges, want)
	}
	if len(app.Artifacts) != 2 || app.Artifacts[1].Node != "m:h:h2:2" {
		t.Errorf("module artifacts only, runtime ones included: %+v", app.Artifacts)
	}
	if r := ctxs[1]; r.Dir != "" || len(r.Edges) != 1 || r.Edges[0].From != "p:" {
		t.Errorf("the root project is p: with an empty dir: %+v", r)
	}
}

// A source set other than main and test (jmh, integrationTest) is built
// against its own classpaths. They join the project's test context: code
// the project does not ship. Its runtime classpath's edges and artifacts
// are kept there too; its files are not a context's.
func TestParseGradleOtherSourceSets(t *testing.T) {
	root := "/r"
	raw := strings.Join([]string{
		"#grove-context\t/r\ttestCompileClasspath",
		"/c/junit.jar",
		"#grove-context\t/r\tcompileClasspath",
		"/c/guava.jar",
		"#grove-context\t/r\tjmhCompileClasspath",
		"/c/jmh-core.jar",
		"#grove-artifact\t/r\tjmhCompileClasspath\tm:org.openjdk.jmh:jmh-core:1.37\t/c/jmh-core.jar",
		"#grove-edge\t/r\tjmhCompileClasspath\tp:/r\tm:org.openjdk.jmh:jmh-core:1.37",
		"#grove-context\t/r\tjmhRuntimeClasspath",
		"/c/jopt.jar",
		"#grove-edge\t/r\tjmhRuntimeClasspath\tm:org.openjdk.jmh:jmh-core:1.37\tm:net.sf.jopt-simple:jopt-simple:5.0.4",
		"#grove-context\t/r/tool\tintegrationTestCompileClasspath",
		"/c/rest.jar",
		"#grove-failed\t/r/tool\tintegrationTestRuntimeClasspath\tCould not resolve y",
	}, "\n")
	ctxs := parseGradleClasspath(raw, root)
	if len(ctxs) != 3 {
		t.Fatalf("contexts = %+v", ctxs)
	}
	test := ctxs[0]
	if test.Scope != "test" || fmt.Sprint(test.Classpath) != "[/c/junit.jar /c/jmh-core.jar]" {
		t.Errorf("root test context = %+v", test)
	}
	if len(test.Edges) != 2 || test.Edges[1].Config != "jmhRuntimeClasspath" || len(test.Artifacts) != 1 {
		t.Errorf("jmh edges and artifacts = %+v %+v", test.Edges, test.Artifacts)
	}
	if main := ctxs[1]; main.Scope != "main" || len(main.Classpath) != 1 || len(main.Edges) != 0 {
		t.Errorf("root main context = %+v", main)
	}
	if tool := ctxs[2]; tool.Dir != "tool" || tool.Scope != "test" || len(tool.Classpath) != 1 {
		t.Errorf("a project with only another source set = %+v", tool)
	}
	for conf, want := range map[string]string{"compileClasspath": "main", "runtimeClasspath": "main", "testRuntimeClasspath": "test",
		"jmhRuntimeClasspath": "test", "annotationProcessor": "", "kotlinCompilerClasspath": ""} {
		if got := gradleEdgeScope(conf); got != want {
			t.Errorf("gradleEdgeScope(%s) = %q, want %q", conf, got, want)
		}
	}
}
