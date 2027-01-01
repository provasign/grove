package native

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/csrefs"
	"github.com/provasign/grove/internal/manifest"
	"github.com/provasign/grove/internal/regular"
)

// csharpTypes knows which namespaces declare which top-level types: the
// repository's own C# declarations and the public types of the restored
// NuGet packages the projects use.
type csharpTypes struct {
	decl map[string]map[string]bool // namespace -> type names
}

func (t *csharpTypes) Covers(ns string) bool { return t.decl[ns] != nil }

func (t *csharpTypes) Declares(ns, name string) bool { return t.decl[ns][name] }

func (t *csharpTypes) add(ns, name string) {
	if t.decl[ns] == nil {
		t.decl[ns] = map[string]bool{}
	}
	t.decl[ns][name] = true
}

var csharpNamespaceDecl = regexp.MustCompile(`(?m)^[ \t]*namespace[ \t]+([A-Za-z_][\w.]*)`)

// newCSharpTypes builds the index; packages is how many restored NuGet
// packages contributed.
func newCSharpTypes(root string, symbols []core.SymbolRecord) (*csharpTypes, int) {
	t := &csharpTypes{decl: map[string]map[string]bool{}}
	packages := 0
	seen := map[string]bool{}
	for _, d := range manifest.ScanResolved(root) {
		if d.Ecosystem != "nuget" || seen[strings.ToLower(d.Name)+"@"+d.Version] {
			continue
		}
		seen[strings.ToLower(d.Name)+"@"+d.Version] = true
		ns := manifest.NuGetTypes(d.Name, d.Version)
		if len(ns) > 0 {
			packages++
		}
		for n, types := range ns {
			for name := range types {
				t.add(n, name)
			}
		}
	}
	// The repository's own top-level types, under the namespace declared
	// before them in their file.
	nsCache := map[string][][2]int{} // file -> (line, index into names)
	nsNames := map[string][]string{}
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "csharp" || !typeKind(s.Kind) || s.ParentSymbol != "" {
			continue
		}
		if _, ok := nsCache[s.FilePath]; !ok {
			nsCache[s.FilePath] = nil
			if b, err := regular.Read(filepath.Join(root, filepath.FromSlash(s.FilePath))); err == nil {
				src := string(b)
				for _, m := range csharpNamespaceDecl.FindAllStringSubmatchIndex(src, -1) {
					line := strings.Count(src[:m[0]], "\n") + 1
					nsNames[s.FilePath] = append(nsNames[s.FilePath], src[m[2]:m[3]])
					nsCache[s.FilePath] = append(nsCache[s.FilePath], [2]int{line, len(nsNames[s.FilePath]) - 1})
				}
			}
		}
		ns := ""
		for _, d := range nsCache[s.FilePath] {
			if d[0] <= s.Span.Start {
				ns = nsNames[s.FilePath][d[1]]
			}
		}
		if ns != "" {
			t.add(ns, s.Name)
		}
	}
	return t, packages
}

// csharpExternalRefEdges re-derives each C# symbol's external references
// with the type index, and returns a marker for every symbol whose record
// differs from the graph stage's (which knows the symbol alone). Native
// edges replace the graph's on merge, so a differing symbol's record is
// this one, possibly empty: Console.WriteLine through `using System;`
// beside one library namespace is no reference to the library.
func csharpExternalRefEdges(root string, symbols []core.SymbolRecord) ([]core.Edge, string) {
	var types *csharpTypes
	packages := 0
	var out []core.Edge
	for i := range symbols {
		s := &symbols[i]
		if s.Language != "csharp" || len(s.CallSites) == 0 || len(s.Imports) == 0 {
			continue
		}
		guess := csrefs.Marks(s, csrefs.Keyer(s.Imports, nil))
		if types == nil {
			types, packages = newCSharpTypes(root, symbols)
		}
		marks := csrefs.Marks(s, csrefs.Keyer(s.Imports, types))
		if strings.Join(guess, ",") == strings.Join(marks, ",") {
			continue
		}
		sort.Strings(marks)
		out = append(out, core.Edge{From: s.ID, To: s.ID, Type: core.EdgeExternalRef, Confidence: 0.8,
			Source: core.EvidenceSourceNative, Lines: strings.Join(marks, ",")})
	}
	return out, "resolved C# using namespaces against " + itoa(packages) + " restored NuGet package(s); " +
		itoa(len(out)) + " symbol(s) re-recorded"
}

// NuGetRestoredInput is the pseudo-name for which of the C# projects' NuGet
// packages are restored: restoring them changes what the C# pass records
// without changing a file in the repository.
const NuGetRestoredInput = "@nuget-restored"

// NuGetRestoredFingerprint lists each NuGet dependency with the package
// folder its assemblies are read from ("" when not restored).
func NuGetRestoredFingerprint(root string) string {
	var b strings.Builder
	for _, d := range manifest.ScanResolved(root) {
		if d.Ecosystem != "nuget" {
			continue
		}
		dir, dlls := manifest.NuGetAssemblies(d.Name, d.Version)
		b.WriteString(d.Scope + "|" + d.Name + "@" + d.Version + "=" + dir + "/" + itoa(len(dlls)) + ";")
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}
