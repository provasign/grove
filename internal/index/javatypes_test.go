package index

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/store"
)

// typeEdges lists the type uses, supertypes and overrides an index holds.
func typeEdges(t *testing.T, st *store.Store) []string {
	t.Helper()
	edges, err := st.AllEdges(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	short := func(id string) string {
		id, _, _ = strings.Cut(id, "@")
		return id[strings.LastIndexByte(id, '/')+1:]
	}
	var out []string
	for _, e := range edges {
		switch e.Type {
		case core.EdgeUsesType, core.EdgeExtends, core.EdgeImplements:
			out = append(out, fmt.Sprintf("%s %s %s %.2f %s", short(e.From), e.Type, short(e.To), e.Confidence, e.Source))
		}
	}
	sort.Strings(out)
	return out
}

func difference(a, b []string) (only []string) {
	have := map[string]bool{}
	for _, x := range b {
		have[x] = true
	}
	for _, x := range a {
		if !have[x] {
			only = append(only, x)
		}
	}
	return only
}

// Which type a name stands for follows the language's rules, and an index
// brought up to date holds the same as one made from nothing.
//
// jackson-databind 6722f3ff4888 -> 24d33f0a141c added a test with a nested
// interface Id. The repository had one more type of that name elsewhere, so
// "the only one there is" had held for it in every file that wrote
// JsonTypeInfo.Id, a library type; those files were not looked at again, and
// the update kept 71 edges a full index did not make.
func TestJavaTypeNamesResolveByScope(t *testing.T) {
	files := map[string]string{
		"src/main/java/a/Base.java": "package a;\npublic class Base {\n  public static class Shared {}\n  public enum Kind { ONE }\n}\n",
		"src/main/java/b/Mid.java":  "package b;\nimport a.Base;\npublic class Mid extends Base { }\n",
		"src/main/java/c/Leaf.java": "package c;\nimport b.Mid;\npublic class Leaf extends Mid {\n  void inherited(Shared s) {}\n  Object constant() { return Kind.ONE; }\n}\n",
		"src/main/java/d/Lib.java": "package d;\nimport java.util.Map;\nimport java.util.Locale;\npublic class Lib {\n" +
			"  void map(Map<String, String> m) {}\n  void entry(Map.Entry<String, String> e) {}\n  Object builder() { return new Locale.Builder(); }\n  <V> V generic(V v) { return v; }\n}\n",
		"src/main/java/e/One.java": "package e;\npublic class One {\n  static class Builder {}\n  static class V {}\n  static class Entry {}\n" +
			"  Builder own() { return new Builder(); }\n}\n",
		"src/main/java/f/Named.java":  "package f;\nimport e2.Outer;\nimport e2.Outer.Deep;\nimport g.*;\npublic class Named {\n  void qualified(Outer.Inner i) {}\n  void imported(Deep d) {}\n  void whole(a.Base.Shared s) {}\n  void wildcard(Wild w) {}\n}\n",
		"src/main/java/e2/Outer.java": "package e2;\npublic class Outer {\n  public static class Inner {}\n  public static class Deep {}\n}\n",
		"src/main/java/g/Wild.java":   "package g;\npublic class Wild {}\n",
		"src/test/java/a/BaseT.java":  "package a;\npublic class BaseT {\n  void samePackage(Base b) {}\n}\n",
		"src/main/java/h/Away.java":   "package h;\npublic class Away {\n  void unknown(Wild w) {}\n}\n",
	}
	files["src/main/java/w/Taken.java"] = "package w;\npublic class Taken {}\n"
	files["src/main/java/w/Heir.java"] = "package w;\npublic class Heir extends b.Mid {\n  void shadowed(Taken t) {}\n}\n"
	for i := range 16 { // the edits below stay a small part of the repository
		files[fmt.Sprintf("src/main/java/u%d/X.java", i)] = fmt.Sprintf("package u%d;\npublic class X { public int n() { return 3; } }\n", i)
	}
	root := t.TempDir()
	writeFiles(t, root, files)
	_, diags, st := compilerIndex(t, root)
	skipUnless(t, diags, "javac attributed")
	facts := typeEdges(t, st)
	st.Close()
	all := "\n" + strings.Join(facts, "\n") + "\n"
	for _, want := range []string{
		"Leaf.java::Leaf.inherited uses-type Base.java::Base.Shared ",
		"Leaf.java::Leaf.constant uses-type Base.java::Base.Kind ",
		"One.java::One.own uses-type One.java::One.Builder ",
		"Named.java::Named.qualified uses-type Outer.java::Outer.Inner ",
		"Named.java::Named.imported uses-type Outer.java::Outer.Deep ",
		"Named.java::Named.whole uses-type Base.java::Base.Shared ",
		"Named.java::Named.wildcard uses-type Wild.java::Wild ",
		"BaseT.java::BaseT.samePackage uses-type Base.java::Base ",
	} {
		if !strings.Contains(all, "\n"+want) {
			t.Errorf("missing: %s", want)
		}
	}
	for _, f := range facts {
		if strings.Contains(f, "Lib.java::") || strings.Contains(f, "Away.java::Away.unknown uses-type") {
			t.Errorf("a name that is not a type of this project here: %s", f)
		}
	}

	full := func() []string {
		t.Helper()
		other := t.TempDir()
		if err := os.CopyFS(other, os.DirFS(root)); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(other, ".grove")); err != nil {
			t.Fatal(err)
		}
		_, _, st := compilerIndex(t, other)
		defer st.Close()
		return typeEdges(t, st)
	}
	for _, edit := range []struct {
		what  string
		files map[string]string
		want  string // an edge the edit brings
	}{
		{"a second type of a name used elsewhere for a library's", map[string]string{
			"src/test/java/z/NewTest.java": "package z;\npublic class NewTest {\n  interface Entry {}\n  interface Map {}\n  static class Builder {}\n  void own(Entry e) {}\n}\n"},
			"NewTest.java::NewTest.own uses-type NewTest.java::NewTest.Entry "},
		{"a class inherited from two packages away gets a member type", map[string]string{
			"src/main/java/c/Other.java": "package c;\npublic class Other extends b.Mid {\n  void late(Added a) {}\n}\n",
			"src/main/java/a/Base.java":  "package a;\npublic class Base {\n  public static class Shared {}\n  public static class Added {}\n  public enum Kind { ONE }\n}\n"},
			"Other.java::Other.late uses-type Base.java::Base.Added "},
		{"the member type is renamed", map[string]string{
			"src/main/java/a/Base.java": "package a;\npublic class Base {\n  public static class Shared2 {}\n  public static class Added {}\n  public enum Kind { ONE }\n}\n"}, ""},
		// Heir names neither Base nor its package, and no edge of its led
		// there: only the line of inheritance does.
		{"an inherited type takes a name from the package", map[string]string{
			"src/main/java/a/Base.java": "package a;\npublic class Base {\n  public static class Shared2 {}\n  public static class Taken {}\n  public enum Kind { ONE }\n}\n"},
			"Heir.java::Heir.shadowed uses-type Base.java::Base.Taken "},
		{"a class in between changes what it extends, on a line of its own", map[string]string{
			"src/main/java/b/Mid.java": "package b;\npublic class Mid\n    extends e2.Outer { }\n"},
			"Mid.java::Mid extends Outer.java::Outer "},
		{"and back", map[string]string{
			"src/main/java/b/Mid.java": "package b;\npublic class Mid\n    extends a.Base { }\n"},
			"Leaf.java::Leaf.constant uses-type Base.java::Base.Kind "},
		{"a package gets a type of a name imported on demand", map[string]string{
			"src/main/java/f/Wild.java": "package f;\nclass Wild {}\n"},
			"Named.java::Named.wildcard uses-type Wild.java::Wild "},
	} {
		writeFiles(t, root, edit.files)
		_, diags, st := compilerIndex(t, root)
		inc := typeEdges(t, st)
		st.Close()
		if notes := strings.Join(diags, "\n"); !strings.Contains(notes, "affected package dir") {
			t.Errorf("%s: not an incremental pass:\n%s", edit.what, notes)
		}
		want := full()
		if a, b := difference(want, inc), difference(inc, want); len(a)+len(b) > 0 {
			t.Errorf("%s:\nmissing: %v\nextra: %v", edit.what, a, b)
		}
		if edit.want != "" && !strings.Contains("\n"+strings.Join(inc, "\n"), "\n"+edit.want) {
			t.Errorf("%s: no edge %s", edit.what, edit.want)
		}
	}

	// A change inside a method is nobody else's business.
	writeFiles(t, root, map[string]string{"src/main/java/b/Mid.java": "package b;\npublic class Mid\n    extends a.Base { static { System.gc(); } }\n"})
	_, diags, st = compilerIndex(t, root)
	st.Close()
	if notes := strings.Join(diags, "\n"); !strings.Contains(notes, "scoped to 1 affected package dir") {
		t.Errorf("an edit without a changed declaration:\n%s", notes)
	}
}

// Two modules declare one class. Which is meant stands in the build file of
// the module that uses it; the alphabet used to say. And the module whose
// copy comes second was compiled without everything it depends on, so its
// calls into other modules were missing.
func TestJavaClassInTwoModules(t *testing.T) {
	t.Setenv("GROVE_MAVEN_ARGS", "-o")
	pom := func(name string, deps ...string) string {
		out := "<project><modelVersion>4.0.0</modelVersion><parent><groupId>g</groupId><artifactId>top</artifactId><version>1</version></parent><artifactId>" + name + "</artifactId><dependencies>"
		for _, d := range deps {
			out += "<dependency><groupId>g</groupId><artifactId>" + d + "</artifactId><version>1</version></dependency>"
		}
		return out + "</dependencies></project>"
	}
	const x = "package p;\npublic class X {\n  public int run() { return q.Base.base(); }\n}\n"
	user := func(name string) string {
		return "package " + name + ";\nimport p.X;\npublic class " + strings.ToUpper(name) + " {\n  int use(X x) { return x.run(); }\n}\n"
	}
	root := t.TempDir()
	files := map[string]string{
		"pom.xml":                        "<project><modelVersion>4.0.0</modelVersion><groupId>g</groupId><artifactId>top</artifactId><version>1</version><packaging>pom</packaging><modules><module>alpha</module><module>beta</module><module>base</module><module>ua</module><module>ub</module><module>api</module><module>uc</module></modules></project>",
		"alpha/pom.xml":                  pom("alpha", "base"),
		"beta/pom.xml":                   pom("beta", "base"),
		"base/pom.xml":                   pom("base"),
		"ua/pom.xml":                     pom("ua", "alpha"),
		"ub/pom.xml":                     pom("ub", "beta"),
		"api/pom.xml":                    pom("api", "beta"),
		"uc/pom.xml":                     pom("uc", "api"),
		"base/src/main/java/q/Base.java": "package q;\npublic class Base {\n  public static int base() { return 1; }\n}\n",
		"alpha/src/main/java/p/X.java":   x,
		"beta/src/main/java/p/X.java":    x,
		"ua/src/main/java/ua/UA.java":    user("ua"),
		"ub/src/main/java/ub/UB.java":    user("ub"),
		"uc/src/main/java/uc/UC.java":    user("uc"),
	}
	for i := range 12 {
		files[fmt.Sprintf("base/src/main/java/u%d/Y.java", i)] = fmt.Sprintf("package u%d;\npublic class Y {}\n", i)
	}
	writeFiles(t, root, files)
	facts := func() (string, string) {
		t.Helper()
		_, diags, st := compilerIndex(t, root)
		defer st.Close()
		skipUnless(t, diags, "javac attributed")
		edges, err := st.AllEdges(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range edges {
			if e.Type == core.EdgeCalls || e.Type == core.EdgeUsesType {
				from, _, _ := strings.Cut(e.From, "@")
				to, _, _ := strings.Cut(e.To, "@")
				out = append(out, fmt.Sprintf("%s %s %s %s", from, e.Type, to, e.Source))
			}
		}
		sort.Strings(out)
		return strings.Join(out, "\n"), strings.Join(diags, "\n")
	}
	check := func(got string) {
		t.Helper()
		for user, copy := range map[string]string{"ua/src/main/java/ua/UA.java::UA": "alpha", "ub/src/main/java/ub/UB.java::UB": "beta", "uc/src/main/java/uc/UC.java::UC": "beta"} {
			for _, want := range []string{" calls " + copy + "/src/main/java/p/X.java::X.run native", " uses-type " + copy + "/src/main/java/p/X.java::X native"} {
				if !strings.Contains(got, user+".use"+want) {
					t.Errorf("missing: %s.use%s", user, want)
				}
			}
			if other := map[string]string{"alpha": "beta", "beta": "alpha"}[copy]; strings.Contains(got, user+".use calls "+other) || strings.Contains(got, user+".use uses-type "+other) {
				t.Errorf("%s is linked to the copy in %s", user, other)
			}
		}
		for _, copy := range []string{"alpha", "beta"} {
			if want := copy + "/src/main/java/p/X.java::X.run calls base/src/main/java/q/Base.java::Base.base native"; !strings.Contains(got, want) {
				t.Errorf("missing: %s", want)
			}
		}
	}
	first, _ := facts()
	check(first)
	writeFiles(t, root, map[string]string{"beta/src/main/java/p/X.java": strings.Replace(x, "public int run()", "public int more() { return 2; }\n  public int run()", 1)})
	updated, notes := facts()
	if !strings.Contains(notes, "affected package dir") {
		t.Errorf("not an incremental pass:\n%s", notes)
	}
	check(updated)
	if err := os.RemoveAll(filepath.Join(root, ".grove")); err != nil {
		t.Fatal(err)
	}
	if fresh, _ := facts(); fresh != updated {
		t.Errorf("updated index:\n%s\n\nfull index:\n%s", updated, fresh)
	}
	// Another dependency, no Java file changed.
	writeFiles(t, root, map[string]string{"ub/pom.xml": pom("ub", "alpha")})
	if moved, notes := facts(); !strings.Contains(moved, "UB.use calls alpha/") || strings.Contains(moved, "UB.use calls beta/") || !strings.Contains(moved, "UB.use uses-type alpha/") {
		t.Errorf("after the change of a pom.xml:\n%s\n%s", moved, notes)
	}
}

// Without build files the nearest copy is meant, and of two equally near ones
// none: the call stays a guess by name, which a change to either copy shows.
func TestJavaClassTwiceWithoutBuildFiles(t *testing.T) {
	const x = "package p;\npublic class X {\n  public int run() { return q.Base.base(); }\n}\n"
	user := func(name string) string {
		return "package " + name + ";\nimport p.X;\npublic class " + strings.ToUpper(name) + " {\n  int use(X x) { return x.run(); }\n}\n"
	}
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"one/lib/src/p/X.java":     x,
		"two/lib/src/p/X.java":     x,
		"one/app/src/ua/UA.java":   user("ua"),
		"two/app/src/ub/UB.java":   user("ub"),
		"other/app/src/uc/UC.java": user("uc"),
		"base/src/q/Base.java":     "package q;\npublic class Base {\n  public static int base() { return 1; }\n}\n",
	})
	_, diags, st := compilerIndex(t, root)
	defer st.Close()
	skipUnless(t, diags, "javac attributed")
	edges, err := st.AllEdges(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, e := range edges {
		if e.Type == core.EdgeCalls {
			from, _, _ := strings.Cut(e.From, "@")
			to, _, _ := strings.Cut(e.To, "::")
			from = from[strings.LastIndexByte(from, ':')+1:]
			if strings.HasPrefix(from, "X.") {
				from = e.From[:3]
			}
			got[from] = append(got[from], to+" "+string(e.Source))
		}
	}
	for _, list := range got {
		sort.Strings(list)
	}
	for from, want := range map[string]string{
		"UA.use": "one/lib/src/p/X.java native", "UB.use": "two/lib/src/p/X.java native",
		"one": "base/src/q/Base.java native", "two": "base/src/q/Base.java native",
	} {
		if strings.Join(got[from], ", ") != want {
			t.Errorf("%s calls %v, want %s", from, got[from], want)
		}
	}
	if len(got["UC.use"]) != 2 || strings.Contains(strings.Join(got["UC.use"], " "), "native") {
		t.Errorf("UC.use calls %v, want a guess at each copy", got["UC.use"])
	}
}
