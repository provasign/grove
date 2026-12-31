package native

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func moduleTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func pom(artifact, parent, rest string) string {
	if parent != "" {
		parent = "<parent><artifactId>" + parent + "</artifactId></parent>"
	}
	return "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>\n<project xmlns=\"http://maven.apache.org/POM/4.0.0\">" + parent + "<artifactId>" + artifact + "</artifactId>" + rest + "</project>"
}

func on(deps ...string) string {
	out := "<dependencies>"
	for _, d := range deps {
		name, more, _ := strings.Cut(d, " ")
		out += "<dependency><artifactId>" + name + "</artifactId>" + more + "</dependency>"
	}
	return out + "</dependencies>"
}

func TestJavaModulesSee(t *testing.T) {
	for _, c := range []struct {
		name  string
		files map[string]string
		roots []string
		want  map[string]string
	}{
		{"maven", map[string]string{
			"pom.xml": pom("top", "", "<modules><module>a</module><module>b</module><module>c</module><module>all</module></modules>"+on("common")+
				"<dependencyManagement>"+on("c")+"</dependencyManagement>"),
			"common/pom.xml": pom("common", "", ""),
			"a/pom.xml":      pom("a", "top", ""),
			"b/pom.xml":      pom("b", "top", on("a <scope>test</scope>")),
			"c/pom.xml":      pom("c", "top", on("all", "b <type>test-jar</type><scope>test</scope>")),
			"all/pom.xml":    pom("all", "top", on("b")), // no Java of its own
			"d/pom.xml":      pom("d", "", on("b", "library")),
		}, []string{"a/src/main/java", "a/src/test/java", "b/src/main/java", "b/src/test/java", "c/src/main/java", "c/src/test/java", "common/src/main/java", "d/src/main/java"},
			map[string]string{
				"a/src/main/java": "a/src/main/java common/src/main/java",
				"b/src/main/java": "b/src/main/java common/src/main/java",
				"b/src/test/java": "b/src/test/java b/src/main/java a/src/main/java common/src/main/java",
				"c/src/main/java": "c/src/main/java common/src/main/java b/src/main/java",
				"c/src/test/java": "c/src/test/java c/src/main/java b/src/test/java b/src/main/java common/src/main/java",
				"d/src/main/java": "d/src/main/java b/src/main/java common/src/main/java",
			}},
		{"one artifact in two builds", map[string]string{
			"pom.xml":               pom("top", "", ""),
			"guava/pom.xml":         pom("guava", "top", ""),
			"tests/pom.xml":         pom("tests", "top", on("guava")),
			"android/pom.xml":       pom("top", "", ""),
			"android/guava/pom.xml": pom("guava", "top", ""),
			"android/tests/pom.xml": pom("tests", "top", on("guava")),
		}, []string{"android/guava/src", "android/tests/test", "guava/src", "tests/test"},
			map[string]string{
				"tests/test":         "tests/test guava/src",
				"android/tests/test": "android/tests/test android/guava/src",
			}},
		{"gradle", map[string]string{
			"build.gradle":                   "allprojects { }\n",
			"libs/core/build.gradle":         "dependencies { }\n",
			"server/build.gradle":            "dependencies {\n  // api project(':old')\n  api project(':libs:core')\n  testImplementation(project(\":test:fixtures\"))\n}\n",
			"test/fixtures/build.gradle.kts": "dependencies {\n  \"api\"(project(\":libs:core\"))\n}\n",
			"old/build.gradle":               "dependencies { }\n",
			"plug-in/build.gradle.kts":       "dependencies {\n  implementation(projects.server)\n  testImplementation(project(path = \":server\", configuration = \"testArtifacts\"))\n}\n",
			"xpack/core/build.gradle":        "dependencies { }\n",
			"xpack/ml/build.gradle":          "dependencies {\n  compileOnly project(path: xpackModule('core'))\n}\n",
		}, []string{"libs/core/src/main/java", "old/src/main/java", "plug-in/src/main/java", "plug-in/src/test/java", "server/src/main/java", "server/src/test/java", "test/fixtures/src/main/java", "xpack/core/src/main/java", "xpack/ml/src/main/java"},
			map[string]string{
				"server/src/main/java":   "server/src/main/java libs/core/src/main/java",
				"server/src/test/java":   "server/src/test/java server/src/main/java libs/core/src/main/java test/fixtures/src/main/java",
				"plug-in/src/main/java":  "plug-in/src/main/java server/src/main/java libs/core/src/main/java",
				"plug-in/src/test/java":  "plug-in/src/test/java plug-in/src/main/java server/src/main/java server/src/test/java libs/core/src/main/java",
				"xpack/ml/src/main/java": "xpack/ml/src/main/java xpack/core/src/main/java",
			}},
	} {
		m := newJavaModules(moduleTree(t, c.files), c.roots)
		for root, want := range c.want {
			s := m.sees(root)
			if got := strings.Join(s, " "); got != want {
				t.Errorf("%s: %s sees\n %s\nwant\n %s", c.name, root, got, want)
			}
		}
	}
	if s := newJavaModules(t.TempDir(), []string{"x/src", "y/src"}).sees("x/src"); !reflect.DeepEqual(s, []string{"x/src"}) {
		t.Errorf("no build file: %+v", s)
	}
}

// Without a build file a root that is compiled apart still reads what the
// repository has.
func TestJavaBatchesWithoutBuildFiles(t *testing.T) {
	files := map[string]string{
		"a/p/X.java": "package p; class X {}", "b/p/X.java": "package p; class X {}",
		"base/q/Base.java": "package q; class Base {}",
	}
	var names []string
	for f := range files {
		names = append(names, f)
	}
	batches, _ := javaBatches(moduleTree(t, files), names)
	if len(batches) != 2 {
		t.Fatalf("batches: %+v", batches)
	}
	for _, b := range batches {
		all := strings.Join(append(append([]string(nil), b.roots...), b.with...), " ")
		if !strings.Contains(all, "base") {
			t.Errorf("batch of %v is without base: %v", b.roots, b.with)
		}
	}
}
