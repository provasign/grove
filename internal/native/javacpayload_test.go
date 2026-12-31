package native

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runResolverForTest runs the embedded resolver on files with a heap limit
// and the given classpath, and returns its payload and standard error.
func runResolverForTest(t *testing.T, heap, classpath string, files map[string]string) (javacPayload, string, error) {
	t.Helper()
	j := findJDK()
	if j == nil {
		t.Skip("no JDK")
	}
	root, tmp := cleanResolved(t.TempDir()), t.TempDir()
	var names []string
	for f, body := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		names = append(names, f)
	}
	src := filepath.Join(tmp, "GroveJavacResolver.java")
	// The serial collector with a fixed young generation: what fits in a heap
	// is then the same on every JDK and machine.
	args := []string{"-XX:+UseSerialGC", "-Xmn48m", "-Xss8m", "-Xmx" + heap, src, root}
	for i, body := range []string{javacResolverSource, strings.Join(names, "\n"), classpath} {
		p := src
		if i > 0 {
			p = filepath.Join(tmp, fmt.Sprintf("arg%d.txt", i))
			args = append(args, p)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(j.java, args...)
	cmd.Env = j.env()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var p javacPayload
	if err == nil {
		if err := json.Unmarshal(out, &p); err != nil {
			t.Fatalf("payload is not JSON: %v", err)
		}
	}
	return p, stderr.String(), err
}

// lastLines is the end of a run's standard error: the launcher's warnings on
// the resolver's source come first.
func lastLines(stderr string) string { return stderr[max(0, len(stderr)-1500):] }

// The payload is held once: not a second time in the filter for repeated
// entries, nor a third as one string to print. On Elasticsearch the last copy
// did not fit and the finished analysis was lost. Long names make a large
// payload out of little source.
func TestJavacPayloadIsHeldOnce(t *testing.T) {
	long := strings.Repeat("n", 20_000)
	const classes, calls = 32, 100 // calls of ~40 KB: about 125 MB
	files := map[string]string{"src/a/T.java": "package a;\nclass T { static int " + long + "(int x) { return x; } }\n"}
	for i := range classes {
		files[fmt.Sprintf("src/a/C%d.java", i)] = fmt.Sprintf("package a;\ninterface C%d {\n static void c%s() {\n%s }\n}\n",
			i, long[:19_000], strings.Repeat("  T."+long+"(1);\n", calls))
	}
	p, stderr, err := runResolverForTest(t, "440m", "", files)
	if err != nil {
		t.Fatalf("resolver failed: %v\n%s", err, lastLines(stderr))
	}
	n := 0
	for _, c := range p.Calls {
		if c.ToName == long {
			n++
		}
	}
	if n != classes*calls {
		t.Fatalf("%d calls, want %d", n, classes*calls)
	}
}

// Names outside ASCII, some of them two UTF-16 units long, survive the
// pieces the payload is written in, whatever the platform's encoding.
func TestJavacPayloadKeepsNamesAcrossPieces(t *testing.T) {
	name := "x" + strings.Repeat("𝒳é", 50)
	var b strings.Builder
	b.WriteString("package a;\ninterface A {\n static void " + name + "() {}\n static void m() {\n")
	for range 1500 {
		b.WriteString("  " + name + "();\n")
	}
	b.WriteString(" }\n}\n")
	p, stderr, err := runResolverForTest(t, "512m", "", map[string]string{"src/a/A.java": b.String()})
	if err != nil {
		t.Fatalf("resolver failed: %v\n%s", err, lastLines(stderr))
	}
	if len(p.Calls) != 1500 {
		t.Fatalf("%d calls, want 1500", len(p.Calls))
	}
	for i, c := range p.Calls {
		if c.ToName != name {
			t.Fatalf("call %d names %q", i, c.ToName)
		}
	}
}

// A target outside the project is told from a compiled copy of a project
// class by the class's whole path, also when another project file has the
// same file name.
func TestJavacProjectTypeByPath(t *testing.T) {
	j := findJDK()
	if j == nil {
		t.Skip("no JDK")
	}
	lib := t.TempDir()
	for f, body := range map[string]string{
		"p/Copy.java":    "package p; public class Copy { public static void old() {} }",
		"q/Copy.java":    "package q; public class Copy { public static void out() {} }",
		"xp/Copy.java":   "package xp; public class Copy { public static void near() {} }",
		"p/Nested.java":  "package p; public class Nested { public static class In { public static void in() {} } }",
		"q/Outside.java": "package q; public class Outside { public static void only() {} }",
	} {
		p := filepath.Join(lib, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(filepath.Join(j.home, "bin", "javac"), "-d", lib, p)
		cmd.Env = j.env()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("javac: %v\n%s", err, out)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	// The project's own files of these names declare another class than their
	// path says, so javac takes the class from the classpath, as it does for a
	// source that does not parse.
	p, stderr, err := runResolverForTest(t, "512m", lib, map[string]string{
		"src/p/Copy.java":   "package p; class Other1 {}",
		"src/p/Nested.java": "package p; class Other2 {}",
		"src/b/Use.java": `package b;
class Use {
  void m() {
    p.Copy.old(); q.Copy.out(); xp.Copy.near(); p.Nested.In.in(); q.Outside.only();
    p.Copy.old(); q.Copy.out(); String.valueOf(1);
  }
}`,
	})
	if err != nil {
		t.Fatalf("resolver failed: %v\n%s", err, lastLines(stderr))
	}
	// Object: the constructor of a class without one calls it.
	want := map[string]bool{"Object": false, "old": true, "in": true, "out": false, "near": false, "only": false, "valueOf": false}
	seen := map[string]int{}
	for _, c := range p.Calls {
		w, ok := want[c.Ext]
		if !ok {
			t.Errorf("unexpected target %q", c.Ext)
			continue
		}
		seen[c.Ext]++
		if c.ExtProject != w {
			t.Errorf("%s: a project source declares it = %v, want %v", c.Ext, c.ExtProject, w)
		}
	}
	for n := range want {
		if seen[n] == 0 {
			t.Errorf("no call to %s", n)
		}
	}
}
