package native

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// An empty backticked name after a library value: ktAccessors slices name[:1].
func TestKotlinEmptyName(t *testing.T) {
	j := findJDK()
	if j == nil {
		t.Skip("no JDK")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "lib", "Foo.java"), []byte("package lib;\npublic class Foo { public int size; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "classes")
	cmd := exec.Command(filepath.Join(j.home, "bin", "javac"), "-d", out, filepath.Join(dir, "src", "lib", "Foo.java"))
	cmd.Env = j.env()
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("javac: %v %s", err, b)
	}
	cp := newJVMClasspath([]string{out})
	defer cp.close()
	src := "package p\nimport lib.Foo\nfun a(x: Foo) {\n  x.``\n}\n"
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("the Kotlin pass panics on an empty backticked name (nothing around the analyzers recovers): %v", r)
		}
	}()
	refs := kotlinFileRefs(src, cp, map[string]bool{"p": true}, nil)
	t.Logf("refs: %+v", refs)
}

type panicking struct{ goAnalyzer }

func (panicking) Analyze(context.Context, Request) Result {
	var none []int
	_ = none[len(none)]
	return Result{}
}

// A panic in an analyzer is that analyzer's failure.
func TestAnalyzerPanicIsAFailure(t *testing.T) {
	res := guarded(context.Background(), panicking{}, Request{})
	if !strings.Contains(res.Failed, "internal error") || !strings.Contains(res.Failed, "hostile_test.go:") {
		t.Errorf("failed: %q", res.Failed)
	}
}

func classFile(this, outer byte) []byte {
	b := []byte{0xCA, 0xFE, 0xBA, 0xBE, 0, 0, 0, 52, 0, 6,
		1, 0, 1, 'A', // #1
		7, 0, 1, // #2 class A
		1, 0, 1, 'B', // #3
		7, 0, 3, // #4 class B
		1, 0, 12}
	b = append(b, "InnerClasses"...)                        // #5
	b = append(b, 0, 0x21, 0, this, 0, 0, 0, 0, 0, 0, 0, 0, // access, this, super, no interfaces, fields, methods
		0, 1, 0, 5, 0, 0, 0, 10, 0, 1, 0, this, 0, outer, 0, 0, 0, 0) // InnerClasses: this is an inner class of outer
	return b
}

// Two class files that each name the other as their outer class (no
// compiler writes that; a crafted jar or output directory can):
// typeParams follows innerOf and has to end. It used to run out of stack,
// which ends the process.
func TestOuterClassesInACircle(t *testing.T) {
	dir := t.TempDir()
	for name, b := range map[string][]byte{"A.class": classFile(2, 4), "B.class": classFile(4, 2)} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cp := newJVMClasspath([]string{dir})
	defer cp.close()
	a, b := cp.class("A"), cp.class("B")
	if a == nil || b == nil {
		t.Fatalf("class files not read: %v %v", a, b)
	}
	t.Logf("A.innerOf=%q B.innerOf=%q", a.innerOf, b.innerOf)
	if a.innerOf != "B" || b.innerOf != "A" {
		t.Fatal("no circle")
	}
	if got := cp.typeParams("A"); len(got) != 0 {
		t.Errorf("type parameters: %v", got)
	}
}
