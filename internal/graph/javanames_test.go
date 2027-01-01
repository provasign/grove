package graph

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/parser"
)

func javaSymbols(t *testing.T, files map[string]string) []core.SymbolRecord {
	t.Helper()
	root := t.TempDir()
	eng := parser.NewEngine()
	var names []string
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		names = append(names, rel)
	}
	sort.Strings(names)
	var out []core.SymbolRecord
	for _, rel := range names {
		syms, err := eng.ExtractFile(filepath.Join(root, filepath.FromSlash(rel)), root)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, syms...)
	}
	return out
}

func javaLinks(edges []core.Edge, types ...core.EdgeType) []string {
	seen := map[string]bool{}
	short := func(id string) string {
		file, name, _ := strings.Cut(id, "::")
		name, _, _ = strings.Cut(name, "@")
		if strings.Contains(id, "@") && strings.Contains(id, "<anonymous") {
			name = id[len(file)+2:]
		}
		return filepath.Base(filepath.Dir(file)) + ":" + name
	}
	for _, e := range edges {
		for _, k := range types {
			if e.Type == k {
				seen[short(e.From)+" -> "+short(e.To)] = true
			}
		}
	}
	var out []string
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sameLinks(t *testing.T, what string, got, want []string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s:\n got  %s\n want %s", what, strings.Join(got, "\n      "), strings.Join(want, "\n      "))
	}
}

// TestJavaParentIsTheOneNamed: a class whose parent comes from a library was
// linked to every class of that name in the repository (Elasticsearch: one
// generated parser to 25 unrelated classes named Parser).
func TestJavaParentIsTheOneNamed(t *testing.T) {
	edges := BuildEdges(javaSymbols(t, map[string]string{
		"src/main/java/p/b/Parser.java":     "package p.b;\npublic class Parser { public Parser() {} public Parser(int a) {} }\n",
		"src/main/java/p/c/Parser.java":     "package p.c;\npublic class Parser { public Parser() {} public Parser(int a) {} }\n",
		"src/main/java/p/c/Outer.java":      "package p.c;\npublic class Outer { public interface Callable {} public static class Builder { public Builder() {} } }\n",
		"src/main/java/p/c/Mid.java":        "package p.c;\npublic class Mid extends Outer {}\n",
		"src/main/java/p/a/Library.java":    "package p.a;\nimport org.antlr.v4.runtime.Parser;\nclass Library extends Parser { Library() { super(1); } Object o() { return new Parser(2); } }\n",
		"src/main/java/p/a/Written.java":    "package p.a;\nclass Written extends org.antlr.v4.runtime.Parser { Written() {} }\n",
		"src/main/java/p/a/Unknown.java":    "package p.a;\nimport java.util.concurrent.*;\nclass Unknown implements Callable { Object o() { return new Builder(); } }\n",
		"src/main/java/p/a/Imported.java":   "package p.a;\nimport p.b.Parser;\nclass Imported extends Parser { Imported() { super(1); } Object o() { return new Parser(2); } }\n",
		"src/main/java/p/a/OwnWritten.java": "package p.a;\nclass OwnWritten extends p.b.Parser { OwnWritten() {} }\n",
		"src/main/java/p/a/Star.java":       "package p.a;\nimport p.c.*;\nclass Star extends Parser implements Outer.Callable {}\n",
		"src/main/java/p/a/Nested.java":     "package p.a;\nimport p.c.Outer.Callable;\nclass Nested implements Callable {}\n",
		"src/main/java/p/a/Heir.java":       "package p.a;\nimport p.c.Mid;\nimport p.c.Outer;\nclass Heir extends Mid { class In implements Callable { Object o() { return new Builder(); } } }\n",
		"src/test/java/p/b/ParserTwo.java":  "package p.b;\nclass ParserTwo extends Parser {}\n",
	}))
	sameLinks(t, "parents", javaLinks(edges, core.EdgeExtends, core.EdgeImplements), []string{
		"a:Heir -> c:Mid", "a:Heir.In -> c:Outer.Callable", "a:Imported -> b:Parser", "a:Nested -> c:Outer.Callable",
		"a:OwnWritten -> b:Parser", "a:Star -> c:Outer.Callable", "a:Star -> c:Parser", "b:ParserTwo -> b:Parser", "c:Mid -> c:Outer",
	})
	sameLinks(t, "constructors", javaLinks(edges, core.EdgeCalls), []string{
		"a:Heir.In.o -> c:Outer.Builder.Builder", "a:Imported.Imported -> b:Parser.Parser", "a:Imported.o -> b:Parser.Parser", "a:OwnWritten.OwnWritten -> b:Parser.Parser",
	})
}

// TestJavaNearestNameWins: a nested class that is inherited hides one of the
// same name further out, and both hide one of the package.
func TestJavaNearestNameWins(t *testing.T) {
	edges := BuildEdges(javaSymbols(t, map[string]string{
		"src/main/java/p/a/Keys.java": "package p.a;\nclass Keys {}\n",
		"src/main/java/p/a/Maps.java": `package p.a;
class Maps {
  static class Keys {}
  static class Plain { class Keys {} }
  static class Sorted extends Plain { class SortedKeys extends Keys {} }
  static class Other extends Keys {}
}
`,
		"src/main/java/p/a/Top.java": "package p.a;\nclass Top extends Keys {}\n",
	}))
	sameLinks(t, "parents", javaLinks(edges, core.EdgeExtends), []string{
		"a:Maps.Other -> a:Maps.Keys", "a:Maps.Sorted -> a:Maps.Plain", "a:Maps.Sorted.SortedKeys -> a:Maps.Plain.Keys", "a:Top -> a:Keys",
	})
}

// TestJavaParentWithoutPackageFolders: sources put together in one directory
// say nothing of their packages; a name still finds its class there.
func TestJavaParentWithoutPackageFolders(t *testing.T) {
	edges := BuildEdges(javaSymbols(t, map[string]string{
		"src/Base.java": "package p.b;\npublic class Base {}\n",
		"src/Kid.java":  "package p.a;\nimport p.b.Base;\nclass Kid extends Base {}\n",
		"Root.java":     "package p.c;\nimport p.b.Base;\nclass Root extends Base {}\n",
	}))
	sameLinks(t, "parents", javaLinks(edges, core.EdgeExtends), []string{"src:Kid -> src:Base", ".:Root -> src:Base"})
}

// TestJavaParentChangeReachesHeirs: a class gets another parent, and a file
// that neither changes nor imports it names a class it inherited through it.
func TestJavaParentChangeReachesHeirs(t *testing.T) {
	files := map[string]string{
		"src/main/java/p/x/One.java":  "package p.x;\npublic class One { public static class Item { public Item() {} } public One() {} }\n",
		"src/main/java/p/y/Two.java":  "package p.y;\npublic class Two { public static class Item { public Item() {} } public Two() {} }\n",
		"src/main/java/p/b/Base.java": "package p.b;\npublic class Base extends p.x.One {}\n",
		"src/main/java/p/c/Mid.java":  "package p.c;\npublic class Mid extends p.b.Base {}\n",
		"src/main/java/p/a/Heir.java": "package p.a;\nimport p.c.Mid;\nimport p.x.One;\nimport p.y.Two;\nclass Heir extends Mid { Object o() { return new Item(); } }\n",
		"src/main/java/p/d/User.java": "package p.d;\nimport p.c.Mid;\nclass User { Object o() { return new Mid(); } }\n",
	}
	for i := range 40 { // a small change, not a new build
		n := "Fill" + string(rune('A'+i%26)) + string(rune('A'+i/26))
		files["src/main/java/p/z/"+n+".java"] = "package p.z;\nclass " + n + " { int a() { return 1; } int b() { return a(); } }\n"
	}
	before := javaSymbols(t, files)
	old := BuildEdges(before)
	changed := "src/main/java/p/b/Base.java"
	files[changed] = "package p.b;\npublic class Base extends p.y.Two {}\n"
	after := javaSymbols(t, files)
	updated, meta := BuildEdgesDeltaMeta(old, before, after, map[string]bool{changed: true}, nil)
	if meta == nil {
		t.Fatal("the update built everything")
	}
	full := BuildEdges(after)
	all := []core.EdgeType{core.EdgeExtends, core.EdgeImplements, core.EdgeCalls, core.EdgeOverrides, core.EdgeUsesType}
	sameLinks(t, "after the update", javaLinks(updated, all...), javaLinks(full, all...))
	calls := strings.Join(javaLinks(full, core.EdgeCalls), "\n")
	for _, want := range []string{"a:Heir.o -> y:Two.Item.Item", "d:User.o -> y:Two.Two"} {
		if !strings.Contains(calls, want) {
			t.Errorf("no %q in\n%s", want, calls)
		}
	}
}

// TestKotlinParentIsTheOneNamed: the same for Kotlin, whose folders may leave
// out what all packages have in common.
func TestKotlinParentIsTheOneNamed(t *testing.T) {
	edges := BuildEdges(javaSymbols(t, map[string]string{
		"lib/src/main/kotlin/p/b/Rule.kt": "package p.b\nopen class Rule\n",
		"lib/src/main/kotlin/p/c/Rule.kt": "package p.c\nopen class Rule\n",
		"lib/src/main/kotlin/p/a/Lib.kt":  "package p.a\nimport org.other.Rule\nclass Lib : Rule()\n",
		"lib/src/main/kotlin/p/a/Own.kt":  "package p.a\nimport p.b.Rule\nclass Own : Rule()\n",
		"lib/src/main/kotlin/p/a/Dns.kt":  "package p.a\ninterface Callback\ninterface Dns { interface Callback }\nclass Rec : Dns.Callback\n",
		"core/common/src/flow/Flow.kt":    "package q.r.flow\nopen class Flow\n",
		"core/common/src/Job.kt":          "package q.r\nopen class Job\n",
		"core/jvm/src/Job.kt":             "package q.r\nopen class Job\n",
		"test/common/src/Kid.kt":          "package q.r.test\nimport q.r.*\nimport q.r.flow.Flow\nclass KidFlow : Flow()\nclass KidJob : Job()\n",
	}))
	sameLinks(t, "parents", javaLinks(edges, core.EdgeExtends, core.EdgeImplements), []string{
		"a:Rec -> a:Dns.Callback", "a:Own -> b:Rule", "src:KidFlow -> flow:Flow", "src:KidJob -> src:Job",
	})
	n := 0
	for _, e := range edges {
		if e.Type == core.EdgeExtends && strings.Contains(e.From, "KidJob") {
			n++
		}
	}
	if n != 2 {
		t.Errorf("KidJob has %d parents, want the common and the jvm Job", n)
	}
}

// TestJavaSealedParents: what a sealed type permits is below it. Its own
// parent lends it the classes it declares.
func TestJavaSealedParents(t *testing.T) {
	symbols := javaSymbols(t, map[string]string{
		"src/main/java/p/a/Block.java": "package p.a;\npublic interface Block { class Ref { public Ref() {} } }\n",
		"src/main/java/p/b/Ints.java":  "package p.b;\nimport p.a.Block;\nsealed interface Ints extends Block permits One, Two { default Object o() { return new Ref(); } }\n",
		"src/main/java/p/b/One.java":   "package p.b;\nfinal class One implements Ints {}\n",
		"src/main/java/p/b/Two.java":   "package p.b;\nfinal class Two implements Ints {}\n",
	})
	sameLinks(t, "parents", javaLinks(BuildEdges(symbols), core.EdgeExtends, core.EdgeImplements), []string{
		"b:Ints -> a:Block", "b:One -> b:Ints", "b:Two -> b:Ints",
	})
	if got := baseClassesFor(newEdgeIndex(symbols), "java", "Ints", "src/main/java/p/b"); strings.Join(got, ",") != "Block" {
		t.Errorf("parents of Ints: %v", got)
	}
}
