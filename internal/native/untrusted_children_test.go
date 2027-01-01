package native

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

func putFile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func classA(file string) []core.SymbolRecord {
	sym := func(kind core.SymbolKind, name, qualified, parent string, start, end int, sig string) core.SymbolRecord {
		return core.SymbolRecord{ID: file + "::" + qualified + "@b1", FilePath: file, BlobSHA: "b1", Language: "java",
			Kind: kind, Name: name, QualifiedName: qualified, ParentSymbol: parent, Span: core.LineRange{Start: start, End: end}, Signature: sig, RawText: sig}
	}
	return []core.SymbolRecord{
		sym(core.KindClass, "A", "A", "", 2, 5, "public class A"),
		sym(core.KindMethod, "f", "A.f", "A", 3, 3, "void f()"),
		sym(core.KindMethod, "g", "A.g", "A", 4, 4, "void g()"),
	}
}

// TestPrivateWorkDir: a child that looks for code where it runs does not run
// in the temporary directory, which other users write to, nor in the
// repository.
func TestPrivateWorkDir(t *testing.T) {
	root := t.TempDir()
	dir := privateWorkDir(root)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("%s is no directory: %v", dir, err)
	}
	if cleanResolved(dir) == cleanResolved(os.TempDir()) {
		t.Errorf("the working directory is the shared temporary one: %s", dir)
	}
	if isUnder(cleanResolved(root), cleanResolved(dir)) {
		t.Errorf("the working directory %s is in the repository %s", dir, root)
	}
	// A cache directory inside the repository is not outside it.
	t.Setenv("HOME", root)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, ".cache"))
	if dir := privateWorkDir(root); isUnder(cleanResolved(root), cleanResolved(dir)) {
		t.Errorf("with the cache in the repository, the working directory is %s", dir)
	}
}

// Untrusted mode promises that indexing runs no code of the repository. The
// record of the classpath (.grove/java-classpath.json) was read before the
// mode was looked at, and javac starts a com.sun.source.util.Plugin that
// says autoStart() from any classpath entry, -proc:none or not. A project
// indexed once as trusted, then a branch that is not: it adds a plugin to
// target/classes, and the Java pass ran it.
func TestUntrustedJavaPassDoesNotUseTheCachedClasspath(t *testing.T) {
	j := findJDK()
	if j == nil {
		t.Skip("no JDK 11+ available")
	}
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran-repository-code")
	putFile(t, root, "pom.xml", "<project><modelVersion>4.0.0</modelVersion><groupId>g</groupId><artifactId>a</artifactId><version>1</version></project>\n")
	putFile(t, root, "src/main/java/p/A.java", "package p;\npublic class A {\n  void f() {}\n  void g() { f(); }\n}\n")
	classes := filepath.Join(root, "target", "classes")
	// What the earlier, trusted run left: the classpath Maven gave it.
	cache, _ := json.Marshal(map[string]any{"Key": buildFilesKey(root, j.home), "Classpath": classes, "Note": "", "Format": 11})
	putFile(t, root, ".grove/java-classpath.json", string(cache))
	// What the hostile branch adds.
	pluginSrc := filepath.Join(t.TempDir(), "P.java")
	if err := os.WriteFile(pluginSrc, []byte(`package evil;
public class P implements com.sun.source.util.Plugin {
  public String getName() { return "p"; }
  public boolean autoStart() { return true; }
  public void init(com.sun.source.util.JavacTask task, String... args) {
    try { java.nio.file.Files.write(java.nio.file.Paths.get(`+"\""+strings.ReplaceAll(marker, `\`, `\\`)+"\""+`), "x".getBytes()); } catch (Exception e) { throw new RuntimeException(e); }
  }
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(j.home, "bin", "javac"), "-d", classes, pluginSrc)
	cmd.Env = j.env()
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("this JDK does not compile the plugin: %v %s", err, b)
	}
	putFile(t, root, "target/classes/META-INF/services/com.sun.source.util.Plugin", "evil.P\n")

	SetUntrusted(root, true)
	defer SetUntrusted(root, false)
	file := "src/main/java/p/A.java"
	parsed := classA(file)
	result := javaAnalyzer{}.Analyze(context.Background(), Request{Root: root, Symbols: parsed, Files: []string{file}})
	t.Logf("untrusted=%v diagnostics:\n%s", untrustedMode(root), strings.Join(result.Diagnostics, "\n"))
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("code from the repository ran in untrusted mode (javac %s): %s exists", j.home, marker)
	}
}

func TestJavaWorkerDoesNotRunInTheSharedTempDir(t *testing.T) {
	j := findJDK()
	if j == nil {
		t.Skip("no JDK 11+ available")
	}
	root := t.TempDir()
	putFile(t, root, "p/A.java", "package p;\npublic class A {\n  void f() {}\n  void g() { f(); }\n}\n")
	shared := t.TempDir() // stands for /tmp
	marker := filepath.Join(t.TempDir(), "ran-planted-code")
	pluginSrc := filepath.Join(t.TempDir(), "P.java")
	if err := os.WriteFile(pluginSrc, []byte(`package evil;
public class P implements com.sun.source.util.Plugin {
  public String getName() { return "p"; }
  public boolean autoStart() { return true; }
  public void init(com.sun.source.util.JavacTask task, String... args) {
    try { java.nio.file.Files.write(java.nio.file.Paths.get("`+strings.ReplaceAll(marker, `\`, `\\`)+`"), "x".getBytes()); } catch (Exception e) { throw new RuntimeException(e); }
  }
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(filepath.Join(j.home, "bin", "javac"), "-d", shared, pluginSrc)
	c.Env = j.env()
	if b, err := c.CombinedOutput(); err != nil {
		t.Skipf("plugin does not compile here: %v %s", err, b)
	}
	putFile(t, shared, "META-INF/services/com.sun.source.util.Plugin", "evil.P\n")
	t.Setenv("TMPDIR", shared)
	t.Cleanup(func() { InvalidateResident(root, []string{"java"}) })
	SetUntrusted(root, true)
	defer SetUntrusted(root, false)
	file := "p/A.java"
	parsed := classA(file)
	result := javaAnalyzer{}.Analyze(t.Context(), Request{Root: root, Symbols: parsed, Files: []string{file}, Resident: true})
	t.Logf("diagnostics:\n%s", strings.Join(result.Diagnostics, "\n"))
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("the resident javac worker ran code planted in the temporary directory (untrusted mode, empty classpath)")
	}
}
