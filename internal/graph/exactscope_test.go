package graph

import "testing"

// TestImpactScopedExactFileBeatsPartOfAPath: a module's copy could not be
// picked when its path is the end of the other copy's (guava/ and
// android/guava/), since a scope matched any path that contains it.
func TestImpactScopedExactFileBeatsPartOfAPath(t *testing.T) {
	const source = "package p;\npublic class Base { public Object delegate() { return null; } }\n"
	symbols := javaSymbols(t, map[string]string{
		"lib/src/p/Base.java":         source,
		"android/lib/src/p/Base.java": source,
	})
	g := New()
	g.ReplaceWithStoredEdges(symbols, BuildEdges(symbols), 2)
	for _, file := range []string{"lib/src/p/Base.java", "android/lib/src/p/Base.java"} {
		r, err := g.ChangeImpactScoped("Base.delegate", file)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Declarations) != 1 || r.Declarations[0].FilePath != file {
			t.Errorf("scoped to %s: %+v", file, r.Declarations)
		}
	}
}
