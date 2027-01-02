package native

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/provasign/grove/internal/core"
)

func writeGoTree(t *testing.T, files map[string]string) (string, []string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir()) // as Open does: go list prints real paths
	if err != nil {
		t.Fatal(err)
	}
	var goFiles []string
	for name, src := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		if filepath.Ext(name) == ".go" {
			goFiles = append(goFiles, name)
		}
	}
	return root, goFiles
}

func importPairs(edges []core.Edge) map[[2]string]string {
	out := map[[2]string]string{}
	for _, e := range edges {
		if e.Type == core.EdgeImports {
			out[[2]string{e.From, e.To}] = e.Lines
		}
	}
	return out
}

// go list ./... names the root module's packages for this platform only.
// The imports of a nested module, imports of one, and those of a file the
// build tags leave out are linked from the go.mod files.
func TestGoImportsReachNestedModulesAndTaggedFiles(t *testing.T) {
	root, files := writeGoTree(t, map[string]string{
		"go.mod":                     "module example.com/top\n\ngo 1.26\n",
		"lib/lib.go":                 "package lib\n\nfunc F() {}\n",
		"lib/lib_test.go":            "package lib\n",
		"use/use.go":                 "package use\n",
		"use/use_never.go":           "//go:build never\n\npackage use\n\nimport \"example.com/top/lib\"\n\nfunc G() { lib.F() }\n",
		"apps/one/go.mod":            "module example.com/elsewhere/v2 // not the directory's name\n\ngo 1.26\n",
		"apps/one/main.go":           "package main\n\nimport (\n\t\"example.com/elsewhere/v2/inner\"\n\t\"example.com/top/lib\"\n)\n\nfunc main() { inner.X(); lib.F() }\n",
		"apps/one/inner/inner.go":    "package inner\n\nfunc X() {}\n",
		"apps/one/inner/inner_nt.go": "//go:build never\n\npackage inner\n",
	})
	res := goAnalyzer{}.Analyze(context.Background(), Request{Root: root, Files: files})
	got := importPairs(res.Edges)
	for pair, line := range map[[2]string]string{
		{"file:use/use_never.go", "file:lib/lib.go"}:              "5:8",
		{"file:apps/one/main.go", "file:apps/one/inner/inner.go"}: "4:2",
		{"file:apps/one/main.go", "file:lib/lib.go"}:              "5:2",
	} {
		if got[pair] != line {
			t.Errorf("import %v at %q, want %q (have %v)", pair, got[pair], line, got)
		}
	}
	if _, ok := got[[2]string{"file:apps/one/main.go", "file:lib/lib_test.go"}]; ok {
		t.Error("importing a package linked its test file")
	}
}

// Fixtures often hold several modules of one name: an import stays in the
// importing file's own module, and one from outside names neither.
func TestGoImportsBetweenModulesOfOneName(t *testing.T) {
	root, files := writeGoTree(t, map[string]string{
		"go.mod":        "module example.com/top\n",
		"a/go.mod":      "module example.com/app\n",
		"a/main.go":     "package main\n\nimport _ \"example.com/app/x\"\n",
		"a/x/x.go":      "package x\n",
		"b/go.mod":      "module example.com/app\n",
		"b/main.go":     "package main\n\nimport _ \"example.com/app/x\"\n",
		"b/x/x.go":      "package x\n",
		"other/main.go": "package main\n\nimport _ \"example.com/app/x\"\n",
	})
	m := newGoModuleDirs(root, files)
	for from, want := range map[string]string{"a": "a/x", "b": "b/x", "other": ""} {
		if got := m.dirOf(from, "example.com/app/x"); got != want {
			t.Errorf("from %s: %q, want %q", from, got, want)
		}
	}
}

// A package of another repository is not the project's folder of that name.
func TestGoCallIntoAForeignPackageStaysOutside(t *testing.T) {
	caller := core.SymbolRecord{
		ID: "boot/steps.go::nav@1", FilePath: "boot/steps.go", Language: "go", Kind: core.KindFunction, Name: "nav",
		Imports:   []string{"github.com/Machiel/slugify"},
		CallSites: []core.CallSite{{Callee: "slugify.Slugify", Line: 4}},
	}
	own := core.SymbolRecord{ID: "infra/slugify/s.go::Slugify@1", FilePath: "infra/slugify/s.go", Language: "go", Kind: core.KindFunction, Name: "Slugify"}
	dirs := map[string][]string{"example.com/top/infra/slugify": {"infra/slugify"}}
	if edges := goCallSiteEdges([]core.SymbolRecord{caller}, []core.SymbolRecord{caller, own}, dirs, nil); len(edges) != 0 {
		t.Fatalf("a foreign package's function was taken for the project's: %+v", edges)
	}
}

// An edit in a package rechecks the nested module that uses it, or that
// module's edges keep pointing at the version before the edit.
func TestGoEditReachesNestedModuleImporters(t *testing.T) {
	root, files := writeGoTree(t, map[string]string{
		"go.mod":           "module example.com/top\n\ngo 1.26\n",
		"lib/lib.go":       "package lib\n\nfunc F() {}\n",
		"apart/apart.go":   "package apart\n",
		"apps/one/go.mod":  "module example.com/one\n\ngo 1.26\n",
		"apps/one/main.go": "package main\n\nimport \"example.com/top/lib\"\n\nfunc main() { lib.F() }\n",
	})
	res := goAnalyzer{}.Analyze(context.Background(), Request{Root: root, Files: files, ChangedFiles: []string{"lib/lib.go"}})
	got := map[string]bool{}
	for _, d := range res.Partial["go"] {
		got[d] = true
	}
	if !got["lib"] || !got["apps/one"] || got["apart"] {
		t.Fatalf("rechecked %v, want lib and apps/one only", res.Partial["go"])
	}
}

// The type-use pass asks for the directories of an import once per function,
// so it must not try every directory. The answers have to stay the same.
func TestGoImportedDirsAgreeWithMatches(t *testing.T) {
	root, files := writeGoTree(t, map[string]string{
		"go.mod": "module example.test/app\n", "a.go": "package app\n", "lib/l.go": "package lib\n",
		"copy/go.mod": "module example.test/app\n", "copy/a.go": "package app\n", "copy/lib/l.go": "package lib\n",
		"other/go.mod": "module example.test/other\n", "other/o.go": "package other\n",
	})
	dirs := []string{".", "lib", "copy", "copy/lib", "other", "gen", "gen2"}
	listed := map[string][]string{"example.test/app/lib": {"lib"}, "example.test/gen": {"gen", "gen2"}}
	for _, m := range []*goModuleDirs{nil, newGoModuleDirs(root, files)} {
		for _, from := range dirs {
			for _, imp := range []string{"example.test/app", "example.test/app/lib", "example.test/other", "example.test/gen", "fmt"} {
				var want []string
				for _, dir := range dirs {
					if m.matches(from, dir, imp, listed) {
						want = append(want, dir)
					}
				}
				if got := m.importedDirs(from, imp, listed); !slices.Equal(got, want) {
					t.Errorf("modules %v, %s from %s: got %v, want %v", m != nil, imp, from, got, want)
				}
			}
		}
	}
}
