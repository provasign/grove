package grove

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/native"
)

const springStub = "package org.springframework.web.bind.annotation;\nimport java.lang.annotation.*;\n@Retention(RetentionPolicy.RUNTIME) public @interface "

func specLibrary() map[string]string {
	dir := "org/springframework/web/bind/annotation/"
	return map[string]string{
		dir + "RequestMethod.java":                             "package org.springframework.web.bind.annotation;\npublic enum RequestMethod { GET, POST }\n",
		dir + "RequestMapping.java":                            springStub + "RequestMapping { String[] value() default {}; RequestMethod[] method() default {}; String produces() default \"\"; }\n",
		dir + "GetMapping.java":                                springStub + "GetMapping { String[] value() default {}; }\n",
		"org/springframework/cloud/openfeign/FeignClient.java": "package org.springframework.cloud.openfeign;\npublic @interface FeignClient { String name(); }\n",
		"example/spec/InvoicesApi.java": "package example.spec;\nimport org.springframework.web.bind.annotation.*;\n@RequestMapping(\"/v2\")\npublic interface InvoicesApi {\n" +
			"  String BASE = \"/invoices\";\n" +
			"  @RequestMapping(method = RequestMethod.GET, value = BASE + \"/{id}\", produces = \"a \\\"b\\\"\") default String getInvoice(String id) { return null; }\n" +
			"  @GetMapping({\"/invoices\", \"/all\"}) default String list() { return null; }\n" +
			"  default String plain() { return null; }\n}\n",
	}
}

func inheritedOf(t *testing.T, root string) map[string]string {
	t.Helper()
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	all, err := r.InheritedMappings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	syms, err := r.AllSymbols(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, s := range syms {
		for _, m := range all[s.ID] {
			out[s.QualifiedName+"|"+m.Member] = m.Owner + " " + strings.Join(m.Annotations, " ")
		}
	}
	return out
}

// A controller that implements an interface of a library has its routes in
// the library's jar: they are recorded on the methods that serve them.
func TestInheritedMappingsFromAJar(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	local := mavenLocalRepo(t, root)
	mavenArtifact(t, local, "example.spec", "spec", "1.0", specLibrary())
	writeTree(t, root, map[string]string{
		"pom.xml": mavenPom("example.app", "app", "jar", mavenDeps("example.spec", "spec", "1.0")),
		"src/main/java/app/InvoicesController.java": "package app;\n\nimport example.spec.InvoicesApi;\n\npublic class InvoicesController extends Base implements InvoicesApi {\n" +
			"  @Override\n  public String getInvoice(String id) { return id; }\n\n  public String getInvoice(int other) { return \"\"; }\n\n  @Override\n  public String plain() { return \"\"; }\n}\n",
		"src/main/java/app/Base.java":           "package app;\n\npublic class Base {\n  public String own() { return \"\"; }\n}\n",
		"src/main/java/app/InvoicesClient.java": "package app;\n\nimport example.spec.InvoicesApi;\nimport org.springframework.cloud.openfeign.FeignClient;\n\n@FeignClient(name = \"invoices\")\npublic interface InvoicesClient extends InvoicesApi {\n}\n",
	})
	indexRepo(t, root)
	const get = `example.spec.InvoicesApi RequestMapping(method = {RequestMethod.GET}, value = {"/invoices/{id}"}, produces = "a \"b\"")`
	const list = `example.spec.InvoicesApi GetMapping(value = {"/invoices", "/all"})`
	const onType = `example.spec.InvoicesApi RequestMapping(value = {"/v2"})`
	want := map[string]string{
		"InvoicesController|":            onType,
		"InvoicesController.getInvoice|": get,
		"InvoicesController|list":        list,
		"InvoicesClient|":                onType,
		"InvoicesClient|getInvoice":      get,
		"InvoicesClient|list":            list,
	}
	got := inheritedOf(t, root)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q\nwant %q", k, got[k], v)
		}
		delete(got, k)
	}
	if len(got) > 0 {
		t.Errorf("unexpected: %v", got)
	}
	// An edit elsewhere keeps them.
	writeTree(t, root, map[string]string{"src/main/java/app/Base.java": "package app;\n\npublic class Base {\n  public String own() { return \"x\"; }\n}\n"})
	indexRepo(t, root)
	if again := inheritedOf(t, root); len(again) != len(want) {
		t.Errorf("after an edit: %v", again)
	}
}

// A pom.xml that takes a version from the command line resolves when the
// repository or the user gives it.
func TestMavenArgsResolveAProperty(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	local := mavenLocalRepo(t, root)
	mavenArtifact(t, local, "example.lib", "codec", "2.0", map[string]string{"example/lib/Codec.java": "package example.lib;\npublic class Codec { public static int parse(String s) { return 1; } }\n"})
	writeTree(t, root, map[string]string{
		"pom.xml":                  mavenPom("example.app", "app", "jar", mavenDeps("example.lib", "codec", "${codec.release}")),
		"src/main/java/app/A.java": "package app;\nimport example.lib.Codec;\npublic class A { int f() { return Codec.parse(\"\"); } }\n",
	})
	index := func(args ...string) int {
		t.Helper()
		e, err := Open(context.Background(), Config{RepoRoot: root, OneShot: true, MavenArgs: args})
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		if _, err := e.Index(context.Background(), root); err != nil {
			t.Fatal(err)
		}
		jars, _, _ := JavaClasspath(root)
		return len(jars)
	}
	if n := index(); n != 0 {
		t.Fatalf("resolved without the property: %d jar(s)", n)
	}
	// The added argument alone runs the Java pass again.
	if n := index("-Dcodec.release=2.0"); n != 1 {
		t.Fatalf("with the property: %d jar(s)", n)
	}
}

// One file javac fails on with an error of its own (a closing
// brace missing before a catch) costs that file's calls, not the repository's.
func TestJavacCrashIsConfinedToItsFile(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"src/a/A.java":      "package a;\n\npublic class A {\n  void f() { new Z().g(); }\n}\n",
		"src/a/Broken.java": "package a;\n\npublic class Broken {\n  void h() {\n    try {\n      if (true) {\n        int n = 0;\n      }\n      else {\n      n();\n    }\n    catch (Exception e) {\n      n();\n    }\n  }\n}\n",
		"src/a/Z.java":      "package a;\n\npublic class Z {\n  void g() { new A().f(); }\n}\n",
	})
	indexRepo(t, root)
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ids := []string{}
	syms, _ := r.AllSymbols(context.Background())
	for _, s := range syms {
		if s.Name == "g" || s.Name == "f" {
			ids = append(ids, s.ID)
		}
	}
	sites, err := r.CallSitesInto(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || len(sites) != 2 {
		t.Fatalf("symbols %v, resolved calls %+v", ids, sites)
	}
}

// Indexed as untrusted and then as trusted, with no file changed, the Java
// pass runs again with the build's classpath, once.
func TestTrustedAfterUntrustedRunsJavaAgain(t *testing.T) {
	if !native.HasJDK() {
		t.Skip("no JDK")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	local := mavenLocalRepo(t, root)
	mavenArtifact(t, local, "example.lib", "codec", "2.0", map[string]string{"example/lib/Codec.java": "package example.lib;\npublic class Codec { public static int parse(String s) { return 1; } }\n"})
	writeTree(t, root, map[string]string{
		"pom.xml":                  mavenPom("example.app", "app", "jar", mavenDeps("example.lib", "codec", "2.0")),
		"src/main/java/app/A.java": "package app;\nimport example.lib.Codec;\npublic class A { int f() { return Codec.parse(\"\"); } }\n",
	})
	index := func(untrusted bool) (jars int, ran bool) {
		t.Helper()
		e, err := Open(context.Background(), Config{RepoRoot: root, OneShot: true, Untrusted: untrusted})
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		res, err := e.Index(context.Background(), root)
		if err != nil {
			t.Fatal(err)
		}
		list, _, _ := JavaClasspath(root)
		return len(list), strings.Contains(strings.Join(res.Native, "\n"), "javac attributed")
	}
	if n, _ := index(true); n != 0 {
		t.Fatalf("untrusted: %d jar(s)", n)
	}
	if n, ran := index(false); n != 1 || !ran {
		t.Fatalf("trusted after untrusted: %d jar(s), ran %v", n, ran)
	}
	if n, ran := index(false); n != 1 || ran {
		t.Fatalf("again: %d jar(s), ran %v", n, ran)
	}
	if n, ran := index(true); n != 1 || ran {
		t.Fatalf("untrusted again keeps what is there: %d jar(s), ran %v", n, ran)
	}
}
