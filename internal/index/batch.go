package index

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/graph"
	"github.com/provasign/grove/internal/parser"
)

// Batch describes the changed inputs in discovery order. Read supplies
// screened bytes. Without it the SQLite walker supplies paths under Root.
type Batch struct {
	Parser         *parser.Engine
	Root           string
	Count, Workers int
	Path           func(int) string
	Read           func(int) ([]byte, error)
	Progress       func(int)
	Prepare        func([]Extraction) (*Resolution, error)
}

type Extraction struct {
	Symbols         []core.SymbolRecord
	Err             error
	JavaPackageHint string
}

// Resolution is the complete view after applying a batch. Only a verified
// baseline can enable a delta. Meant disambiguates duplicate Java classes.
type Resolution struct {
	Symbols []core.SymbolRecord
	Native  []core.Edge
	Files   int
	Meant   graph.MeantFile
	Report  graph.ProgressFunc
	Delta   *Baseline
	Store   func(*graph.CodeGraph, *graph.DeltaMeta) error
}

type Baseline struct {
	Symbols                          []core.SymbolRecord
	Edges                            []core.Edge
	Changed, AnalyzedDirs, ReResolve map[string]bool
}

func (b Batch) extract(i int) (out Extraction) {
	defer func() {
		if p := recover(); p != nil {
			out = Extraction{Err: fmt.Errorf("internal error: %v", p)}
		}
	}()
	path := b.Path(i)
	if b.Read == nil {
		out.Symbols, out.Err = b.Parser.ExtractFile(path, b.Root)
		return
	}
	data, err := b.Read(i)
	if err != nil {
		return Extraction{Err: err}
	}
	if parser.SupportedFile(path) {
		out.Symbols, out.Err = b.Parser.ExtractContent(path, data)
		if out.Err == nil {
			out.JavaPackageHint = javaPackageHint(path, data, out.Symbols)
		}
	}
	return
}

// IndexBatch is shared by the SQLite and partitioned stores. The backend
// applies ordered outcomes, loads the baseline and supplies compiler evidence.
// A nil resolution means a no-op or a completed scoped update.
func IndexBatch(ctx context.Context, b Batch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.Parser == nil {
		b.Parser = parser.NewEngine()
	}
	if b.Workers <= 0 {
		b.Workers = runtime.GOMAXPROCS(0)
	}
	out := make([]Extraction, b.Count)
	var next, done atomic.Int64
	var wg sync.WaitGroup
	for range min(b.Workers, b.Count) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= b.Count {
					return
				}
				out[i] = b.extract(i)
				if b.Progress != nil {
					if n := done.Add(1); n&255 == 0 {
						b.Progress(int(n))
					}
				}
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	plan, err := b.Prepare(out)
	if err != nil {
		return err
	}
	if plan == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var base []core.Edge
	var meta *graph.DeltaMeta
	if d := plan.Delta; d != nil {
		base, meta = graph.BuildEdgesDeltaMetaWith(d.Edges, d.Symbols, plan.Symbols, d.Changed, d.AnalyzedDirs, d.ReResolve)
		// A used-as edge can depend on a package other than its owner.
		if meta != nil {
			for _, list := range [][]core.Edge{d.Edges, plan.Native} {
				for _, e := range list {
					if e.Reason == core.ReasonUsedAs {
						meta.AffectedOwners[e.From] = true
					}
				}
			}
		}
	} else {
		base = graph.BuildEdgesWithProgress(plan.Symbols, plan.Report)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g := graph.New()
	g.ReplaceWithBaseEdges(plan.Symbols, graph.SettleCopies(base, plan.Symbols, plan.Meant), plan.Native, plan.Files)
	if err := ctx.Err(); err != nil {
		return err
	}
	return plan.Store(g, meta)
}
