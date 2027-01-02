package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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
	for _, names := range [][]string{nil, {"go", "go"}, {"unknown"}, {"go"}} {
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
