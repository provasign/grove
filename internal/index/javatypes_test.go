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
