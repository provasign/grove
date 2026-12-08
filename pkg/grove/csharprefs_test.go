package grove

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/provasign/grove/internal/manifest"
)

// With the project's NuGet packages restored, a type named through one of
// several namespace usings is recorded under the namespace whose assembly
// declares it, and attributed to that package; a platform type beside a
// single library namespace is no reference to the library.
func TestCSharpUsingsResolvedByAssemblies(t *testing.T) {
	if dir, _ := manifest.NuGetAssemblies("Microsoft.CodeAnalysis.CSharp", "4.11.0"); dir == "" {
		t.Skip("Microsoft.CodeAnalysis.CSharp 4.11.0 is not in the NuGet packages folder")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"App.csproj": `<Project Sdk="Microsoft.NET.Sdk">
  <ItemGroup>
    <PackageReference Include="Microsoft.CodeAnalysis.Common" Version="4.11.0" />
    <PackageReference Include="Microsoft.CodeAnalysis.CSharp" Version="4.11.0" />
  </ItemGroup>
</Project>
`,
		"Runner.cs": `using System;
using Microsoft.CodeAnalysis;
using Microsoft.CodeAnalysis.Text;
using Microsoft.CodeAnalysis.CSharp;
using MyApp.Models;

namespace MyApp
{
    public class Runner
    {
        public void Run()
        {
            var text = SourceText.From("x");
            var tree = CSharpSyntaxTree.ParseText(text);
            Console.WriteLine("x");
            Widget.Make();
        }
    }
}
`,
		"Single.cs": `using System;
using Microsoft.CodeAnalysis.Text;

namespace MyApp
{
    public class Single
    {
        public void Go()
        {
            Console.WriteLine("y");
            SourceText.From("y");
        }
    }
}
`,
		"Models/Widget.cs": "namespace MyApp.Models\n{\n    public class Widget\n    {\n        public static Widget Make() { return new Widget(); }\n    }\n}\n",
	})
	indexRepo(t, root)
	r, err := OpenReader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	refs, err := r.AllExternalRefs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, x := range refs {
		got[x.File+" "+x.Key] = true
	}
	for _, want := range []string{
		"Runner.cs cs:Microsoft.CodeAnalysis.Text#SourceText.From",
		"Runner.cs cs:Microsoft.CodeAnalysis.CSharp#CSharpSyntaxTree.ParseText",
		"Runner.cs cs:MyApp.Models#Widget.Make",
		"Single.cs cs:Microsoft.CodeAnalysis.Text#SourceText.From",
	} {
		if !got[want] {
			t.Errorf("missing %s; have %v", want, got)
		}
	}
	for _, bad := range []string{"Single.cs cs:Microsoft.CodeAnalysis.Text#Console.WriteLine"} {
		if got[bad] {
			t.Errorf("recorded %s", bad)
		}
	}
	d, ok := DependencyOf(root, ResolvedDependencies(root), "Runner.cs", "cs:Microsoft.CodeAnalysis.Text#SourceText.From")
	if !ok || d.Name != "Microsoft.CodeAnalysis.Common" || d.Version != "4.11.0" {
		t.Errorf("attribution = %+v %v", d, ok)
	}
}

// Packages restored after the first index re-run the C# pass with no file
// in the repository changed.
func TestCSharpRecordFollowsRestore(t *testing.T) {
	real := manifest.NuGetPackagesDir()
	if dir, _ := manifest.NuGetAssemblies("Microsoft.CodeAnalysis.Common", "4.11.0"); dir == "" {
		t.Skip("Microsoft.CodeAnalysis.Common 4.11.0 is not in the NuGet packages folder")
	}
	empty := t.TempDir()
	t.Setenv("NUGET_PACKAGES", empty)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	writeTree(t, root, map[string]string{
		"App.csproj": "<Project Sdk=\"Microsoft.NET.Sdk\"><ItemGroup><PackageReference Include=\"Microsoft.CodeAnalysis.Common\" Version=\"4.11.0\" /></ItemGroup></Project>\n",
		"Runner.cs":  "using Microsoft.CodeAnalysis;\nusing Microsoft.CodeAnalysis.Text;\n\nnamespace MyApp\n{\n    public class Runner\n    {\n        public void Run() { SourceText.From(\"x\"); }\n    }\n}\n",
	})
	keys := func() map[string]bool {
		r, err := OpenReader(root)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		refs, err := r.AllExternalRefs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, x := range refs {
			out[x.Key] = true
		}
		return out
	}
	indexRepo(t, root)
	if k := keys(); k["cs:Microsoft.CodeAnalysis.Text#SourceText.From"] {
		t.Fatalf("recorded before the package was restored: %v", k)
	}
	pkg := filepath.Join(empty, "microsoft.codeanalysis.common")
	if err := os.Symlink(filepath.Join(real, "microsoft.codeanalysis.common"), pkg); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	indexRepo(t, root)
	if k := keys(); !k["cs:Microsoft.CodeAnalysis.Text#SourceText.From"] {
		t.Errorf("not recorded after restore: %v", k)
	}
}
