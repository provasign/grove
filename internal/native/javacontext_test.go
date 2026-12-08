package native

import (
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
