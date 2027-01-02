package index

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/graph"
	"github.com/provasign/grove/internal/native"
	"github.com/provasign/grove/internal/parser"
	"github.com/provasign/grove/internal/store"
)

// Two builds in one repository declare the same classes, as guava/ and
// android/guava/ do. Links made by name went to both: every test class
// extended both copies, and the change set of one held the other's.
func javaCopiesFixture() map[string]string {
	pom := func(artifact, parent, dep, scope string) string {
		if dep != "" {
			dep = "<dependencies><dependency><groupId>g</groupId><artifactId>" + dep + "</artifactId><scope>" + scope + "</scope></dependency></dependencies>"
		}
		return "<project><parent><groupId>g</groupId><artifactId>" + parent + "</artifactId></parent><artifactId>" + artifact + "</artifactId>" + dep + "</project>"
	}
	files := map[string]string{}
	const bench = "package q;\nimport p.Base;\npublic class Bench { String run(Base b) { return b.name(); } }\n"
	for _, at := range []string{"", "android/"} {
		files[at+"pom.xml"] = "<project><groupId>g</groupId><artifactId>parent</artifactId><modules><module>lib</module><module>kit</module><module>perf</module></modules></project>"
		files[at+"lib/pom.xml"] = pom("lib", "parent", "", "")
		files[at+"kit/pom.xml"] = pom("kit", "parent", "lib", "compile")
		files[at+"perf/pom.xml"] = pom("perf", "parent", "lib", "test")
		files[at+"perf/benchmark/q/Bench.java"] = bench
		files[at+"lib/src/p/Base.java"] = "package p;\npublic abstract class Base {\n  protected abstract Object delegate();\n  public String name() { return delegate().toString(); }\n}\n"
		files[at+"lib/src/p/Near.java"] = "package p;\npublic class Near extends Base {\n  protected Object delegate() { return this; }\n}\n"
		files[at+"kit/src/q/Uses.java"] = `package q;
import p.Base;
import p.Near;
public class Uses {
  Base made = new Base() {
    protected Object delegate() { return "x"; }
  };
  static class Kid extends Near {
    protected Object delegate() { return super.delegate(); }
  }
  String all(Base b) { return b.name() + new Near().name(); }
}
`
	}
	return files
}

func copySide(file string) string {
	if strings.HasPrefix(file, "android/") {
		return "android"
	}
	return "plain"
}

// javaLinks indexes root, as an update of prev unless it is nil, and returns
// its links between Java symbols, the blobs taken out of the IDs.
func javaLinks(t *testing.T, root string, prev *graph.CodeGraph) (map[string]bool, *graph.CodeGraph) {
	t.Helper()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var opts Options
	if prev != nil {
		opts.PrevSymbols, opts.PrevEdges = prev.Snapshot()
	}
	g, res, err := New(parser.NewEngine(), st).IndexWithOptions(t.Context(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(res.Native, "\n"); strings.Contains(notes, "timed out") {
		t.Fatalf("the Java pass did not finish, so the links say nothing:\n%s", notes)
	}
	edges, err := st.AllEdges(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, e := range edges {
		if strings.Contains(e.From, ".java::") && strings.Contains(e.To, ".java::") {
			out[string(e.Type)+" "+blobless(e.From)+" -> "+blobless(e.To)+" ["+string(e.Source)+"]"] = true
		}
	}
	return out, g
}

func blobless(id string) string {
	if i := strings.LastIndexByte(id, '@'); i >= 0 {
		rest := ""
		if h := strings.IndexByte(id[i:], '#'); h >= 0 {
			rest = id[i+h:]
		}
		return id[:i] + rest
	}
	return id
}

func wantOwnCopy(t *testing.T, links map[string]bool) {
	t.Helper()
	for l := range links {
		_, rest, _ := strings.Cut(l, " ")
		from, to, _ := strings.Cut(rest, " -> ")
		if copySide(from) != copySide(to) {
			t.Errorf("link into the other copy: %s", l)
		}
	}
}

func javaCopiesTree(t *testing.T) (string, func(rel, body string)) {
	root := t.TempDir()
	// The modules are read from the build files; Maven itself has nothing to
	// add here and is started several times for each index (minutes on a slow
	// machine, and then the Java pass ran out of its time).
	native.SetUntrusted(root, true)
	t.Cleanup(func() { native.SetUntrusted(root, false) })
	write := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if body == "" {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for rel, body := range javaCopiesFixture() {
		write(rel, body)
	}
	return root, write
}

// By name alone the links stay in their own build too, and each copy has what
// the other has.
func TestJavaLinksByNameStayOnTheirCopy(t *testing.T) {
	t.Setenv("GROVE_NATIVE", "0")
	linksStayOnTheirCopy(t, "[heuristic]")
}

func TestJavaLinksStayOnTheirCopy(t *testing.T) {
	t.Parallel()
	linksStayOnTheirCopy(t, "[native]")
}

func linksStayOnTheirCopy(t *testing.T, source string) {
	root, _ := javaCopiesTree(t)
	links, _ := javaLinks(t, root, nil)
	if source == "[native]" && !anyLink(links, source) {
		t.Skip("no Java compiler")
	}
	wantOwnCopy(t, links)
	n := 0
	for l := range links {
		if !strings.Contains(l, "android/") {
			n++
			if !links[strings.NewReplacer(" lib/", " android/lib/", " kit/", " android/kit/", " perf/", " android/perf/").Replace(l)] {
				t.Errorf("only one copy has %s", l)
			}
		}
	}
	if n < 8 {
		t.Errorf("links are missing: %v", links)
	}
	// Down to the classes of the module that overrides, and up from them.
	for _, parts := range [][]string{
		{"calls android/lib/src/p/Base.java::Base.name -> android/kit/src/q/Uses.java::"},
		{"calls android/kit/src/q/Uses.java::Uses.all -> android/lib/src/p/Base.java::Base.name"},
		{"overrides android/kit/src/q/Uses.java::Uses.<anonymous", "-> android/lib/src/p/Base.java::Base "},
		{"calls android/perf/benchmark/q/Bench.java::Bench.run -> android/lib/src/p/Base.java::Base.name"},
	} {
		if !anyLink(links, parts...) && source != "[native]" {
			t.Errorf("no link %v", parts)
		}
	}
}

func anyLink(links map[string]bool, parts ...string) bool {
next:
	for l := range links {
		for _, p := range parts {
			if !strings.Contains(l, p) {
				continue next
			}
		}
		return true
	}
	return false
}

// An updated index is the full one after each kind of change that moves a
// link from one copy to another.
func TestJavaCopiesUpdateMatchesFull(t *testing.T) {
	// One project at a time, and time enough: a pass that is cut off keeps the
	// links from before the change (and says so), which is not what this is on.
	t.Setenv("GROVE_NATIVE_TIMEOUT", "5m")
	javaCopiesUpdate(t)
}

// Without a JDK only the source pass makes links. An update kept those of the
// run before beside the new ones: a class had its old parent as well.
func TestJavaCopiesUpdateWithoutJDKMatchesFull(t *testing.T) {
	t.Setenv("GROVE_NATIVE_TIMEOUT", "5m")
	defer native.HideJDK()()
	javaCopiesUpdate(t)
}

func TestJavaCopiesUpdateByNameMatchesFull(t *testing.T) {
	t.Setenv("GROVE_NATIVE", "0")
	javaCopiesUpdate(t)
}

func javaCopiesUpdate(t *testing.T) {
	fixture := javaCopiesFixture()
	for name, edit := range map[string]func(write func(rel, body string)){
		"a body": func(write func(rel, body string)) {
			write("lib/src/p/Base.java", strings.Replace(fixture["lib/src/p/Base.java"], "return delegate()", "int x = 1; return delegate()", 1))
		},
		"a copy goes": func(write func(rel, body string)) { write("lib/src/p/Near.java", "") },
		"a copy comes": func(write func(rel, body string)) {
			write("kit/src/p/Near.java", fixture["lib/src/p/Near.java"])
		},
		"a copy leaves its package": func(write func(rel, body string)) {
			write("lib/src/p/Near.java", strings.Replace(fixture["lib/src/p/Near.java"], "package p;", "package other;", 1))
		},
		"the build file names another module": func(write func(rel, body string)) {
			write("kit/pom.xml", strings.Replace(fixture["kit/pom.xml"], "<artifactId>lib</artifactId>", "<artifactId>none</artifactId>", 1))
		},
	} {
		{
			t.Run(name, func(t *testing.T) {
				root, write := javaCopiesTree(t)
				_, before := javaLinks(t, root, nil)
				edit(write)
				updated, _ := javaLinks(t, root, before)
				if err := os.RemoveAll(filepath.Join(root, ".grove")); err != nil {
					t.Fatal(err)
				}
				full, _ := javaLinks(t, root, nil)
				for l := range full {
					if !updated[l] {
						t.Errorf("only the full index has %s", l)
					}
				}
				for l := range updated {
					if !full[l] {
						t.Errorf("only the updated index has %s", l)
					}
				}
			})
		}
	}
}
