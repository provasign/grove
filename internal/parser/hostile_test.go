package parser

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/provasign/astkit"
)

func TestKotlinStringDepth(t *testing.T) {
	pad := strings.Repeat("val p = \"${q}\"\n", maxKotlinStrings+10)
	for src, want := range map[string]int{
		"":                                    1,
		`val a = "${"${"x"}"}"`:               3,
		`val a = """${ f("${b}") }"""`:        2,
		`val a = '"'; val b = "${'}'}${"x"}"`: 2,
		`val a = "\${" + "${ if (x) { "y" } else { "z" } }"`: 2,
		`/* "${"${" */ val a = "x" // "${"${"` + "\n":        1,
		strings.Repeat(`"${`, 500):                           500,
		strings.Repeat(`"""${'}'+`, 300):                     300,
	} {
		if got := kotlinStringDepth([]byte(pad + src)); got != want {
			t.Errorf("%.60s: %d, want %d", src, got, want)
		}
	}
	if got := kotlinStringDepth([]byte(pad)); got != 1 {
		t.Errorf("strings beside each other: %d", got)
	}
}

// The grammar aborts the process past 1,023, so this test ends with the
// whole test binary when the check is missing.
func TestKotlinNestedTemplatesDoNotEndTheProcess(t *testing.T) {
	for _, open := range []string{`"${`, `"""${`, `"${f{`} {
		src := "fun a() {}\nval x = " + strings.Repeat(open, 1500)
		if _, err := NewEngine().ExtractContent("A.kt", []byte(src)); err != nil {
			t.Logf("%s: %v", open, err)
		}
	}
	// As deep as is let through is parsed.
	n := maxKotlinStrings - 1
	src := "fun a() {}\nval x = " + strings.Repeat(`"${`, n) + "1" + strings.Repeat(`}"`, n) + "\n"
	eng, _ := bridge()
	tree, err := parseWithin(eng, astkit.LangKotlin, []byte(src))
	if err != nil || tree == nil {
		t.Fatalf("%d deep: %v", n, err)
	}
	tree.Close()
}

// Walks that run before the depth of a tree is checked take a file nested as
// deep as its writer likes. A goroutine's stack holds about five million
// levels of the recursion there was; a tenth of that says whether the stack
// grows with the depth at all, in a tenth of the time.
func TestDeepTreeIsWalkedWithoutRecursion(t *testing.T) {
	const n = 300_000
	src := []byte("package p\n\nvar Target = " + strings.Repeat("(", n) + "Target" + strings.Repeat(")", n) + "\n")
	eng, _ := bridge()
	tree, err := parseWithin(eng, astkit.LangGo, src)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	began := time.Now()
	before := stackInUse()
	var refs []Reference
	walkRefs(tree.RootNode(), src, "Target", "a.go", nil, &refs)
	occs := memberOccurrencesIn(tree.RootNode(), src, "go", "Target", "a.go")
	errs := countErrorNodes(tree.RootNode())
	if grew := stackInUse() - before; grew > 8<<20 {
		t.Errorf("the stack grew by %d MB", grew>>20)
	}
	if len(refs) == 0 || errs != 0 {
		t.Errorf("%d references, %d members, %d errors", len(refs), len(occs), errs)
	}
	t.Logf("%d levels in %v", n, time.Since(began).Round(time.Millisecond))
}

func stackInUse() int64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.StackInuse)
}
