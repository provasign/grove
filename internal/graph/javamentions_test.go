package graph

import (
	"sort"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

// TestJavaSignatureMeansTheTypeNamed: a type in a signature was linked to
// every class of that name in the files that are imported, also where the file
// imports one from a library.
func TestJavaSignatureMeansTheTypeNamed(t *testing.T) {
	edges := BuildEdges(javaSymbols(t, map[string]string{
		"src/main/java/p/b/Parser.java":  "package p.b;\npublic class Parser { }\n",
		"src/main/java/p/b/Get.java":     "package p.b;\npublic class Get { public static class Request { } public static class Response { } }\n",
		"src/main/java/p/b/Put.java":     "package p.b;\npublic class Put<T> { public static class Request { } public class Entry { } }\n",
		"src/main/java/p/a/Parser.java":  "package p.a;\npublic class Parser { }\n",
		"src/main/java/p/a/Library.java": "package p.a;\nimport org.antlr.v4.runtime.Parser;\nimport p.b.*;\nclass Library extends Parser { Parser one; void two(Parser p) { } }\n",
		"src/main/java/p/a/Own.java":     "package p.a;\nclass Own { void same(Parser p) { } void written(p.b.Parser p) { } }\n",
		"src/main/java/p/a/Use.java":     "package p.a;\nimport p.b.Get;\nimport p.b.Put;\nclass Use { void get(Get.Request r) { } void put(Put<String>.Entry e) { } void none(Request r) { } }\n",
		"src/main/java/p/a/Act.java":     "package p.a;\nimport p.b.Get.Request;\nclass Act<Request, Parser> { void run(Request r) { } <Own> void own(Own o, Parser p) { } class In { Request r; } }\n",
		"src/main/java/p/a/Heir.java":    "package p.a;\nimport p.b.Get;\nclass Heir extends Get { Response answer(Request r) { return null; } }\n",
		"src/main/java/p/a/Pair.java":    "package p.a;\nrecord Pair(Side side) { enum Side { L, R } }\n",
		"src/main/java/p/a/Side.java":    "package p.a;\nclass Side { }\n",
	}))
	sameLinks(t, "uses", javaLinks(edges, core.EdgeUsesType), []string{
		"a:Own.same -> a:Parser", "a:Own.written -> b:Parser",
		"a:Use.get -> b:Get", "a:Use.get -> b:Get.Request", "a:Use.put -> b:Put", "a:Use.put -> b:Put.Entry",
		"a:Heir -> b:Get", "a:Heir.answer -> b:Get.Request", "a:Heir.answer -> b:Get.Response",
		"a:Pair -> a:Pair.Side", "a:Pair.side -> a:Pair.Side",
	})
}

// TestJavaSignatureThroughNestedParent: a name inherited through Outer.Base is
// found whatever other classes are called Base, and a class of the package
// with the same name as the one around lends it nothing.
func TestJavaSignatureThroughNestedParent(t *testing.T) {
	edges := BuildEdges(javaSymbols(t, map[string]string{
		"src/main/java/p/b/Rules.java": "package p.b;\npublic abstract class Rules { public enum Answer { YES } public abstract static class Base extends Rules { } }\n",
		"src/main/java/p/c/Other.java": "package p.c;\nclass Other { static class Base { } static class Answer { } }\n",
		"src/main/java/p/a/Mine.java":  "package p.a;\nimport p.b.Rules;\nclass Mine extends Rules.Base { Answer ask() { return null; } }\n",
		"src/main/java/p/a/Prop.java":  "package p.a;\ninterface Prop { class Std implements Prop { } }\n",
		"src/main/java/p/a/Vals.java":  "package p.a;\nclass Vals { static class Std extends Vals { Std add() { return this; } } }\n",
	}))
	sameLinks(t, "uses", javaLinks(edges, core.EdgeUsesType), []string{
		"a:Mine -> b:Rules", "a:Mine -> b:Rules.Base", "a:Mine.ask -> b:Rules.Answer",
		"b:Rules.Base -> b:Rules", "a:Prop.Std -> a:Prop", "a:Vals.Std -> a:Vals", "a:Vals.Std.add -> a:Vals.Std",
	})
}

// TestJavaSignatureInCopiedModules: of a class that two modules declare the
// nearest is meant, and what the compiler found rules out the other.
func TestJavaSignatureInCopiedModules(t *testing.T) {
	symbols := javaSymbols(t, map[string]string{
		"lib/src/p/b/Set.java":         "package p.b;\npublic class Set { }\n",
		"lib/src/p/b/Use.java":         "package p.b;\nclass Use { void f(Set s) { } }\n",
		"android/lib/src/p/b/Set.java": "package p.b;\npublic class Set { }\n",
		"android/lib/src/p/b/Use.java": "package p.b;\nclass Use { void f(Set s) { } }\n",
		"kids/src/p/b/SetKid.java":     "package p.b;\nclass SetKid extends Set { }\n",
		"tests/src/p/b/SetTest.java":   "package p.b;\nclass SetTest { void g(Set s) { } }\n",
	})
	edges := BuildEdges(symbols)
	count := func(edges []core.Edge, from string) (to []string) {
		for _, e := range edges {
			if e.Type == core.EdgeUsesType && strings.HasPrefix(e.From, from) {
				file, _, _ := strings.Cut(e.To, "::")
				to = append(to, file)
			}
		}
		return to
	}
	for from, want := range map[string]string{
		"lib/": "lib/src/p/b/Set.java", "android/": "android/lib/src/p/b/Set.java",
		"tests/": "android/lib/src/p/b/Set.java lib/src/p/b/Set.java",
	} {
		got := count(edges, from)
		sort.Strings(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%s uses %v, want %s", from, got, want)
		}
	}
	id := func(file, name string) string {
		for _, s := range symbols {
			if s.FilePath == file && s.Name == name {
				return s.ID
			}
		}
		t.Fatalf("no %s in %s", name, file)
		return ""
	}
	found := core.Edge{From: id("tests/src/p/b/SetTest.java", "g"), To: id("lib/src/p/b/Set.java", "Set"),
		Type: core.EdgeUsesType, Confidence: 0.94, Source: core.EvidenceSourceNative}
	if got := count(mergeEdges(edges, []core.Edge{found}), "tests/"); strings.Join(got, " ") != "lib/src/p/b/Set.java" {
		t.Errorf("with the compiler's answer the test uses %v", got)
	}
	parents := func(edges []core.Edge) int {
		n := 0
		for _, e := range edges {
			if e.Type == core.EdgeExtends && strings.HasPrefix(e.From, "kids/") {
				n++
			}
		}
		return n
	}
	parent := found
	parent.From, parent.Type = id("kids/src/p/b/SetKid.java", "SetKid"), core.EdgeExtends
	if before, after := parents(edges), parents(mergeEdges(edges, []core.Edge{parent})); before != 2 || after != 1 {
		t.Errorf("the heir has %d parents, %d with the compiler's answer; want 2 and 1", before, after)
	}
}

// TestKotlinSignatureMeansTheTypeNamed: the same for Kotlin; where the file
// does not say which, every class of the name that it can see stays possible.
func TestKotlinSignatureMeansTheTypeNamed(t *testing.T) {
	edges := BuildEdges(javaSymbols(t, map[string]string{
		"lib/src/main/kotlin/p/b/Rule.kt": "package p.b\nclass Rule\n",
		"lib/src/main/kotlin/p/a/Rule.kt": "package p.a\nclass Rule\n",
		"lib/src/main/kotlin/p/a/Lib.kt":  "package p.a\nimport org.other.Rule\nfun lib(r: Rule) {}\n",
		"lib/src/main/kotlin/p/a/Own.kt":  "package p.a\nimport p.b.Rule\nfun own(r: Rule) {}\n",
		"lib/src/main/kotlin/p/a/As.kt":   "package p.a\nimport org.other.Rule as Theirs\nimport p.b.Rule as Second\nfun mine(r: Rule) {}\nfun theirs(r: Theirs) {}\nfun second(r: Second) {}\nclass Kid : Second()\nclass Alien : Theirs()\n",
		"lib/src/main/kotlin/p/c/Rule.kt": "package p.c\nimport p.b.Rule\nclass Rule { val inner: Rule = Rule() }\n",
		"lib/src/main/kotlin/p/a/Gen.kt":  "package p.a\ninline fun <reified Rule : Any> gen(r: Rule) {}\n",
	}))
	sameLinks(t, "uses", javaLinks(edges, core.EdgeUsesType), []string{"a:own -> b:Rule", "a:mine -> a:Rule", "a:second -> b:Rule", "a:Kid -> b:Rule", "c:Rule.inner -> b:Rule"})
	sameLinks(t, "parents", javaLinks(edges, core.EdgeExtends), []string{"a:Kid -> b:Rule"})
	for _, e := range edges {
		if e.Type == core.EdgeImports && strings.Contains(e.To, "@") {
			t.Errorf("an import %s", e.To)
		}
	}
}

func TestJavaNamesIn(t *testing.T) {
	for sig, want := range map[string]string{
		"void f(a.b.Outer.Inner x, List<? extends Foo> y, Bar... z)": "a.b.Outer a.b.Outer.Inner List Foo Bar",
		"Outer<A1, Map<K1, V1>>.Inner<Z1>.Last f()":                  "Outer A1 Map K1 V1 Outer.Inner Z1 Outer.Inner.Last",
		"T f(int a)":            "",
		"Mode mode = Mode.FAST": "Mode Mode Mode.FAST",
	} {
		if got := strings.Join(javaNamesIn(sig), " "); got != want {
			t.Errorf("%s:\n got  %s\n want %s", sig, got, want)
		}
	}
}
