package manifest

import (
	"os"
	"testing"
)

func TestAssemblyPublicTypes(t *testing.T) {
	_, dlls := NuGetAssemblies("microsoft.codeanalysis.common", "")
	var dll string
	for _, d := range dlls {
		if st, err := os.Stat(d); err == nil && st.Size() > 1<<20 {
			dll = d
			break
		}
	}
	if dll == "" {
		t.Skip("Microsoft.CodeAnalysis.Common is not in the NuGet packages folder")
	}
	types, err := AssemblyPublicTypes(dll)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, ty := range types {
		have[ty.Namespace+"."+ty.Name] = true
	}
	for _, want := range []string{"Microsoft.CodeAnalysis.SyntaxTree", "Microsoft.CodeAnalysis.Text.SourceText",
		"Microsoft.CodeAnalysis.Compilation", "Microsoft.CodeAnalysis.SyntaxList"} {
		if !have[want] {
			t.Errorf("%s not read from %s (%d types)", want, dll, len(types))
		}
	}
	if len(types) < 200 {
		t.Errorf("only %d public types", len(types))
	}
	if _, err := assemblyPublicTypes([]byte("not a dll")); err == nil {
		t.Error("garbage parsed")
	}
}

func TestCompareLooseVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"4.11.0", "4.9.0", 1}, {"1.0.0-beta", "1.0.0", -1}, {"2.0", "2.0", 0}} {
		if got := compareLooseVersions(c.a, c.b); got != c.want {
			t.Errorf("compare(%s, %s) = %d", c.a, c.b, got)
		}
	}
}
