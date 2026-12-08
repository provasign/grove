package native

import (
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
