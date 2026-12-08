package native

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

// The extref fixture's library (eval/testdata/extref/kotlin): Codec
// (extends Base; LIMIT, of, parse, options() and options(Options),
// handler, nested Builder), Base (name, isReady), Options (strict,
// withStrict), Handler (a SAM interface); Fluent<A extends Fluent<A>>
// (withName returns A; withNewNested returns Nested<A>, whose endNested
// returns its N), Thing extends Fluent<Thing> (build, all(): List<Options>);
// and a Kotlin file facade, ShapesKt: a factory function Shape(Int) for the
// sealed class Shape, an extension Codec.twice and property Codec.label.
var ktFixtureJar = filepath.Join("..", "..", "eval", "testdata", "extref", "kotlin", "tree", "repo", "example", "lib", "codec", "3.0", "codec-3.0.jar")

func ktRefs(t *testing.T, src string, cp *jvmClasspath, own ...string) []string {
	t.Helper()
	owned := map[string]bool{}
	for _, o := range own {
		owned[o] = true
	}
	var out []string
	for _, r := range kotlinFileRefs(src, cp, owned, nil) {
		out = append(out, fmt.Sprintf("%d %s", r.line, strings.TrimPrefix(r.key, "jvm:example.lib#")))
	}
	sort.Strings(out)
	return out
}

func wantRefs(t *testing.T, got []string, want ...string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("refs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestKotlinRefsWithClasspath(t *testing.T) {
	cp := newJVMClasspath([]string{ktFixtureJar})
	defer cp.close()
	src := `package app

import example.lib.Codec
import example.lib.Options
import example.lib.Codec.Companion as Unused
import com.app.model.User

class Service(private val codec: Codec) {
    fun strict(): Options = codec.options().withStrict(true)
    fun chained(o: Options) = codec.options(o).parse("x")
}

fun build(u: User): Int {
    val c = Codec.of("json")
    val o = c.options()
    o.strict = true
    u.name()
    return c.parse("y") + Codec.LIMIT
}
`
	wantRefs(t, ktRefs(t, src, cp, "com.app.model"),
		"8 Codec",
		"9 Options", "9 Codec.options", "9 Options.withStrict",
		"10 Options", "10 Codec.options", "10 Codec.parse", // options(o) returns Codec: chosen by arity
		"14 Codec", "14 Codec.of",
		"15 Codec.options",
		"16 Options.strict",
		"18 Codec.parse", "18 Codec.LIMIT", "18 Codec", // u.name(): User is the repository's own
	)
}

func TestKotlinRefsImportsAndReceivers(t *testing.T) {
	cp := newJVMClasspath([]string{ktFixtureJar})
	defer cp.close()
	src := `package app

import example.lib.*
import example.lib.Codec.Builder
import example.lib.Codec.Companion.LIMIT as L

@Target(Codec::class)
fun scoped(): Int {
    val c by lazy { Codec().apply { parse("a") } }
    c.also { it.name() }
    with(c) { isReady }
    val h = Handler { s -> println(s) }
    val b = Builder().named("n").build()
    b.options()
    return Codec.of("x").let { it.parse("q") }
}
`
	wantRefs(t, ktRefs(t, src, cp),
		"7 Codec",
		"9 Codec", "9 Codec.Codec", "9 Codec.parse",
		"10 Base.name",
		"11 Base.isReady",
		"12 Handler", // a SAM lambda, not a constructor
		"13 Codec.Builder", "13 Codec.Builder.Builder", "13 Codec.Builder.named", "13 Codec.Builder.build",
		"14 Codec.options",
		"15 Codec", "15 Codec.of", "15 Codec.parse",
	)
}

func TestKotlinRefsAnnotationIsNoConstructor(t *testing.T) {
	cp := newJVMClasspath([]string{ktFixtureJar})
	defer cp.close()
	src := `package app

import example.lib.Codec

@Codec.Builder(name = "x")
class A {
    @field:Codec(1)
    val x = 1
}
`
	wantRefs(t, ktRefs(t, src, cp), "5 Codec", "5 Codec.Builder", "7 Codec")
}

func TestKotlinRefsWithoutClasspath(t *testing.T) {
	// No classpath: what the imports name, and nothing for the
	// repository's own classes.
	src := `package app

import example.lib.Codec
import example.lib.encode
import app.model.User

fun f(c: Codec, u: User) {
    c.parse("x")
    Codec.of("y")
    encode(1)
    User()
}
`
	wantRefs(t, ktRefs(t, src, nil, "app.model"),
		"7 Codec",
		"8 Codec.parse",
		"9 Codec", "9 Codec.of",
		"10 encode",
	)
}

func TestKotlinLexer(t *testing.T) {
	toks := kotlinTokens("val s = \"a ${x.y(1)} $z\" /* c /* nested */ */ // c\nval `odd name` = 'c'")
	var got []string
	for _, k := range toks {
		got = append(got, k.text)
	}
	want := `val s = "" x . y ( 0 ) val odd name = ''` // numbers are one token, 0
	if strings.Join(got, " ") != want {
		t.Errorf("tokens %q, want %q", strings.Join(got, " "), want)
	}
}

func TestParseJVMClass(t *testing.T) {
	cp := newJVMClasspath([]string{ktFixtureJar})
	defer cp.close()
	c := cp.class("example/lib/Codec")
	if c == nil || c.super != "example/lib/Base" {
		t.Fatalf("Codec: %+v", c)
	}
	if owner, typ, ok := cp.member("example/lib/Codec", "name", true, 0); !ok || owner != "example/lib/Base" || typ != "java/lang/String" {
		t.Errorf("inherited name: %q %q %v", owner, typ, ok)
	}
	if _, typ, _ := cp.member("example/lib/Codec", "options", true, 1); typ != "example/lib/Codec" {
		t.Errorf("options(o) returns %q", typ)
	}
	if _, typ, _ := cp.member("example/lib/Codec", "options", true, -1); typ != "" {
		t.Errorf("options, any arity, returns %q; want unknown", typ)
	}
	if got := cp.nestedClasses("example/lib/Codec"); strings.Join(got, ",") != "Builder" {
		t.Errorf("nested %v", got)
	}
	if got := cp.packageClasses("example.lib"); strings.Join(got, ",") != "Base,Codec,Fluent,Handler,Options,Shape,ShapesKt,Square,Thing" {
		t.Errorf("package classes %v", got)
	}
}

// The native record replaces the graph's only where it differs.
func TestKotlinAnalyzerReplacesOnlyDifferingRecords(t *testing.T) {
	root := t.TempDir()
	src := "package app\n\nimport example.lib.Codec\n\nfun a() {\n    Codec.of(\"x\")\n}\n\nfun b(c: Codec) {\n    c.parse(\"y\")\n}\n"
	dir := filepath.Join(root, "src", "main", "kotlin", "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "A.kt"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	syms := []core.SymbolRecord{
		{ID: "a", FilePath: "src/main/kotlin/app/A.kt", Language: "kotlin", Name: "a", Span: core.LineRange{Start: 5, End: 7},
			Imports: []string{"example.lib.Codec"}, CallSites: []core.CallSite{{Callee: "Codec.of", Line: 6, Col: 11}}},
		{ID: "b", FilePath: "src/main/kotlin/app/B.kt", Language: "kotlin", Name: "b", Span: core.LineRange{Start: 9, End: 11},
			Imports: []string{"example.lib.Codec"}, CallSites: []core.CallSite{{Callee: "c.parse", Line: 10, Col: 7}}},
	}
	syms[1].FilePath = syms[0].FilePath
	res := kotlinAnalyzer{}.Analyze(t.Context(), Request{Root: root, Symbols: syms, Files: []string{syms[0].FilePath}})
	got := map[string]string{}
	for _, e := range res.Edges {
		got[e.From] = e.Lines
	}
	// a: the graph records Codec.of; the source pass adds the type at the
	// qualifier. b: the parameter's type and c.parse through it.
	if got["a"] != "jvm:example.lib#Codec.of@6:11,jvm:example.lib#Codec@6:5" {
		t.Errorf("a: %q", got["a"])
	}
	if got["b"] != "jvm:example.lib#Codec.parse@10:7,jvm:example.lib#Codec@9:10" {
		t.Errorf("b: %q", got["b"])
	}
}

func TestKotlinRefsGenericsCollectionsAndProject(t *testing.T) {
	cp := newJVMClasspath([]string{ktFixtureJar})
	defer cp.close()
	src := `package app

import example.lib.*

class Svc(private val api: Api) {
    fun go(t: Thing): Int {
        val c = t.withName("a").withNewNested().withSize(1).endNested().build()
        for (o in t.all()) { o.strict = true }
        t.all().forEach { it.withStrict(false) }
        val s = Shape(3)
        return c.twice("x") + api.codec().parse("y")
    }
}

fun check(e: Any) {
    when {
        e !is Codec -> return
        else -> e.name()
    }
}

fun Codec.doubled(): Int = this.parse("z")
`
	proj := &ktProject{classes: map[string]bool{"Api": true, "Svc": true},
		members: map[string]map[string]string{"Api": {"codec": "example/lib/Codec"}}}
	var got []string
	for _, r := range kotlinFileRefs(src, cp, map[string]bool{"app": true}, proj) {
		got = append(got, fmt.Sprintf("%d %s", r.line, strings.TrimPrefix(r.key, "jvm:example.lib#")))
	}
	sort.Strings(got)
	wantRefs(t, got,
		"6 Thing",
		// Thing binds Fluent's A to itself; Nested<A>.endNested returns A.
		"7 Fluent.withName", "7 Fluent.withNewNested", "7 Fluent.Nested.withSize", "7 Fluent.Nested.endNested", "7 Thing.build",
		"8 Thing.all", "8 Options.strict", // a loop over List<Options>
		"9 Thing.all", "9 Options.withStrict", // it in a collection's lambda
		"10 Shape",                   // the factory function, not the sealed class's constructor
		"11 twice", "11 Codec.parse", // an extension; through the project's own Api.codec()
		"17 Codec",
		"18 Base.name",               // smart-cast by the !is branch before it
		"22 Codec", "22 Codec.parse", // this: the extension's receiver
	)
}
