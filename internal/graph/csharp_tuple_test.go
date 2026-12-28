package graph

import "testing"

func TestCSharpParamsPastATupleResult(t *testing.T) {
	for decl, want := range map[string]string{
		"public (int a, int b) Pair(int x) { return (x, x); }":            "int x",
		"public async Task<(int a, int b)> Pair(int x) => await F(x);":    "int x",
		"(int, int)? Pair(int x);":                                        "int x",
		"(int, int)[] Pair((int, int) x, int y);":                         "(int, int) x, int y",
		"Dictionary<(int, int), (int, string)> Pair<T>(T x) where T : C;": "T x",
		"void F(int x) where T : IFoo<(int, int)> { G(1); }":              "int x",
		"A(int x) : base(x) { }":                                          "int x",
		"record R(int X);":                                                "int X",
		"(int a, int b) P { get { return F(1); } }":                       "",
		"(int a, int b) P => F(1);":                                       "",
		"(int a, int b) Pair() { return F(1); }":                          "",
	} {
		if got := tsDeclParams("csharp", decl); got != want {
			t.Errorf("%s: %q, want %q", decl, got, want)
		}
	}
}
