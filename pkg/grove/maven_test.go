package grove

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/provasign/grove/internal/native"
)

func mavenPom(group, artifact, packaging, body string) string {
	return "<project><modelVersion>4.0.0</modelVersion><groupId>" + group + "</groupId><artifactId>" + artifact +
		"</artifactId><version>1.0</version><packaging>" + packaging + "</packaging>" + body + "</project>\n"
}

func mavenDeps(coords ...string) string {
	out := "<dependencies>"
	for i := 0; i+2 < len(coords); i += 3 {
		out += "<dependency><groupId>" + coords[i] + "</groupId><artifactId>" + coords[i+1] + "</artifactId><version>" + coords[i+2] + "</version></dependency>"
	}
	return out + "</dependencies>"
}

func refSet(t *testing.T, root string) map[string]int {
	t.Helper()
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	refs, err := r.AllExternalRefs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, x := range refs {
		out[x.File+" "+x.Key]++
	}
	return out
}

// Milestone fixtures, a real Maven reactor:
//   - modules a and b call the same library method against codec 1.0 and
//     2.0: each site reports its own module's version, whatever the order of
//     the modules in the root pom;
//   - module c has two jars holding the same class: the observed jar
//     follows the dependency order, and reversing it changes the answer;
//   - overloads share one key (a key names the overload family) and a
//     type-only use is recorded under the type.
func TestMavenReactorContexts(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	local := mavenLocalRepo(t, root)
	codec := func(v string) map[string]string {
		return map[string]string{"example/lib/Codec.java": "package example.lib;\n\npublic class Codec {\n  public static int parse(String s) { return 1; }\n  public static int parse(int n) { return n; }\n}\n"}
	}
	mavenArtifact(t, local, "example.lib", "codec", "1.0", codec("1.0"))
	mavenArtifact(t, local, "example.lib", "codec", "2.0", codec("2.0"))
	shared := map[string]string{"example/dup/Shared.java": "package example.dup;\n\npublic class Shared {\n  public static int go() { return 1; }\n}\n"}
	mavenArtifact(t, local, "example.dup", "dup-x", "1.0", shared)
	mavenArtifact(t, local, "example.dup", "dup-y", "1.0", shared)

	rootPom := func(modules ...string) string {
		m := "<modules>"
		for _, x := range modules {
			m += "<module>" + x + "</module>"
		}
		return mavenPom("example.app", "parent", "pom", m+"</modules>")
	}
	cPom := func(first, second string) string {
		return mavenPom("example.app", "c", "jar", mavenDeps("example.dup", first, "1.0", "example.dup", second, "1.0"))
	}
	writeTree(t, root, map[string]string{
		"pom.xml":                  rootPom("a", "b", "c"),
		"a/pom.xml":                mavenPom("example.app", "a", "jar", mavenDeps("example.lib", "codec", "1.0")),
		"b/pom.xml":                mavenPom("example.app", "b", "jar", mavenDeps("example.lib", "codec", "2.0")),
		"c/pom.xml":                cPom("dup-x", "dup-y"),
		"a/src/main/java/a/A.java": "package a;\n\nimport example.lib.Codec;\n\npublic class A {\n  private Codec held;\n  public int f() { return Codec.parse(\"x\") + Codec.parse(1); }\n}\n",
		"b/src/main/java/b/B.java": "package b;\n\nimport example.lib.Codec;\n\npublic class B {\n  public int f() { return Codec.parse(\"y\"); }\n}\n",
		"c/src/main/java/c/C.java": "package c;\n\nimport example.dup.Shared;\n\npublic class C {\n  public int f() { return Shared.go(); }\n}\n",
	})
	check := func(order string) {
		t.Helper()
		for _, c := range []struct{ file, key, name, version string }{
			{"a/src/main/java/a/A.java", "jvm:example.lib#Codec.parse", "example.lib:codec", "1.0"},
			{"b/src/main/java/b/B.java", "jvm:example.lib#Codec.parse", "example.lib:codec", "2.0"},
		} {
			d, ok := DependencyOf(root, nil, c.file, c.key)
			if !ok || d.Name != c.name || d.Version != c.version || d.Evidence != EvidenceLocked {
				t.Errorf("%s: %s = %+v %v, want %s %s", order, c.file, d, ok, c.name, c.version)
			}
		}
	}
	indexRepo(t, root)
	refs := refSet(t, root)
	if refs["a/src/main/java/a/A.java jvm:example.lib#Codec.parse"] != 2 {
		t.Errorf("overloads: want two sites under one key, have %v", refs)
	}
	if refs["a/src/main/java/a/A.java jvm:example.lib#Codec"] == 0 {
		t.Errorf("type-only use not recorded: %v", refs)
	}
	check("a,b,c")
	observed := func() string {
		d, ok := DependencyOf(root, nil, "c/src/main/java/c/C.java", "jvm:example.dup#Shared.go")
		if !ok {
			t.Fatalf("Shared.go not attributed")
		}
		return d.Name
	}
	if got := observed(); got != "example.dup:dup-x" {
		t.Errorf("observed jar = %s, want dup-x (first on the classpath)", got)
	}

	// Module order reversed: nothing changes. Dependency order reversed:
	// the other jar is the one javac reads.
	writeTree(t, root, map[string]string{"pom.xml": rootPom("c", "b", "a"), "c/pom.xml": cPom("dup-y", "dup-x")})
	indexRepo(t, root)
	check("c,b,a")
	if got := observed(); got != "example.dup:dup-y" {
		t.Errorf("after reversing c's dependencies, observed jar = %s, want dup-y", got)
	}
	if _, err := os.Stat(filepath.Join(local, "example", "lib", "codec", "1.0")); err != nil {
		t.Fatal(err)
	}
}

// Review acceptance tests (2026-12-07):
//   - module a builds against codec 1.0, where Codec declares parse;
//     module b against 2.0, where Codec inherits parse from BaseTwo. Each
//     call records the declaration its own module's javac selects, in
//     either reactor order;
//   - a library declared only in test scope gives production sources no
//     dependency; test sources keep it.
func TestMavenPerContextCompilation(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	local := mavenLocalRepo(t, root)
	mavenArtifact(t, local, "example.lib", "codec", "1.0", map[string]string{
		"example/lib/Codec.java": "package example.lib;\n\npublic class Codec {\n  public static int parse(String s) { return 1; }\n}\n",
	})
	mavenArtifact(t, local, "example.lib", "codec", "2.0", map[string]string{
		"example/lib/BaseTwo.java": "package example.lib;\n\npublic class BaseTwo {\n  public static int parse(String s) { return 2; }\n}\n",
		"example/lib/Codec.java":   "package example.lib;\n\npublic class Codec extends BaseTwo {\n}\n",
	})
	mavenArtifact(t, local, "example.test", "checks", "4.13.2", map[string]string{
		"example/test/Assert.java": "package example.test;\n\npublic class Assert {\n  public static void check(boolean b) {}\n}\n",
	})
	rootPom := func(modules ...string) string {
		m := "<modules>"
		for _, x := range modules {
			m += "<module>" + x + "</module>"
		}
		return mavenPom("example.app", "parent", "pom", m+"</modules>")
	}
	testDep := "<dependency><groupId>example.test</groupId><artifactId>checks</artifactId><version>4.13.2</version><scope>test</scope></dependency>"
	writeTree(t, root, map[string]string{
		"pom.xml":                       rootPom("a", "b"),
		"a/pom.xml":                     mavenPom("example.app", "a", "jar", mavenDeps("example.lib", "codec", "1.0")),
		"b/pom.xml":                     mavenPom("example.app", "b", "jar", "<dependencies><dependency><groupId>example.lib</groupId><artifactId>codec</artifactId><version>2.0</version></dependency>"+testDep+"</dependencies>"),
		"a/src/main/java/a/A.java":      "package a;\n\nimport example.lib.Codec;\n\npublic class A {\n  public int f() { return Codec.parse(\"x\"); }\n}\n",
		"b/src/main/java/b/B.java":      "package b;\n\nimport example.lib.Codec;\n\npublic class B {\n  public int f() { return Codec.parse(\"y\"); }\n}\n",
		"b/src/main/java/b/Broken.java": "package b;\n\nimport example.test.Assert;\n\npublic class Broken {\n  public void f() { Assert.check(true); }\n}\n",
		"b/src/test/java/b/BTest.java":  "package b;\n\nimport example.test.Assert;\n\npublic class BTest {\n  public void t() { Assert.check(new B().f() == 2); }\n}\n",
	})
	check := func(order string) {
		t.Helper()
		refs := refSet(t, root)
		for _, want := range []string{
			"a/src/main/java/a/A.java jvm:example.lib#Codec.parse",
			"b/src/main/java/b/B.java jvm:example.lib#BaseTwo.parse",
			"b/src/test/java/b/BTest.java jvm:example.test#Assert.check",
		} {
			if refs[want] == 0 {
				t.Errorf("%s: missing %s; have %v", order, want, refs)
			}
		}
		if refs["b/src/main/java/b/B.java jvm:example.lib#Codec.parse"] != 0 {
			t.Errorf("%s: B's call recorded against codec 1.0's declaration", order)
		}
		for _, c := range []struct{ file, key, name, version string }{
			{"a/src/main/java/a/A.java", "jvm:example.lib#Codec.parse", "example.lib:codec", "1.0"},
			{"b/src/main/java/b/B.java", "jvm:example.lib#BaseTwo.parse", "example.lib:codec", "2.0"},
			{"b/src/test/java/b/BTest.java", "jvm:example.test#Assert.check", "example.test:checks", "4.13.2"},
		} {
			d, ok := DependencyOf(root, nil, c.file, c.key)
			if !ok || d.Name != c.name || d.Version != c.version || d.Evidence != EvidenceLocked {
				t.Errorf("%s: %s = %+v %v, want %s %s", order, c.file, d, ok, c.name, c.version)
			}
		}
		// Production code naming a test-only library: no confident version.
		if refs["b/src/main/java/b/Broken.java jvm:example.test#Assert.check"] != 0 {
			if d, ok := DependencyOf(root, nil, "b/src/main/java/b/Broken.java", "jvm:example.test#Assert.check"); ok && d.Evidence != EvidenceUnknown {
				t.Errorf("%s: production use of a test-only library = %+v", order, d)
			}
		}
	}
	indexRepo(t, root)
	check("a,b")
	writeTree(t, root, map[string]string{"pom.xml": rootPom("b", "a")})
	indexRepo(t, root)
	check("b,a")
}
