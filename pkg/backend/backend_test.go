package backend

import (
	"context"
	"errors"
	"testing"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/graph"
	"github.com/provasign/grove/internal/parser"
)

func TestGrovePackageLookupAcrossRoots(t *testing.T) {
	const api = "lib/src/main/java/pkg/Api.java"
	const client = "tests/src/test/java/pkg/Client.java"
	const other = "tests/src/test/java/unrelated/Other.java"
	var symbols []Symbol
	for i, path := range []string{api, client, other} {
		name := []string{"Api", "Client", "Other"}[i]
		symbols = append(symbols, Symbol{ID: path + "::" + name, FilePath: path, Name: name, QualifiedName: name, Language: "java", Kind: core.KindClass, Signature: "public class " + name})
	}
	catalog, err := Prepare(symbols)
	if err != nil {
		t.Fatal(err)
	}
	var selected map[string]bool
	_, err = Recompute(catalog, symbols, map[string]bool{api: true}, nil, func(files map[string]bool) error {
		selected = files
		return nil
	})
	if err != nil || !selected[api] || !selected[client] || selected[other] {
		t.Fatalf("wrong package scope across source roots, selected %v, error %v", selected, err)
	}
}
func TestGroveBatchCancellationAndFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	batch := Batch{Count: 1, Path: func(int) string { return "x.go" },
		Read: func(int) ([]byte, error) { cancel(); return nil, ctx.Err() },
		Prepare: func([]Extraction) (*Resolution, error) {
			t.Fatal("prepared a canceled batch")
			return nil, nil
		}}
	if err := IndexBatch(ctx, batch); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	batch.Read = func(int) ([]byte, error) { panic("bad source") }
	batch.Prepare = func(out []Extraction) (*Resolution, error) { return nil, out[0].Err }
	if err := IndexBatch(t.Context(), batch); err == nil {
		t.Fatal("lost parser failure")
	}
}

func TestInvalidBatch(t *testing.T) {
	for _, b := range []Batch{{Count: -1}, {Count: 1}, {Prepare: func([]Extraction) (*Resolution, error) { return &Resolution{}, nil }}} {
		if err := IndexBatch(t.Context(), b); err == nil {
			t.Fatal("invalid batch was accepted")
		}
	}
}

func TestSnapshotEpochs(t *testing.T) {
	want := "grove/extractor=" + parser.ExtractorVersion + ";resolver=" + graph.ResolverVersion + ";structural/v1"
	if Version != want {
		t.Fatalf("backend snapshot epoch %q, want %q", Version, want)
	}
}
