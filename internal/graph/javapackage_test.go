package graph

import (
	"fmt"
	"maps"
	"sort"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
)

func edgeRows(edges []core.Edge) string {
	var out []string
	for _, e := range edges {
		out = append(out, fmt.Sprint(e.From, " ", e.To, " ", e.Type, " ", e.Source, " ", e.Confidence))
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// TestJavaPackageElsewhereThanItsFolder: Elasticsearch generates classes of
// org.elasticsearch.compute into org/elasticsearch/xpack/compute. What the
// file declares counts, for the class and for those that use it.
func TestJavaPackageElsewhereThanItsFolder(t *testing.T) {
	files := map[string]string{
		"src/main/java/p/b/Builder.java":            "package p.b;\nabstract class Builder { Builder() { } }\n",
		"src/main/java/p/x/b/Builder.java":          "package p.x.b;\nclass Builder { }\n",
		"src/main/java/p/x/b/Next.java":             "package p.x.b;\nclass Next extends Builder { void no(ForInt f) { } }\n",
		"src/main/generated-src/p/x/b/ForInt.java":  "/*\n * package p.x.b;\n */\npackage p.b;\npublic class ForInt extends Builder { ForInt() { super(); } public static void make() { } }\n",
		"src/main/java/p/b/Same.java":               "package p.b;\nclass Same { void use(ForInt f) { ForInt.make(); } }\n",
		"src/main/java/p/c/Named.java":              "package p.c;\nimport p.b.ForInt;\nclass Named { void use(ForInt f) { ForInt.make(); } }\n",
		"src/main/java/p/c/All.java":                "package p.c;\nimport p.b.*;\nclass All { void use(ForInt f) { ForInt.make(); } }\n",
		"src/main/java/p/c/Wrong.java":              "package p.c;\nimport p.x.b.*;\nclass Wrong { void use(ForInt f) { } }\n",
		"src/main/java/p/c/Written.java":            "package p.c;\nclass Written { void use(p.b.ForInt f) { } }\n",
		"src/main/java/p/b/package-info.java":       "package p.b;\n",
		"src/main/resources/templates/Flat.java":    "package p.b;\nclass Flat extends Builder { }\n",
		"src/main/java/p/x/b/InnerPackageName.java": "package p.x.b;\nclass InnerPackageName { }\n",
	}
	want := []string{
		"b:ForInt -> b:Builder", "b:Next -> b:Builder", "templates:Flat -> b:Builder",
		"b:Same.use -> b:ForInt", "c:Named.use -> b:ForInt", "c:All.use -> b:ForInt", "c:Written.use -> b:ForInt",
	}
	for i := range 40 { // so that an update is one
		files[fmt.Sprintf("src/main/java/p/z/F%d.java", i)] = fmt.Sprintf("package p.z;\nclass F%d { int a() { return 1; } int b() { return a(); } }\n", i)
	}
	symbols := javaSymbols(t, files)
	edges := BuildEdges(symbols)
	sameLinks(t, "links", javaLinks(edges, core.EdgeExtends, core.EdgeUsesType), want)
	for _, e := range edges {
		if e.Type == core.EdgeExtends && strings.Contains(e.To, "p/x/b/") != strings.Contains(e.From, "Next.java") {
			t.Errorf("wrong parent: %s -> %s", e.From, e.To)
		}
		if strings.Contains(e.To, "@java-package") {
			t.Errorf("the marker of a package is not an import: %s", e.To)
		}
	}
	calls := strings.Join(javaLinks(edges, core.EdgeCalls), "\n")
	for _, c := range []string{"b:Same.use -> b:ForInt.make", "c:Named.use -> b:ForInt.make", "c:All.use -> b:ForInt.make"} {
		if !strings.Contains(calls, c) {
			t.Errorf("no call %s in\n%s", c, calls)
		}
	}

	// An update equals a new index, whichever way the package changes.
	moved := "src/main/java/p/b/ForInt.java"
	gen := "src/main/generated-src/p/x/b/ForInt.java"
	for name, edit := range map[string]func(map[string]string){
		"to the package of its folder": func(m map[string]string) { m[gen] = strings.Replace(m[gen], "\npackage p.b;", "\npackage p.x.b;", 1) },
		"to the folder of its package": func(m map[string]string) { m[moved] = m[gen]; delete(m, gen) },
		"parent gone":                  func(m map[string]string) { delete(m, "src/main/java/p/b/Builder.java") },
		"body only":                    func(m map[string]string) { m[gen] += "\n// x\n" },
	} {
		after := maps.Clone(files)
		edit(after)
		changed := map[string]bool{}
		for f, body := range after {
			changed[f] = files[f] != body
		}
		for f := range files {
			if _, still := after[f]; !still {
				changed[f] = true
			}
		}
		maps.DeleteFunc(changed, func(_ string, is bool) bool { return !is })
		next := javaSymbols(t, after)
		for _, step := range []struct {
			what     string
			from, to []core.SymbolRecord
		}{{name, symbols, next}, {name + ", and back", next, symbols}} {
			updated, meta := BuildEdgesDeltaMeta(BuildEdges(step.from), step.from, step.to, changed, nil)
			if meta == nil {
				t.Errorf("%s: the update built everything", step.what)
			}
			if got, full := edgeRows(updated), edgeRows(BuildEdges(step.to)); got != full {
				t.Errorf("%s: the update differs from a new index\n got\n%s\n want\n%s", step.what, got, full)
			}
		}
	}
}
