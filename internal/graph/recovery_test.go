package graph

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/parser"
)

// localFunctionNames reads a body once. It has to say what asking for each
// name by itself said.
func TestLocalFunctionNames(t *testing.T) {
	perName := map[string]string{
		"typescript": `(?m)^\s*(?:(?:async\s+)?function\*?\s+NAME\s*\(|(?:const|let|var)\s+NAME\s*=)`,
		"python":     `(?m)^\s*(?:async\s+)?def\s+NAME\s*\(`,
		"go":         `(?m)^\s*NAME\s*:=\s*func\b`,
		"rust":       `(?m)^\s*fn\s+NAME\s*[(<]`,
	}
	bodies := map[string]string{
		"typescript": "function outer() {\n  function run(a) {}\n  async function* gen () {}\n  const $x = 1, y = 2;\n  let plain;\n  var typed: T = f;\n  if (a) { const inline = 1 }\n\n\n  const é = () => 1;\n  function<T>(x) {}\n}",
		"python":     "def outer():\n    def run(a):\n        pass\n    async def go_on (b): pass\n    x = lambda: 1\n    definitely(1)\n",
		"go":         "func outer() {\n\trun := func(a int) {}\n\tx := functional()\n\ta, b := func() {}, 1\n\tif y := func() {}; true {\n\t}\n\tz:=func(){}\n}",
		"rust":       "fn outer() {\n    fn run(a: i32) {}\n    fn generic<T>(t: T) {}\n    let c = |x| x;\n    pub fn no(x: i32) {}\n}",
	}
	word := regexp.MustCompile(`[^\s(){}<>:=,;]+`)
	for language, body := range bodies {
		got := localFunctionNames(&core.SymbolRecord{Language: language}, body)
		_, rest, _ := strings.Cut(body, "\n")
		for _, name := range word.FindAllString(body, -1) {
			want := regexp.MustCompile(strings.ReplaceAll(perName[language], "NAME", regexp.QuoteMeta(name))).MatchString(rest)
			if got[name] != want {
				t.Errorf("%s: %q declared inside: %v, want %v", language, name, got[name], want)
			}
		}
	}
	if len(localFunctionNames(&core.SymbolRecord{Language: "go"}, "one line")) != 0 {
		t.Error("a body of one line declares something")
	}
}

func TestPatternFromABadName(t *testing.T) {
	re := localFnRes.get(`\b` + regexp.QuoteMeta("donn\xe9") + `\(`)
	if !re.MatchString("donn�(1)") || re.MatchString("donna(1)") {
		t.Error("the replaced byte does not match itself")
	}
	c := &regexpCache{m: map[string]*regexp.Regexp{}}
	for i := 0; i < regexpCacheMax+10; i++ {
		c.get(fmt.Sprint(i))
	}
	if len(c.m) > regexpCacheMax {
		t.Errorf("%d patterns kept", len(c.m))
	}
}

// Generated code: one function of many calls, one class of many methods.
// Each took time by the square of its size (41 seconds for the first).
func TestLargeGeneratedFiles(t *testing.T) {
	repeat := func(n int, line string) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteString(strings.ReplaceAll(line, "#", fmt.Sprint(i)))
		}
		return b.String()
	}
	for name, src := range map[string]string{
		"a.go":   "package a\n\nfunc init() {\n" + repeat(16000, "\treg#(x.y#)\n") + "}\n",
		"A.cs":   "namespace X;\nclass A {\n" + repeat(4000, " int M#(int a) { return M#(a); }\n") + "}\n",
		"a.cpp":  "class A {\n" + repeat(4000, " int m#(int a) { return m#(a); }\n") + "};\n",
		"a.php":  "<?php\nclass A {\n" + repeat(4000, " function m#($a) { return $this->m#($a); }\n") + "}\n",
		"A.java": "class A {\n" + repeat(4000, " int m#(int a) { return m#(a); }\n") + "}\n",
		"t.js":   "module.exports = {\n" + repeat(4000, " k#: { a: #, b: function(x) { return x.y(#); } },\n") + "};\n",
	} {
		symbols, err := parser.NewEngine().ExtractContent(name, []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		began := time.Now()
		New().ReplaceWithEdges(symbols, nil, 1)
		// Well under a second each; it was 2 to 40.
		if took := time.Since(began); took > 1500*time.Millisecond && !raceEnabled {
			t.Errorf("%s: %s", name, took)
		}
	}
}

// The baseline holds the marker records, and the graph's own edges do not.
func TestBaselineHoldsMarkers(t *testing.T) {
	symbols := []core.SymbolRecord{{ID: "a.py::f@1", FilePath: "a.py", Name: "f"}, {ID: "a.py::g@1", FilePath: "a.py", Name: "g"}}
	edges := []core.Edge{
		{From: "a.py::f@1", To: "a.py::f@1", Type: core.EdgeExternalRef, Confidence: 0.6, Lines: "py:requests#get@4:2"},
		{From: "a.py::f@1", To: "a.py::g@1", Type: core.EdgeCalls, Confidence: 0.95},
		{From: "a.py::g@1", To: "a.py::f@1", Type: core.EdgeCalls, Confidence: 0.5},
	}
	g := New()
	g.ReplaceWithStoredEdges(symbols, edges, 1)
	check := func(calls int) {
		t.Helper()
		_, all := g.BaselineRef()
		_, own := g.Snapshot()
		if len(own) != calls || len(all) != calls+1 || slices.ContainsFunc(own, func(e core.Edge) bool { return core.IsMarkerEdge(e.Type) }) {
			t.Errorf("edges %v\nbaseline %v", own, all)
		}
		if last := all[len(all)-1]; last.Type != core.EdgeExternalRef || last.Lines != "py:requests#get@4:2" {
			t.Errorf("marker: %+v", last)
		}
		if snap := g.EdgesSnapshot(); !slices.Equal(snap, all) {
			t.Errorf("snapshot %v\nbaseline %v", snap, all)
		}
	}
	check(2)
	if n := g.DropBelowConfidence(0.9); n != 1 {
		t.Errorf("dropped %d", n)
	}
	check(1)
}

// w.Header() on an http.ResponseWriter: the checker resolved the call to the
// library's interface, which mockWriter fulfils. The name-matched guess for
// the same pair is dropped as resolved elsewhere; the edge the two records
// make is not.
func TestDispatchEdgeOutlivesTheGuess(t *testing.T) {
	const caller, target = "a_test.go::TestCookie@1", "b_test.go::mockWriter.Header@1"
	markers := []core.Edge{
		{From: caller, To: caller, Type: core.EdgeExternalIfaceCall, Source: core.EvidenceSourceNative, Confidence: 0.99, Lines: "net/http.ResponseWriter.Header@12:4"},
		{From: target, To: target, Type: core.EdgeExternalContract, Source: core.EvidenceSourceNative, Confidence: 0.99, Lines: "net/http.ResponseWriter"},
	}
	guess := core.Edge{From: caller, To: target, Type: core.EdgeCalls, Source: core.EvidenceSourceASTKit, Confidence: 0.8, Lines: "12:4"}
	dispatch := func(base []core.Edge) []core.Edge {
		var out []core.Edge
		for _, e := range mergeEdges(base, markers) {
			if e.Type == core.EdgeCalls {
				out = append(out, e)
			}
		}
		return out
	}
	without, with := dispatch(nil), dispatch([]core.Edge{guess})
	if len(without) != 1 || without[0].Reason != core.ReasonDispatch {
		t.Fatalf("the fixture makes no dispatch edge: %v", without)
	}
	if !slices.Equal(with, without) {
		t.Errorf("with a guess %v, without %v", with, without)
	}
}
