// Package backend exposes Grove's indexing pipeline to alternative stores.
// Callers own input screening, persistence and publication. The same structural
// driver also powers the SQLite store in package grove.
package backend

import (
	"context"
	"fmt"

	"github.com/provasign/grove/internal/core"
	"github.com/provasign/grove/internal/graph"
	"github.com/provasign/grove/internal/index"
	"github.com/provasign/grove/internal/parser"
)

// Version follows the same extraction and resolution epochs as the SQLite
// index. The structural suffix identifies the backend snapshot format.
const Version = "grove/extractor=" + parser.ExtractorVersion + ";resolver=" + graph.ResolverVersion + ";structural/v1"
const MaxFile = parser.MaxFileSizeBytes

type Symbol = core.SymbolRecord
type Edge = core.Edge
type EdgeType = core.EdgeType
type CodeGraph = graph.CodeGraph
type DeltaMeta = graph.DeltaMeta
type EditPolicy = index.EditPolicy
type Batch = index.Batch
type Extraction = index.Extraction
type Resolution = index.Resolution
type Baseline = index.Baseline
type DirFilter = index.DirFilter

func Marker(t EdgeType) bool           { return core.IsMarkerEdge(t) }
func NewFilter(root string) *DirFilter { return index.NewDirFilter(root) }
func Supported(path string) bool       { return parser.SupportedFile(path) }

// IndexBatch extracts inputs in parallel and delivers results in input order.
// Prepare may return nil to finish a scoped update. Otherwise Store receives
// the resolved graph only after processing completes without cancellation.
func IndexBatch(ctx context.Context, b Batch) error {
	if b.Count < 0 || b.Count > 0 && b.Path == nil || b.Prepare == nil {
		return fmt.Errorf("invalid index batch")
	}
	prepare := b.Prepare
	b.Prepare = func(out []Extraction) (*Resolution, error) {
		plan, err := prepare(out)
		if err == nil && plan != nil && plan.Store == nil {
			return nil, fmt.Errorf("missing graph store")
		}
		return plan, err
	}
	return index.IndexBatch(ctx, b)
}

// Scope lists every owner whose outgoing edges must be replaced.
type Scope struct {
	Owners []string
	Edges  []Edge
	Files  int
}

// Prepare builds a private resolver catalog for a stable symbol order.
func Prepare(syms []Symbol) ([]byte, error) { return graph.PrepareParts(syms) }

// Recompute resolves affected owners. Hydrate loads full facts for the selected
// files into syms. Only pass a trusted catalog prepared for this symbol order.
func Recompute(data []byte, syms []Symbol, changed, names map[string]bool, hydrate func(map[string]bool) error) (Scope, error) {
	if hydrate == nil {
		return Scope{}, fmt.Errorf("missing symbol loader")
	}
	owners, edges, files, err := graph.ResolveParts(data, syms, changed, names, hydrate)
	return Scope{Owners: owners, Edges: edges, Files: files}, err
}

func BodyCompatible(a, b Symbol) bool           { return graph.PartsBodyCompatible(a, b) }
func SameMaskedLines(before, after string) bool { return index.SameMaskedLines(before, after) }
