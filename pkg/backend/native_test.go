package backend

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAnalyzeScreenedGo(t *testing.T) {
	t.Setenv("GOWORK", "off")
	root := t.TempDir()
	files := []string{"go.mod", "m.go", "m_test.go"}
	for i, data := range []string{"module demo.test/m\n\ngo 1.23\n", "package m\nfunc F(){}\n", "package m\nfunc Helper(){ F() }\n"} {
		if err := os.WriteFile(filepath.Join(root, files[i]), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	err := IndexBatch(ctx, Batch{Count: 2, Root: root, Path: func(i int) string { return filepath.Join(root, files[i+1]) },
		Prepare: func(rows []Extraction) (*Resolution, error) {
			var symbols []Symbol
			for _, row := range rows {
				if row.Err != nil {
					return nil, row.Err
				}
				symbols = append(symbols, row.Symbols...)
			}
			pass, err := AnalyzeScreened(ctx, root, symbols, files, []string{"go"})
			if err != nil {
				t.Fatalf("%v %v", err, pass.Diagnostics)
			}
			plan := &Resolution{Symbols: append(symbols, pass.Declared...), Files: 2, Delta: &Baseline{}}
			pass.Apply(plan)
			if plan.Delta != nil || !slices.Contains(pass.Completed, "go") {
				t.Fatal("incomplete full pass")
			}
			plan.Store = func(graph *CodeGraph, _ *DeltaMeta) error {
				if !slices.ContainsFunc(graph.EdgesSnapshot(), func(e Edge) bool { return e.Source == "native" && e.Type == "calls" }) {
					t.Fatalf("missing native test call: %v", pass.Diagnostics)
				}
				return nil
			}
			return plan, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAnalyzeScreenedInvalidInputs(t *testing.T) {
	root := t.TempDir()
	for _, names := range [][]string{nil, {"go", "go"}, {"unknown"}} {
		if _, err := AnalyzeScreened(t.Context(), root, nil, []string{"go.mod"}, names); err == nil {
			t.Fatal(names)
		}
	}
	if _, err := AnalyzeScreened(t.Context(), root, nil, []string{"../x.go"}, []string{"go"}); err == nil {
		t.Fatal("escaped root")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := AnalyzeScreened(ctx, root, nil, nil, []string{"go"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// The tools read a whole checkout. Withheld files help them type the rest
// and leave no trace in the result.
func TestAnalyzeCheckoutWithholds(t *testing.T) {
	t.Setenv("GOWORK", "off")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"go.mod":         "module demo.test/m\n\ngo 1.23\n",
		"m.go":           "package m\n\nimport \"demo.test/m/held\"\n\ntype T struct{}\n\nfunc (T) Hit() {}\n\ntype U struct{}\n\nfunc (U) Hit() {}\n\nfunc F() { held.Pick(T{}).Hit() }\n\nfunc G() { zqHelper().Hit() }\n\nfunc H() { held.New().Hit() }\n",
		"hidden.go":      "package m\n\nfunc zqHelper() T { return T{} }\n",
		"held/hidden.go": "package held\n\nfunc Pick[V any](v V) V { type inner struct{}; return v }\n\ntype W struct{}\n\nfunc (W) Hit() {}\n\nfunc New() W { return W{} }\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	err = IndexBatch(t.Context(), Batch{Count: 1, Root: root, Path: func(int) string { return filepath.Join(root, "m.go") },
		Prepare: func(rows []Extraction) (*Resolution, error) {
			symbols := rows[0].Symbols
			pass, err := AnalyzeCheckout(t.Context(), root, symbols, []string{"go.mod", "m.go"}, Analyzers())
			if err != nil || len(pass.Incomplete) > 0 {
				t.Fatalf("%v %v", err, pass)
			}
			plan := &Resolution{Symbols: append(symbols, pass.Declared...), Files: 1}
			pass.Apply(plan)
			plan.Store = func(g *CodeGraph, _ *DeltaMeta) error {
				typed := map[string]bool{}
				for _, e := range g.EdgesSnapshot() {
					if strings.Contains(e.From+e.To, "hidden") || strings.Contains(e.To, "Pick") || strings.Contains(e.To, "zqHelper") {
						t.Errorf("withheld file in the result: %+v", e)
					}
					if e.Type == "calls" && e.Source == "native" && strings.Contains(e.To, "T.Hit") {
						typed[e.From] = true
					}
					// The compiler knows that H calls a withheld method, so
					// it calls no admitted one of that name.
					if e.Type == "calls" && strings.Contains(e.From, "::H@") {
						t.Errorf("guess where the compiler knew better: %+v", e)
					}
				}
				if len(typed) != 2 {
					t.Errorf("the withheld dependency did not type its caller: %v", pass.Diagnostics)
				}
				return nil
			}
			return plan, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
}

// A caller has to be able to tell its user why an analyzer fell short.
func TestUnfinishedAnalyzerHasReason(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "m.c"), []byte("int f(void) { return 1; }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err := IndexBatch(t.Context(), Batch{Count: 1, Root: root, Path: func(int) string { return filepath.Join(root, "m.c") },
		Prepare: func(rows []Extraction) (*Resolution, error) {
			pass, err := AnalyzeCheckout(t.Context(), root, rows[0].Symbols, []string{"m.c"}, Analyzers())
			if err != nil || len(pass.Incomplete) != 1 || pass.Incomplete[0] != "c-cpp" || pass.Reasons["c-cpp"] == "" {
				t.Errorf("%v %v %q", err, pass.Incomplete, pass.Reasons)
			}
			return &Resolution{Symbols: rows[0].Symbols, Files: 1, Store: func(*CodeGraph, *DeltaMeta) error { return nil }}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
}

// The caller owns the materialized files and may remove them before Apply.
// Two modules declare one class, and only the build files tell which of the
// two a third module means.
func TestApplyAfterInputsAreGone(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pom := func(artifact, dep string) string {
		if dep != "" {
			dep = "<dependencies><dependency><groupId>g</groupId><artifactId>" + dep + "</artifactId></dependency></dependencies>"
		}
		return "<project><parent><groupId>g</groupId><artifactId>parent</artifactId></parent><artifactId>" + artifact + "</artifactId>" + dep + "</project>"
	}
	const dup = "package p;\npublic class Dup { public void hit() {} }\n"
	files := map[string]string{
		"pom.xml":       "<project><groupId>g</groupId><artifactId>parent</artifactId><modules><module>a</module><module>b</module><module>c</module></modules></project>",
		"a/pom.xml":     pom("a", ""),
		"b/pom.xml":     pom("b", ""),
		"c/pom.xml":     pom("c", "b"),
		"a/p/Dup.java":  dup,
		"b/p/Dup.java":  dup,
		"c/q/Uses.java": "package q;\nimport p.Dup;\npublic class Uses { Dup made; void run(Dup d) { d.hit(); } }\n",
	}
	for name, data := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	names := slices.Sorted(maps.Keys(files))
	err = IndexBatch(t.Context(), Batch{Count: len(names), Root: root, Path: func(i int) string { return filepath.Join(root, names[i]) },
		Prepare: func(rows []Extraction) (*Resolution, error) {
			var symbols []Symbol
			for _, r := range rows {
				symbols = append(symbols, r.Symbols...)
			}
			pass, err := AnalyzeScreened(t.Context(), root, symbols, names, []string{"java"})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(root); err != nil {
				t.Fatal(err)
			}
			plan := &Resolution{Symbols: append(symbols, pass.Declared...), Files: len(names)}
			pass.Apply(plan)
			plan.Store = func(g *CodeGraph, _ *DeltaMeta) error {
				uses := 0
				for _, e := range g.EdgesSnapshot() {
					if !strings.HasPrefix(e.From, "c/") {
						continue
					}
					if strings.HasPrefix(e.To, "a/") {
						t.Errorf("link to the copy this module cannot see: %+v", e)
					}
					if strings.HasPrefix(e.To, "b/") {
						uses++
					}
				}
				if uses == 0 {
					t.Error("no link to the copy this module means")
				}
				return nil
			}
			return plan, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
}
