package grove

import (
	"archive/zip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/native"
)

// writeJar writes a jar holding the named entries; poms are pom.properties
// contents, each under its own META-INF/maven directory.
func writeJar(t *testing.T, path string, classes []string, poms ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, c := range classes {
		if _, err := zw.Create(c); err != nil {
			t.Fatal(err)
		}
	}
	for i, p := range poms {
		w, err := zw.Create("META-INF/maven/g" + string(rune('a'+i)) + "/a/pom.properties")
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(p))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func writeUsed(t *testing.T, root string, used native.JavaClasspathUsed) {
	t.Helper()
	b, _ := json.Marshal(used)
	if err := os.MkdirAll(filepath.Join(root, ".grove"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".grove", native.JavaClasspathUsedFile), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestJavaOriginFollowsClasspathOrder(t *testing.T) {
	root := t.TempDir()
	m2 := filepath.Join(t.TempDir(), "repository")
	v1 := filepath.Join(m2, "example/lib/codec/1.0/codec-1.0.jar")
	v2 := filepath.Join(m2, "example/lib/codec/2.0/codec-2.0.jar")
	writeJar(t, v1, []string{"example/lib/Codec.class", "example/lib/Codec$Inner.class"}, "groupId=example.lib\nartifactId=codec\nversion=1.0\n")
	writeJar(t, v2, []string{"example/lib/Codec.class"}, "groupId=example.lib\nartifactId=codec\nversion=2.0\n")

	writeUsed(t, root, native.JavaClasspathUsed{Classpath: []string{v1, v2}})
	o, ok := JavaOriginOf(root, "", "jvm:example.lib#Codec.parse")
	if !ok || o.Kind != "classpath" || o.Artifact.Coordinates() != "example.lib:codec:1.0" || o.Artifact.Evidence != "locked" {
		t.Fatalf("v1 first: %+v %v", o, ok)
	}
	// A nested type is a $ class file.
	if o, ok := JavaOriginOf(root, "", "jvm:example.lib#Codec.Inner.run"); !ok || o.Artifact.Version != "1.0" {
		t.Errorf("nested type: %+v %v", o, ok)
	}

	writeUsed(t, root, native.JavaClasspathUsed{Classpath: []string{v2, v1}})
	if o, ok := JavaOriginOf(root, "", "jvm:example.lib#Codec.parse"); !ok || o.Artifact.Version != "2.0" {
		t.Errorf("v2 first: %+v %v", o, ok)
	}
	// javac resolves Codec first, from v2; Inner is then a member of v2's
	// Codec, even though only v1 has Codec$Inner.class.
	if o, ok := JavaOriginOf(root, "", "jvm:example.lib#Codec.Inner"); !ok || o.Artifact.Version != "2.0" {
		t.Errorf("nested type follows its top-level class: %+v %v", o, ok)
	}
	if _, ok := JavaOriginOf(root, "", "jvm:other.pkg#Missing"); ok {
		t.Error("a type on no entry was given an origin")
	}
}

func TestJavaArtifactCoordinates(t *testing.T) {
	dir := t.TempDir()
	gradle := filepath.Join(dir, "caches/modules-2/files-2.1/com.acme/util/3.1/0123abcd/util-3.1-sources.jar")
	writeJar(t, gradle, []string{"com/acme/Util.class"})
	shaded := filepath.Join(dir, "repository/com/acme/fat/1.0/fat-1.0.jar")
	writeJar(t, shaded, []string{"com/acme/shaded/guava/Lists.class"},
		"groupId=com.acme\nartifactId=fat\nversion=1.0\n", "groupId=com.google.guava\nartifactId=guava\nversion=31.0\n")
	loose := filepath.Join(dir, "lib/thing.jar")
	writeJar(t, loose, []string{"x/Thing.class"})
	classes := filepath.Join(dir, "module-a/target/classes")
	os.MkdirAll(filepath.Join(classes, "com/acme/a"), 0o755)

	if a := javaArtifactOf(gradle); a.Coordinates() != "com.acme:util:3.1" || a.Classifier != "sources" || a.Evidence != "locked" {
		t.Errorf("gradle cache jar: %+v", a)
	}
	if a := javaArtifactOf(shaded); a.Coordinates() != "com.acme:fat:1.0" || a.Note == "" {
		t.Errorf("shaded jar: %+v", a)
	}
	if a := javaArtifactOf(loose); a.Coordinates() != "" || a.Evidence != "unknown" {
		t.Errorf("jar with no metadata: %+v", a)
	}
	if a := javaArtifactOf(classes); !a.Directory {
		t.Errorf("class directory: %+v", a)
	}
}

func TestJavaOriginPrefersLinkedSource(t *testing.T) {
	root := t.TempDir()
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "example/lib"), 0o755)
	os.WriteFile(filepath.Join(src, "example/lib/Codec.java"), []byte("package example.lib; public class Codec {}"), 0o644)
	jar := filepath.Join(t.TempDir(), "repository/example/lib/codec/1.0/codec-1.0.jar")
	writeJar(t, jar, []string{"example/lib/Codec.class"}, "groupId=example.lib\nartifactId=codec\nversion=1.0\n")
	writeUsed(t, root, native.JavaClasspathUsed{Classpath: []string{jar}, SourceRoot: []string{src}})
	if o, ok := JavaOriginOf(root, "", "jvm:example.lib#Codec.parse"); !ok || o.Kind != "source" || o.SourceRoot != src {
		t.Errorf("linked source: %+v %v", o, ok)
	}
}

// Each file resolves through its own module's classpath: two modules build
// against different versions of one artifact; a module whose classpath
// failed is reported, not guessed.
func TestJavaOriginPerContext(t *testing.T) {
	root := t.TempDir()
	repo := t.TempDir()
	v1 := filepath.Join(repo, "repository/example/lib/codec/1.0/codec-1.0.jar")
	v2 := filepath.Join(repo, "repository/example/lib/codec/2.0/codec-2.0.jar")
	writeJar(t, v1, []string{"example/lib/Codec.class"}, "groupId=example.lib\nartifactId=codec\nversion=1.0\n")
	writeJar(t, v2, []string{"example/lib/Codec.class"}, "groupId=example.lib\nartifactId=codec\nversion=2.0\n")
	writeUsed(t, root, native.JavaClasspathUsed{
		Classpath: []string{v1, v2},
		Contexts: []native.JavaClasspathContext{
			{Dir: "", Scope: "all", Classpath: []string{v1}},
			{Dir: "web", Scope: "main", Classpath: []string{v2}},
			{Dir: "web", Scope: "test", Classpath: []string{v1}},
			{Dir: "gwt", Scope: "all", Failed: "Could not resolve dependencies"},
		},
	})
	for file, want := range map[string]string{
		"core/src/main/java/A.java":    "1.0",
		"web/src/main/java/B.java":     "2.0",
		"web/src/test/java/BTest.java": "1.0",
	} {
		o, ok := JavaOriginOf(root, file, "jvm:example.lib#Codec.parse")
		if !ok || o.Artifact.Version != want {
			t.Errorf("%s: origin = %+v %v, want %s", file, o, ok, want)
		}
	}
	d, ok := DependencyOf(root, nil, "gwt/src/G.java", "jvm:example.lib#Codec")
	if !ok || d.Evidence != EvidenceUnknown || !strings.Contains(d.Note, "did not resolve") {
		t.Errorf("failed context = %+v %v", d, ok)
	}
}

// A module's classpath can name a jar Maven collected but did not download;
// it is listed, by its cache path, with a note. One that is on disk and in
// the merged classpath is listed once.
func TestJavaClasspathUndownloadedJar(t *testing.T) {
	root := t.TempDir()
	m2 := filepath.Join(t.TempDir(), ".m2", "repository")
	have := filepath.Join(m2, "org", "x", "have", "1.0", "have-1.0.jar")
	missing := filepath.Join(m2, "org", "bouncycastle", "bcprov-jdk18on", "1.84", "bcprov-jdk18on-1.84.jar")
	if err := os.MkdirAll(filepath.Dir(have), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(have, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := native.JavaClasspathUsed{Classpath: []string{have}, Contexts: []native.JavaClasspathContext{
		{Dir: "impl", Scope: "test", Classpath: []string{have, missing}},
	}}
	b, _ := json.Marshal(rec)
	if err := os.MkdirAll(filepath.Join(root, ".grove"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".grove", native.JavaClasspathUsedFile), b, 0o644); err != nil {
		t.Fatal(err)
	}
	entries, _, ok := JavaClasspath(root)
	if !ok || len(entries) != 2 {
		t.Fatalf("entries: %+v", entries)
	}
	if e := entries[1]; e.Artifact != "bcprov-jdk18on" || e.Version != "1.84" || e.Note == "" {
		t.Errorf("undownloaded jar: %+v", e)
	}
}
